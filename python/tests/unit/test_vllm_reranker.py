"""Unit tests for VllmReranker — the client of vLLM's ``/v1/rerank`` as the
model router serves it (``POST <base>/v1/rerank``, Bearer key, ``results[]``
of ``{index, relevance_score}``). Mocked transport only: no network."""
from __future__ import annotations

import json
import logging
from types import SimpleNamespace

import httpx
import pytest

from ragstack.api import deps
from ragstack.api.model_registry import ModelEntry, ModelRegistry, RegistryError
from ragstack.models import Chunk
from ragstack.observability.fallbacks import degraded_reason
from ragstack.scoring.scorers import (
    RerankerHTTPError,
    SidecarReranker,
    VllmReranker,
)

BASE = "http://router.test:8100"
MODEL = "nvidia/Nemotron-3.5-Rerank-8B-BF16"
KEY = "sk-router-SECRET-do-not-leak"


def _chunks(n: int) -> list[Chunk]:
    return [Chunk(id=f"c{i}", doc_id="d", content=f"text {i}") for i in range(n)]


def _answer(pairs: list[tuple[int, float]], **headers: str):
    """A handler answering ``results`` in exactly the order given."""

    def handler(request: httpx.Request) -> httpx.Response:
        results = [
            {"index": i, "document": {"text": "x"}, "relevance_score": s} for i, s in pairs
        ]
        return httpx.Response(
            200,
            json={"id": "score-1", "model": MODEL, "results": results},
            headers=headers,
        )

    return handler


async def _score(handler, n=3, top_k=None, **kw):
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        rr = VllmReranker(BASE, http, model=MODEL, **kw)
        return await rr.score("q", _chunks(n), top_k=top_k)


# --- request shape ----------------------------------------------------------


@pytest.mark.asyncio
async def test_request_shape_with_key():
    seen: dict = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen["url"] = str(request.url)
        seen["method"] = request.method
        seen["headers"] = request.headers
        seen["body"] = json.loads(request.content)
        n = len(seen["body"]["documents"])
        return _answer([(i, float(-i)) for i in range(n)])(request)

    await _score(handler, n=2, top_k=1, api_key=KEY)
    assert seen["method"] == "POST"
    assert seen["url"] == f"{BASE}/v1/rerank"
    assert seen["headers"]["authorization"] == f"Bearer {KEY}"
    assert seen["headers"]["content-type"] == "application/json"
    assert seen["headers"]["x-model-router-fallback"] == "off"
    body = seen["body"]
    assert body == {
        "model": MODEL,
        "query": "q",
        "documents": ["text 0", "text 1"],
        "truncate_prompt_tokens": -1,
    }
    assert "top_n" not in body and "top_k" not in body


@pytest.mark.asyncio
async def test_explicit_truncate_prompt_tokens_sent_as_given():
    seen: dict = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen["body"] = json.loads(request.content)
        return _answer([(0, 1.0), (1, 0.0), (2, -1.0)])(request)

    await _score(handler, truncate_prompt_tokens=4096)
    assert seen["body"]["truncate_prompt_tokens"] == 4096


@pytest.mark.parametrize("bad", [0, -2, True, "4096"])
def test_truncate_prompt_tokens_refused(bad):
    # The constructor refuses before any request, so no transport is needed.
    with pytest.raises(ValueError, match="truncate_prompt_tokens"):
        VllmReranker(BASE, None, model=MODEL, truncate_prompt_tokens=bad)  # type: ignore[arg-type]


def test_truncate_prompt_tokens_minus_one_accepted_explicitly():
    r = VllmReranker(BASE, None, model=MODEL, truncate_prompt_tokens=-1)  # type: ignore[arg-type]
    assert r.truncate_prompt_tokens == -1


@pytest.mark.asyncio
@pytest.mark.parametrize("api_key", [None, ""])
async def test_no_authorization_header_without_key(api_key):
    seen: dict = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen["headers"] = request.headers
        return _answer([(0, 1.0), (1, 0.0), (2, -1.0)])(request)

    await _score(handler, api_key=api_key)
    assert "authorization" not in seen["headers"]
    assert seen["headers"]["x-model-router-fallback"] == "off"


@pytest.mark.asyncio
async def test_passage_includes_glossary_when_enabled():
    seen: dict = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen.update(json.loads(request.content))
        return _answer([(0, 1.0)])(request)

    chunk = Chunk(id="c0", doc_id="d", content="body", symbol_glossary="µ: micro")
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        rr = VllmReranker(BASE, http, model=MODEL, include_symbol_glossary=True)
        await rr.score("q", [chunk])
    assert seen["documents"] == ["body\nµ: micro"]


def test_public_surface_and_timeouts():
    http = httpx.AsyncClient()
    rr = VllmReranker(BASE + "/", http, model=MODEL, api_key=KEY)
    assert rr.base_url == BASE
    assert rr.http is http
    assert rr.include_symbol_glossary is False
    assert rr.timeout == 30.0
    assert rr._httpx_timeout.connect == 2.0
    assert rr._httpx_timeout.read == 30.0
    assert KEY not in repr(rr)


def test_empty_model_refused_by_constructor():
    with pytest.raises(ValueError, match="model"):
        VllmReranker(BASE, httpx.AsyncClient(), model="  ")


# --- ordering and cut ---------------------------------------------------------


@pytest.mark.asyncio
async def test_unsorted_results_are_sorted_and_scores_unchanged():
    out = await _score(_answer([(1, -2.17), (2, -2.87), (0, 0.5)]))
    assert [s.chunk.id for s in out] == ["c0", "c1", "c2"]
    assert [s.score for s in out] == [0.5, -2.17, -2.87]  # raw logits, no sigmoid
    assert all(s.retrieval_method == "reranked" for s in out)


@pytest.mark.asyncio
async def test_ties_broken_by_index_ascending():
    out = await _score(_answer([(2, 1.0), (0, 1.0), (1, 3.0)]))
    assert [s.chunk.id for s in out] == ["c1", "c0", "c2"]


@pytest.mark.asyncio
async def test_two_identical_passages_tie_by_index():
    seen: dict = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen.update(json.loads(request.content))
        return _answer([(1, -0.5), (0, -0.5)])(request)

    same = [Chunk(id="a", doc_id="d", content="same"), Chunk(id="b", doc_id="d", content="same")]
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        out = await VllmReranker(BASE, http, model=MODEL).score("q", same)
    assert seen["documents"] == ["same", "same"]
    assert [s.chunk.id for s in out] == ["a", "b"]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "top_k,expected",
    [
        (None, ["c3", "c1", "c0", "c2"]),
        (2, ["c3", "c1"]),               # below pool size
        (4, ["c3", "c1", "c0", "c2"]),   # at pool size
        (10, ["c3", "c1", "c0", "c2"]),  # above pool size
    ],
)
async def test_top_k_cut(top_k, expected):
    handler = _answer([(0, 0.1), (1, 0.2), (2, -5.0), (3, 9.0)])
    out = await _score(handler, n=4, top_k=top_k)
    assert [s.chunk.id for s in out] == expected


@pytest.mark.asyncio
async def test_top_k_zero_is_empty_without_a_call():
    called = False

    def handler(request: httpx.Request) -> httpx.Response:  # pragma: no cover
        nonlocal called
        called = True
        return _answer([(0, 1.0)])(request)

    assert await _score(handler, n=2, top_k=0) == []
    assert called is False


@pytest.mark.asyncio
@pytest.mark.parametrize("top_k", [-1, -50, True, False, 2.0, "3"])
@pytest.mark.parametrize("n", [0, 3])
async def test_invalid_top_k_raises_before_any_call(top_k, n):
    called = False

    def handler(request: httpx.Request) -> httpx.Response:  # pragma: no cover
        nonlocal called
        called = True
        return _answer([(0, 1.0)])(request)

    with pytest.raises(ValueError, match="top_k"):
        await _score(handler, n=n, top_k=top_k)
    assert called is False


@pytest.mark.asyncio
async def test_empty_pool_makes_no_call():
    called = False

    def handler(request: httpx.Request) -> httpx.Response:  # pragma: no cover
        nonlocal called
        called = True
        return httpx.Response(400)

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        assert await VllmReranker(BASE, http, model=MODEL).score("q", []) == []
    assert called is False


# --- validation ---------------------------------------------------------------


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "results,match",
    [
        ([(0, 1.0), (1, 0.5), (3, 0.1)], "out-of-range"),       # past pool size
        ([(-1, 1.0), (0, 0.5), (1, 0.1)], "out-of-range"),      # negative
        ([(0, 1.0), (1, 0.5), ("2", 0.1)], "out-of-range"),     # non-int index
        ([(0, 1.0), (1, 0.5), (2.0, 0.1)], "out-of-range"),     # float index
        ([(0, 1.0), (1, 0.5), (True, 0.1)], "out-of-range"),    # bool index
        ([(0, 1.0), (1, 0.5), (1, 0.1)], "duplicate"),
        ([(0, 1.0), (1, 0.5), (2, 0.1), (0, 0.0)], "results for a pool"),  # too many
        ([(0, 1.0), (1, 0.5)], "results for a pool"),           # short: one missing
        ([(0, 1.0), (1, "x"), (2, 0.1)], "non-numeric"),
        ([(0, 1.0), (1, None), (2, 0.1)], "non-numeric"),
    ],
)
@pytest.mark.parametrize("top_k", [None, 1])
async def test_invalid_results_raise_value_error(results, match, top_k):
    with pytest.raises(ValueError, match=match):
        await _score(_answer(results), n=3, top_k=top_k)


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "payload",
    [{"data": []}, {"results": {"index": 0}}, ["results"], {"results": [{"index": 0}]}],
)
async def test_malformed_body_raises_key_or_value_error(payload):
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=payload)

    with pytest.raises((KeyError, ValueError)):
        await _score(handler, n=1)


# --- errors -------------------------------------------------------------------


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "status,etype",
    [
        (401, "authentication_error"),
        (429, "busy"),
        (503, "model_starting"),
        (503, "model_not_running"),
        (400, "invalid_request_error"),
    ],
)
async def test_router_errors_raise_with_status_and_type(status, etype, caplog):
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            status,
            json={"error": {"message": "nope", "type": etype, "code": status}},
            headers={"Retry-After": "5", "X-Model-Router-Request-Id": "req-42"},
        )

    caplog.set_level(logging.DEBUG)
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        rr = VllmReranker(BASE, http, model=MODEL, api_key=KEY)
        with pytest.raises(RerankerHTTPError) as exc:
            await rr.score("q", _chunks(3))
    assert rr.last_response_meta["status"] == status
    assert rr.last_response_meta["request_id"] == "req-42"
    err = exc.value
    assert err.status_code == status
    assert err.error_type == etype
    assert not isinstance(err, ValueError)  # filed as "down", not "malformed"
    assert str(status) in str(err) and etype in str(err) and "req-42" in str(err)
    assert KEY not in str(err) and KEY not in repr(err.args)
    assert KEY not in caplog.text


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [502, 504, 413])
async def test_non_json_error_raises_without_type(status):
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(status, text="<html>bad gateway</html>")

    with pytest.raises(RerankerHTTPError) as exc:
        await _score(handler, api_key=KEY)
    assert exc.value.status_code == status
    assert exc.value.error_type is None
    assert KEY not in str(exc.value)


@pytest.mark.asyncio
async def test_transport_error_propagates():
    def handler(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("refused", request=request)

    with pytest.raises(httpx.ConnectError) as exc:
        await _score(handler, api_key=KEY)
    assert KEY not in str(exc.value)


# --- router config fingerprint ----------------------------------------------


@pytest.mark.asyncio
async def test_router_config_logged_once_per_change(caplog):
    caplog.set_level(logging.INFO, logger="ragstack.scoring.scorers")
    fp = {"X-Model-Router-Config": "v1:c9981093e2073392", "X-Model-Router-Backend": "mango-0"}
    handler = _answer([(0, 1.0)], **fp)
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        rr = VllmReranker(BASE, http, model=MODEL, api_key=KEY)
        for _ in range(3):
            await rr.score("q", _chunks(1))
    infos = [r for r in caplog.records if r.levelno == logging.INFO and "router config" in r.getMessage()]
    assert len(infos) == 1
    assert "v1:c9981093e2073392" in infos[0].getMessage()
    assert KEY not in caplog.text


# --- dispatch + registry ------------------------------------------------------


def _entry(**kw) -> ModelEntry:
    base = {"id": "rr", "task": "reranker", "base_urls": [BASE]}
    return ModelEntry(**{**base, **kw})


def test_dispatch_vllm_builds_vllm_reranker(monkeypatch):
    monkeypatch.setattr(deps.settings, "reranker_api_key", KEY)
    monkeypatch.setattr(deps.settings, "reranker_timeout", 12.5)
    monkeypatch.setattr(deps.settings, "rerank_include_symbol_glossary", True)
    rr = deps._reranker_from_entry(
        _entry(provider="vllm", model=MODEL, params={"api_key": "from-params"}),
        httpx.AsyncClient(),
    )
    assert isinstance(rr, VllmReranker)
    assert rr.model == MODEL and rr.base_url == BASE
    assert rr._api_key == KEY  # the setting, never entry.params
    assert rr.timeout == 12.5 and rr._httpx_timeout.connect == 2.0
    assert rr.include_symbol_glossary is True


def test_dispatch_empty_key_setting_means_no_key(monkeypatch):
    monkeypatch.setattr(deps.settings, "reranker_api_key", "")
    rr = deps._reranker_from_entry(_entry(provider="vllm", model=MODEL), httpx.AsyncClient())
    assert rr._api_key is None


@pytest.mark.parametrize("provider", ["sidecar", "openai"])
def test_dispatch_other_providers_keep_sidecar(provider):
    rr = deps._reranker_from_entry(_entry(provider=provider), httpx.AsyncClient())
    assert isinstance(rr, SidecarReranker)


def test_dispatch_vllm_without_model_is_registry_error():
    # A hand-edited registry file is loaded without _validate; the build refuses.
    with pytest.raises(RegistryError) as exc:
        deps._reranker_from_entry(_entry(provider="vllm", model=""), httpx.AsyncClient())
    assert exc.value.status_code == 400


@pytest.mark.parametrize("model", ["", "   "])
def test_registry_refuses_vllm_reranker_without_model(model):
    reg = ModelRegistry(allowlist=[BASE])
    with pytest.raises(RegistryError, match="requires 'model'") as exc:
        reg.create(_entry(provider="vllm", model=model))
    assert exc.value.status_code == 400
    # ...and accepts it with one; a sidecar reranker still needs none.
    reg.create(_entry(provider="vllm", model=MODEL))
    reg.create(_entry(id="rr2", provider="sidecar"))


def test_build_reranker_for_override_surfaces_registry_error():
    entry = _entry(provider="vllm", model="")
    reg = SimpleNamespace(resolve_assignment=lambda task, mid: entry)
    with pytest.raises(RegistryError):
        deps.build_reranker_for(reg, httpx.AsyncClient(), "rr")


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "status,etype,level",
    [
        (401, "authentication_error", logging.ERROR),
        (403, "model_not_allowed", logging.ERROR),
        (404, "model_not_found", logging.ERROR),
        (400, "invalid_request_error", logging.ERROR),
        (422, "invalid_request_error", logging.ERROR),
        (413, None, logging.ERROR),
        (429, "busy", logging.WARNING),
        (503, "model_starting", logging.WARNING),
        (502, None, logging.WARNING),
    ],
)
async def test_error_log_level_by_status(status, etype, level, caplog):
    def handler(request: httpx.Request) -> httpx.Response:
        if etype is None:
            return httpx.Response(status, text="no json")
        return httpx.Response(status, json={"error": {"message": "m", "type": etype, "code": status}})

    caplog.set_level(logging.DEBUG, logger="ragstack.scoring.scorers")
    with pytest.raises(RerankerHTTPError):
        await _score(handler, api_key=KEY)
    lines = [
        r for r in caplog.records
        if r.name == "ragstack.scoring.scorers" and f"HTTP {status}" in r.getMessage()
    ]
    assert [r.levelno for r in lines] == [level]
    assert KEY not in caplog.text


@pytest.mark.asyncio
async def test_last_response_meta_records_who_answered(caplog):
    caplog.set_level(logging.DEBUG, logger="ragstack.scoring.scorers")
    hdrs = {
        "X-Model-Router-Config": "v1:c9981093e2073392",
        "X-Model-Router-Request-Id": "req-7",
        "X-Model-Router-Backend": "mango-0",
    }
    async with httpx.AsyncClient(transport=httpx.MockTransport(_answer([(0, 1.0)], **hdrs))) as http:
        rr = VllmReranker(BASE, http, model=MODEL, api_key=KEY)
        assert dict(rr.last_response_meta) == {}
        await rr.score("q", _chunks(1))
    meta = rr.last_response_meta
    assert dict(meta) == {
        "status": 200, "model": MODEL, "config": "v1:c9981093e2073392",
        "request_id": "req-7", "backend": "mango-0",
    }
    with pytest.raises(TypeError):
        meta["model"] = "other"  # type: ignore[index]
    debug = [r for r in caplog.records if r.levelno == logging.DEBUG and "req-7" in r.getMessage()]
    assert debug
    assert KEY not in caplog.text


# --- review fixes (PR #1055) ------------------------------------------------


@pytest.mark.asyncio
async def test_whole_call_timeout_raises_timeout_error():
    """The whole-call bound is enforced even when the server never answers."""
    import asyncio

    async def handler(request: httpx.Request) -> httpx.Response:
        await asyncio.sleep(5)
        return httpx.Response(200, json={"results": []})

    with pytest.raises(TimeoutError):
        await _score(handler, timeout=0.05)


@pytest.mark.asyncio
async def test_huge_integer_score_is_a_bad_answer_not_an_overflow():
    huge = int("9" * 400)
    with pytest.raises(ValueError, match="relevance_score"):
        await _score(_answer([(0, 1.0), (1, huge), (2, 0.5)]))


def test_assignment_refuses_a_loaded_vllm_reranker_without_model(tmp_path):
    """``load`` does not validate, so an entry written before the rule can be
    in the registry; assigning it must fail BEFORE anything is recorded."""
    path = tmp_path / "registry.json"
    path.write_text(
        json.dumps(
            {
                "models": [
                    {
                        "id": "old-vllm-rr",
                        "task": "reranker",
                        "provider": "vllm",
                        "base_urls": ["http://localhost:8011"],
                        "model": "",
                    }
                ],
                "assignments": {},
            }
        )
    )
    reg = ModelRegistry.load(str(path), allowlist=["http://localhost"])
    assert reg.get("old-vllm-rr") is not None
    with pytest.raises(RegistryError, match="requires 'model'") as exc:
        reg.resolve_assignment("reranker", "old-vllm-rr")
    assert exc.value.status_code == 400
    with pytest.raises(RegistryError):
        reg.set_assignment("reranker", "old-vllm-rr")
    assert reg.assignments == {}


@pytest.mark.asyncio
async def test_400_logged_as_config_error_with_bounded_body_excerpt(caplog):
    long_msg = "unknown parameter truncate_prompt_tokens " + "x" * 1000

    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            400, json={"error": {"message": long_msg, "type": "invalid_request_error", "code": 400}}
        )

    caplog.set_level(logging.DEBUG, logger="ragstack.scoring.scorers")
    with pytest.raises(RerankerHTTPError) as exc:
        await _score(handler, api_key=KEY)
    # the caller-facing reason is the same shape as for 404: status + type, no body
    assert str(exc.value) == "reranker answered HTTP 400 (invalid_request_error)"
    assert "unknown parameter" not in degraded_reason(exc.value)
    errs = [r for r in caplog.records if r.levelno == logging.ERROR and "HTTP 400" in r.getMessage()]
    assert len(errs) == 1
    msg = errs[0].getMessage()
    assert "unknown parameter truncate_prompt_tokens" in msg
    assert len(msg) < 500  # excerpt is bounded
    assert KEY not in caplog.text
    assert "Authorization" not in caplog.text


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [429, 503])
async def test_transient_statuses_stay_warning_without_body(status, caplog):
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(status, json={"error": {"message": "SECRET-BODY", "type": "busy"}})

    caplog.set_level(logging.DEBUG, logger="ragstack.scoring.scorers")
    with pytest.raises(RerankerHTTPError):
        await _score(handler, api_key=KEY)
    lines = [r for r in caplog.records if f"HTTP {status}" in r.getMessage()]
    assert [r.levelno for r in lines] == [logging.WARNING]
    assert "SECRET-BODY" not in caplog.text
