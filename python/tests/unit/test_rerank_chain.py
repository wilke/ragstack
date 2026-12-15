"""Reranker step 2: the configured default (RERANKER_PROVIDER), the fallback
chain (router model → bge sidecar → fused order), the circuit breaker, strict
mode's Retry-After waits, ``VllmReranker.ready()`` and the wiring in
``api/deps.py``. Mocked transports and fake clocks only: no network, no sleep."""
from __future__ import annotations

import asyncio
import logging
from types import SimpleNamespace

import httpx
import pytest
from pydantic import ValidationError

from ragstack.api import deps
from ragstack.api.model_registry import ModelEntry
from ragstack.config import Settings
from ragstack.models import Chunk, ScoredChunk
from ragstack.scoring import scorers
from ragstack.scoring.scorers import (
    BREAKER_CLOSED,
    BREAKER_DISABLED,
    BREAKER_HALF_OPEN,
    BREAKER_OPEN,
    ChainReranker,
    CircuitBreaker,
    RerankerHTTPError,
    RerankUnavailable,
    SidecarReranker,
    VllmReranker,
    parse_retry_after,
    score_strict,
)

BASE = "http://router.test:8100"
MODEL = "nvidia/Nemotron-3.5-Rerank-8B-BF16"
KEY = "sk-router-SECRET-do-not-leak"
SIDECAR = "http://localhost:50052"


def _chunks(n: int) -> list[Chunk]:
    return [Chunk(id=f"c{i}", doc_id="d", content=f"text {i}") for i in range(n)]


class _Clock:
    def __init__(self) -> None:
        self.t = 1000.0

    def __call__(self) -> float:
        return self.t


class _Scorer:
    """A scripted reranker: each call pops the next action (an exception to
    raise, or None to answer with the pool reversed)."""

    def __init__(self, model: str, script: list[BaseException | None] | None = None,
                 default: BaseException | None = None) -> None:
        self.model = model
        self.script = list(script or [])
        self.default = default
        self.calls = 0
        self.gate: asyncio.Event | None = None

    async def score(self, query, candidates, top_k=None):
        self.calls += 1
        if self.gate is not None:
            await self.gate.wait()
        action = self.script.pop(0) if self.script else self.default
        if action is not None:
            raise action
        out = [ScoredChunk(chunk=c, score=float(i), retrieval_method="reranked")
               for i, c in enumerate(reversed(candidates))]
        return out if top_k is None else out[:top_k]


def _chain(primary, fallback, *, threshold=3, cooldown=60.0, clock=None, sleep=None,
           max_wait=120.0) -> ChainReranker:
    return ChainReranker(
        primary, fallback, primary_id=primary.model, fallback_id=fallback.model,
        breaker=CircuitBreaker(threshold, cooldown, clock=clock or _Clock()),
        strict_max_wait=max_wait, sleep=sleep,
    )


# --- 1. settings ------------------------------------------------------------

_ALLOW = ["http://localhost", "http://127.0.0.1", "http://router.test"]


def _settings(**kw) -> Settings:
    base = {"_env_file": None, "model_url_allowlist": _ALLOW}
    return Settings(**{**base, **kw})


def test_settings_defaults_are_todays_behaviour():
    s = _settings()
    assert s.reranker_provider == "sidecar"
    assert s.reranker_base_url == ""
    assert s.reranker_fallback == "sidecar"
    assert s.reranker_fallback_model == "BAAI/bge-reranker-v2-m3"
    assert s.reranker_breaker_threshold == 3
    assert s.reranker_breaker_cooldown == 60.0
    assert s.reranker_strict_max_wait == 120.0


def test_settings_vllm_valid_and_case_folded():
    s = _settings(reranker_provider="VLLM", reranker_base_url=BASE, reranker_model=MODEL,
                  reranker_fallback="None")
    assert (s.reranker_provider, s.reranker_fallback) == ("vllm", "none")


def test_settings_vllm_without_base_url_names_the_key():
    with pytest.raises(ValidationError, match="RERANKER_BASE_URL"):
        _settings(reranker_provider="vllm", reranker_model=MODEL)


def test_settings_vllm_with_empty_model_names_the_key():
    with pytest.raises(ValidationError, match="RERANKER_MODEL"):
        _settings(reranker_provider="vllm", reranker_base_url=BASE, reranker_model=" ")


def test_settings_vllm_base_url_must_pass_the_registry_allowlist():
    with pytest.raises(ValidationError, match="MODEL_URL_ALLOWLIST"):
        _settings(reranker_provider="vllm", reranker_base_url="http://evil.test:8100",
                  reranker_model=MODEL)
    # Same parsed-host rule as a registry entry: a prefix trick does not pass.
    with pytest.raises(ValidationError, match="MODEL_URL_ALLOWLIST"):
        _settings(reranker_provider="vllm", reranker_base_url="http://router.test.evil.com",
                  reranker_model=MODEL)


def test_settings_missing_api_key_is_not_an_error():
    s = _settings(reranker_provider="vllm", reranker_base_url=BASE, reranker_model=MODEL)
    assert s.reranker_api_key == ""


@pytest.mark.parametrize("kw", [
    {"reranker_provider": "cohere"},
    {"reranker_fallback": "fused"},
    {"reranker_breaker_threshold": -1},
    {"reranker_breaker_cooldown": -1},
    {"reranker_strict_max_wait": -1},
])
def test_settings_refuse_bad_values(kw):
    with pytest.raises(ValidationError):
        _settings(**kw)


def test_sidecar_provider_ignores_the_vllm_keys():
    # A base URL outside the allowlist is not even looked at with provider sidecar.
    s = _settings(reranker_base_url="http://evil.test")
    assert s.reranker_provider == "sidecar"


# --- 2. chain outcomes -------------------------------------------------------


@pytest.mark.asyncio
async def test_chain_primary_ok():
    p, f = _Scorer("nemo"), _Scorer("bge")
    results, outcome = await _chain(p, f).score_with_outcome("q", _chunks(3), top_k=2)
    assert [r.chunk.id for r in results] == ["c2", "c1"]
    assert outcome.used == "nemo" and outcome.primary_error is None and not outcome.breaker_open
    assert not outcome.fell_back
    assert (p.calls, f.calls) == (1, 0)


@pytest.mark.asyncio
async def test_chain_primary_fails_fallback_answers():
    boom = RerankerHTTPError(503, "model_not_running")
    p, f = _Scorer("nemo", [boom]), _Scorer("bge")
    results, outcome = await _chain(p, f).score_with_outcome("q", _chunks(3))
    assert len(results) == 3
    assert outcome.used == "bge" and outcome.primary_error is boom and outcome.fell_back
    assert (p.calls, f.calls) == (1, 1)


@pytest.mark.asyncio
async def test_chain_malformed_primary_answer_also_falls_back():
    p, f = _Scorer("nemo", [ValueError("rerank returned duplicate indices")]), _Scorer("bge")
    _, outcome = await _chain(p, f).score_with_outcome("q", _chunks(2))
    assert outcome.used == "bge"


@pytest.mark.asyncio
async def test_chain_both_fail_raises_the_fallbacks_error_from_the_primarys():
    first = RerankerHTTPError(429, "busy")
    second = httpx.ConnectError("sidecar down")
    p, f = _Scorer("nemo", [first]), _Scorer("bge", [second])
    with pytest.raises(httpx.ConnectError) as exc:
        await _chain(p, f).score("q", _chunks(2))
    assert exc.value is second
    assert exc.value.__cause__ is first
    assert any("nemo" in n and "429" in n for n in exc.value.__notes__)


@pytest.mark.asyncio
async def test_chain_bad_top_k_is_refused_before_any_call():
    p, f = _Scorer("nemo"), _Scorer("bge")
    chain = _chain(p, f)
    with pytest.raises(ValueError, match="top_k"):
        await chain.score("q", _chunks(2), top_k=-1)
    assert (p.calls, f.calls) == (0, 0)
    assert chain.breaker.consecutive_failures == 0


@pytest.mark.asyncio
async def test_chain_cancellation_propagates_and_is_not_a_failure():
    p, f = _Scorer("nemo", [asyncio.CancelledError()]), _Scorer("bge")
    chain = _chain(p, f)
    with pytest.raises(asyncio.CancelledError):
        await chain.score("q", _chunks(2))
    assert f.calls == 0 and chain.breaker.consecutive_failures == 0


def test_chain_surface_for_the_router():
    p = SimpleNamespace(model="nemo", include_symbol_glossary=True, base_url=BASE)
    f = SimpleNamespace(model="bge", include_symbol_glossary=True, base_url=SIDECAR)
    chain = ChainReranker(p, f, primary_id="nemo", fallback_id="bge", breaker=CircuitBreaker())
    assert chain.include_symbol_glossary is True
    assert chain.model == "nemo" and chain.base_url == BASE


# --- 2. circuit breaker ------------------------------------------------------


@pytest.mark.asyncio
async def test_breaker_opens_after_threshold_and_skips_the_primary(caplog):
    caplog.set_level(logging.INFO, logger="ragstack.scoring.scorers")
    clock = _Clock()
    p, f = _Scorer("nemo", default=RerankerHTTPError(429, "busy")), _Scorer("bge")
    chain = _chain(p, f, threshold=3, cooldown=60, clock=clock)
    for _ in range(3):
        _, o = await chain.score_with_outcome("q", _chunks(2))
        assert o.used == "bge" and not o.breaker_open
    assert chain.breaker.state == BREAKER_OPEN
    _, o = await chain.score_with_outcome("q", _chunks(2))
    assert o.breaker_open and o.used == "bge" and o.primary_error is None
    assert p.calls == 3  # skipped while open
    warnings = [r for r in caplog.records if r.levelno == logging.WARNING and "OPEN" in r.getMessage()]
    assert len(warnings) == 1


@pytest.mark.asyncio
async def test_breaker_success_resets_the_count():
    p = _Scorer("nemo", [RerankerHTTPError(503), RerankerHTTPError(503), None,
                         RerankerHTTPError(503), RerankerHTTPError(503)])
    chain = _chain(p, _Scorer("bge"), threshold=3)
    for _ in range(5):
        await chain.score("q", _chunks(1))
    assert chain.breaker.state == BREAKER_CLOSED
    assert chain.breaker.consecutive_failures == 2


@pytest.mark.asyncio
async def test_breaker_half_open_single_trial_under_concurrency_then_closes(caplog):
    caplog.set_level(logging.INFO, logger="ragstack.scoring.scorers")
    clock = _Clock()
    p, f = _Scorer("nemo", [RerankerHTTPError(503)]), _Scorer("bge")
    chain = _chain(p, f, threshold=1, cooldown=60, clock=clock)
    await chain.score("q", _chunks(1))
    assert chain.breaker.state == BREAKER_OPEN
    clock.t += 61
    assert chain.breaker.state == BREAKER_HALF_OPEN
    p.gate = asyncio.Event()  # hold the trial call in flight
    trial = asyncio.create_task(chain.score_with_outcome("q", _chunks(1)))
    await asyncio.sleep(0)
    others = await asyncio.gather(*(chain.score_with_outcome("q", _chunks(1)) for _ in range(4)))
    assert all(o.used == "bge" and o.breaker_open for _, o in others)
    assert p.calls == 2  # the failure + exactly one trial
    p.gate.set()
    _, o = await trial
    assert o.used == "nemo"
    assert chain.breaker.state == BREAKER_CLOSED
    assert any("circuit closed" in r.getMessage() and r.levelno == logging.INFO
               for r in caplog.records)


@pytest.mark.asyncio
async def test_breaker_failed_trial_reopens():
    clock = _Clock()
    p = _Scorer("nemo", default=RerankerHTTPError(503))
    chain = _chain(p, _Scorer("bge"), threshold=1, cooldown=60, clock=clock)
    await chain.score("q", _chunks(1))
    clock.t += 61
    _, o = await chain.score_with_outcome("q", _chunks(1))  # the trial
    assert o.primary_error is not None and not o.breaker_open
    assert chain.breaker.state == BREAKER_OPEN
    _, o = await chain.score_with_outcome("q", _chunks(1))
    assert o.breaker_open
    assert p.calls == 2


@pytest.mark.asyncio
async def test_breaker_cancelled_trial_frees_the_trial_slot():
    clock = _Clock()
    p = _Scorer("nemo", [RerankerHTTPError(503), asyncio.CancelledError()])
    chain = _chain(p, _Scorer("bge"), threshold=1, cooldown=60, clock=clock)
    await chain.score("q", _chunks(1))
    clock.t += 61
    with pytest.raises(asyncio.CancelledError):
        await chain.score("q", _chunks(1))
    _, o = await chain.score_with_outcome("q", _chunks(1))  # next request takes the trial
    assert o.used == "nemo"


@pytest.mark.asyncio
@pytest.mark.parametrize("status", [400, 413])
async def test_request_specific_refusals_do_not_count_toward_the_breaker(status):
    """A 400 or 413 says this request was wrong, not that the primary is
    unwell: it falls back, but many in a row must not open the breaker."""
    p, f = _Scorer("nemo", default=RerankerHTTPError(status)), _Scorer("bge")
    chain = _chain(p, f, threshold=3, cooldown=60, clock=_Clock())
    for _ in range(6):
        _, o = await chain.score_with_outcome("q", _chunks(2))
        assert o.used == "bge" and not o.breaker_open and o.primary_error is not None
    assert chain.breaker.state == BREAKER_CLOSED
    assert chain.breaker.consecutive_failures == 0
    assert p.calls == 6


@pytest.mark.asyncio
async def test_request_specific_refusal_on_the_trial_frees_the_trial_slot():
    clock = _Clock()
    p = _Scorer("nemo", [RerankerHTTPError(503), RerankerHTTPError(413), None])
    chain = _chain(p, _Scorer("bge"), threshold=1, cooldown=60, clock=clock)
    await chain.score_with_outcome("q", _chunks(1))  # opens
    clock.t += 61
    _, o = await chain.score_with_outcome("q", _chunks(1))  # trial: 413, no verdict
    assert o.used == "bge"
    _, o = await chain.score_with_outcome("q", _chunks(1))  # next request takes the trial
    assert o.used == "nemo"
    assert chain.breaker.state == BREAKER_CLOSED


@pytest.mark.asyncio
async def test_breaker_threshold_zero_disables_it():
    p = _Scorer("nemo", default=RerankerHTTPError(503))
    chain = _chain(p, _Scorer("bge"), threshold=0)
    for _ in range(10):
        _, o = await chain.score_with_outcome("q", _chunks(1))
        assert not o.breaker_open
    assert p.calls == 10
    assert chain.breaker.state == BREAKER_DISABLED


# --- 6. strict mode ----------------------------------------------------------


class _Sleeps:
    def __init__(self) -> None:
        self.waits: list[float] = []

    async def __call__(self, s: float) -> None:
        self.waits.append(s)


@pytest.mark.parametrize("raw,expected", [
    ("5", 5), ("0", 0), ("120", 120), (None, None), ("", None), ("soon", None),
    ("1.5", None), ("-3", None), ("Wed, 21 Oct 2026 07:28:00 GMT", None),
])
def test_parse_retry_after(raw, expected):
    assert parse_retry_after(raw) == expected


@pytest.mark.asyncio
async def test_strict_429_then_200_waits_retry_after():
    sleeps = _Sleeps()
    p = _Scorer("nemo", [RerankerHTTPError(429, "busy", retry_after=5)])
    out = await score_strict(p, "q", _chunks(2), max_wait=120, sleep=sleeps)
    assert len(out) == 2 and sleeps.waits == [5.0] and p.calls == 2


@pytest.mark.asyncio
async def test_strict_wait_defaults_to_5_and_is_clamped():
    sleeps = _Sleeps()
    p = _Scorer("nemo", [
        RerankerHTTPError(503, "model_not_running"),       # no Retry-After → 5
        RerankerHTTPError(503, "model_starting", retry_after=300),  # → 30
        RerankerHTTPError(429, retry_after=0),             # → 1
    ])
    await score_strict(p, "q", _chunks(1), max_wait=120, sleep=sleeps)
    assert sleeps.waits == [5.0, 30.0, 1.0]


@pytest.mark.asyncio
async def test_strict_503_until_the_bound_then_unavailable():
    sleeps = _Sleeps()
    p = _Scorer("nemo", default=RerankerHTTPError(503, "model_starting", "rid-9", retry_after=30))
    with pytest.raises(RerankUnavailable) as exc:
        await score_strict(p, "q", _chunks(1), max_wait=100, sleep=sleeps)
    assert sleeps.waits == [30.0, 30.0, 30.0]  # a 4th wait would cross 100 s
    msg = str(exc.value)
    assert "nemo" in msg and "503" in msg and "rid-9" in msg and "90s" in msg
    assert exc.value.waited == 90


@pytest.mark.asyncio
async def test_strict_401_fails_immediately():
    sleeps = _Sleeps()
    p = _Scorer("nemo", [RerankerHTTPError(401, "authentication_error", "rid-1")])
    with pytest.raises(RerankUnavailable, match="401") as exc:
        await score_strict(p, "q", _chunks(1), max_wait=120, sleep=sleeps)
    assert sleeps.waits == [] and p.calls == 1
    assert exc.value.request_id == "rid-1"


@pytest.mark.asyncio
async def test_strict_cancellation_propagates():
    async def cancelled_sleep(_):
        raise asyncio.CancelledError()

    p = _Scorer("nemo", [RerankerHTTPError(429)])
    with pytest.raises(asyncio.CancelledError):
        await score_strict(p, "q", _chunks(1), max_wait=120, sleep=cancelled_sleep)


@pytest.mark.asyncio
async def test_chain_strict_uses_only_the_primary_and_bypasses_the_breaker():
    clock, sleeps = _Clock(), _Sleeps()
    p = _Scorer("nemo", [RerankerHTTPError(503)])
    f = _Scorer("bge")
    chain = _chain(p, f, threshold=1, cooldown=60, clock=clock, sleep=sleeps)
    await chain.score("q", _chunks(1))  # opens the breaker
    assert chain.breaker.state == BREAKER_OPEN
    p.script = [RerankerHTTPError(429, retry_after=2)]
    results, o = await chain.score_with_outcome("q", _chunks(2), strict=True)
    assert o.used == "nemo" and not o.fell_back and len(results) == 2
    assert sleeps.waits == [2.0]
    assert f.calls == 1  # only the earlier non-strict call
    assert chain.breaker.state == BREAKER_CLOSED  # a strict success closes it


@pytest.mark.asyncio
async def test_chain_strict_failure_never_falls_back():
    p, f = _Scorer("nemo", [RerankerHTTPError(401)]), _Scorer("bge")
    chain = _chain(p, f, sleep=_Sleeps())
    with pytest.raises(RerankUnavailable):
        await chain.score("q", _chunks(1), strict=True)
    assert f.calls == 0
    assert chain.breaker.consecutive_failures == 1  # every primary failure counts


# --- 5. VllmReranker.ready() --------------------------------------------------


async def _ready(handler, **kw):
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        return await VllmReranker(BASE, http, model=MODEL, api_key=KEY, **kw).ready()


def _setup(backends, status=200):
    def handler(request: httpx.Request) -> httpx.Response:
        assert request.url.path == "/setup"
        assert request.headers["authorization"] == f"Bearer {KEY}"
        return httpx.Response(status, json={"header": "X-Model-Router-Config",
                                            "models": [{"id": MODEL, "backends": backends}]})
    return handler


@pytest.mark.asyncio
async def test_ready_running():
    seen = {}

    def handler(request):
        seen["url"] = str(request.url)
        return _setup([{"name": "gowe-0", "state": "starting"},
                       {"name": "gowe-1", "state": "running", "partial": True}])(request)

    r = await _ready(handler)
    assert r.ready and "gowe-1" in r.detail
    assert seen["url"] == f"{BASE}/setup?model=nvidia%2FNemotron-3.5-Rerank-8B-BF16"


@pytest.mark.parametrize("backends", [
    [{"name": "b", "state": "starting"}], [{"name": "b", "state": "registered"}],
    [{"name": "b", "state": "down"}], [{"name": "b", "state": "unknown"}], [],
])
@pytest.mark.asyncio
async def test_ready_not_running(backends):
    r = await _ready(_setup(backends))
    assert not r.ready and not r.config_error


@pytest.mark.asyncio
async def test_ready_missing_backends_key_is_not_ready():
    r = await _ready(lambda req: httpx.Response(200, json={"models": [{"id": MODEL}]}))
    assert not r.ready


@pytest.mark.asyncio
async def test_ready_mismatch_is_ready_with_one_warning(caplog):
    caplog.set_level(logging.WARNING, logger="ragstack.scoring.scorers")
    handler = _setup([{"name": "b", "state": "running", "mismatch": ["max_model_len"]}])
    for _ in range(3):
        assert (await _ready(handler)).ready
    assert len([r for r in caplog.records if "mismatch" in r.getMessage()]) == 1


@pytest.mark.asyncio
async def test_ready_404_model_not_found_is_a_config_error(caplog):
    caplog.set_level(logging.ERROR, logger="ragstack.scoring.scorers")
    r = await _ready(lambda req: httpx.Response(
        404, json={"error": {"type": "model_not_found", "message": "no"}}))
    assert not r.ready and r.config_error
    assert any(rec.levelno == logging.ERROR for rec in caplog.records)
    assert KEY not in caplog.text


@pytest.mark.asyncio
async def test_ready_anything_else_is_not_ready():
    assert not (await _ready(lambda req: httpx.Response(500, text="boom"))).ready

    def down(request):
        raise httpx.ConnectError("refused")

    r = await _ready(down)
    assert not r.ready and "ConnectError" in r.detail and KEY not in r.detail


# --- 3. router-config log, retry_after ---------------------------------------


@pytest.mark.asyncio
async def test_router_config_logged_once_per_base_url_across_instances(caplog):
    caplog.set_level(logging.INFO, logger="ragstack.scoring.scorers")
    fp = {"X-Model-Router-Config": "v1:aaaa", "X-Model-Router-Backend": "mango-0"}

    def handler(request):
        return httpx.Response(200, headers=fp, json={
            "model": MODEL, "results": [{"index": 0, "relevance_score": 1.0}]})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        for _ in range(3):  # a hot swap / per-request override builds a new client each time
            await VllmReranker(BASE, http, model=MODEL).score("q", _chunks(1))
    infos = [r for r in caplog.records if "router config" in r.getMessage()
             and r.levelno == logging.INFO]
    assert len(infos) == 1


@pytest.mark.asyncio
async def test_http_error_carries_retry_after():
    def handler(request):
        return httpx.Response(429, headers={"Retry-After": "5"},
                              json={"error": {"type": "busy"}})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        with pytest.raises(RerankerHTTPError) as exc:
            await VllmReranker(BASE, http, model=MODEL).score("q", _chunks(1))
    assert exc.value.retry_after == 5 and "Retry" not in str(exc.value)


# --- 3. wiring ----------------------------------------------------------------


def _vllm_settings(monkeypatch, **kw):
    values = {
        "rerank_enabled": True, "reranker_provider": "vllm", "reranker_base_url": BASE,
        "reranker_model": MODEL, "reranker_api_key": KEY, "reranker_fallback": "sidecar",
        "reranker_timeout": 7.0, "reranker_breaker_threshold": 4,
        "reranker_breaker_cooldown": 30.0, "reranker_strict_max_wait": 50.0,
        **kw,
    }
    for k, v in values.items():
        monkeypatch.setattr(deps.settings, k, v)


@pytest.mark.asyncio
async def test_build_reranker_sidecar_is_unchanged(monkeypatch):
    monkeypatch.setattr(deps.settings, "rerank_enabled", True)
    monkeypatch.setattr(deps.settings, "reranker_provider", "sidecar")
    async with httpx.AsyncClient() as http:
        rr = deps._build_reranker(http)
    assert type(rr) is SidecarReranker
    assert rr.base_url == deps.settings.crossencoder_sidecar_url.rstrip("/")
    assert rr.model == deps.settings.reranker_model


@pytest.mark.asyncio
async def test_build_reranker_vllm_is_a_chain(monkeypatch):
    _vllm_settings(monkeypatch)
    async with httpx.AsyncClient() as http:
        rr = deps._build_reranker(http)
    assert isinstance(rr, ChainReranker)
    assert isinstance(rr.primary, VllmReranker) and isinstance(rr.fallback, SidecarReranker)
    assert rr.primary.base_url == BASE and rr.primary.model == MODEL and rr.primary.timeout == 7.0
    assert rr.primary_id == MODEL and rr.fallback_id == deps.settings.reranker_fallback_model
    assert rr.fallback.model == deps.settings.reranker_fallback_model
    assert (rr.breaker.threshold, rr.breaker.cooldown, rr.strict_max_wait) == (4, 30.0, 50.0)
    assert KEY not in repr(rr) and KEY not in str(rr.describe())
    assert rr.describe()["api_key_set"] is True


@pytest.mark.asyncio
async def test_build_reranker_vllm_without_fallback_is_the_bare_client(monkeypatch):
    _vllm_settings(monkeypatch, reranker_fallback="none")
    async with httpx.AsyncClient() as http:
        rr = deps._build_reranker(http)
    assert type(rr) is VllmReranker


@pytest.mark.asyncio
async def test_build_reranker_warns_without_a_key(monkeypatch, caplog):
    caplog.set_level(logging.WARNING, logger="ragstack.api.deps")
    _vllm_settings(monkeypatch, reranker_api_key="")
    async with httpx.AsyncClient() as http:
        rr = deps._build_reranker(http)
    assert isinstance(rr, ChainReranker)
    assert any("RERANKER_API_KEY" in r.getMessage() for r in caplog.records)


@pytest.mark.asyncio
async def test_apply_assignment_none_reverts_to_the_chain_and_entries_stay_single(monkeypatch):
    _vllm_settings(monkeypatch)
    async with httpx.AsyncClient() as http:
        app = SimpleNamespace(state=SimpleNamespace(http_client=http, reranker=None))
        entry = ModelEntry(id="rr", task="reranker", provider="vllm", base_urls=[BASE], model=MODEL)
        deps.apply_assignment(app, "reranker", entry)
        assert type(app.state.reranker) is VllmReranker  # an operator's explicit choice
        sidecar_entry = ModelEntry(id="bge-local", task="reranker", provider="sidecar",
                                   base_urls=[SIDECAR])
        deps.apply_assignment(app, "reranker", sidecar_entry)
        assert type(app.state.reranker) is SidecarReranker
        assert app.state.reranker.model == "bge-local"  # the entry's id when it names no model
        deps.apply_assignment(app, "reranker", None)
        assert isinstance(app.state.reranker, ChainReranker)


@pytest.mark.asyncio
async def test_startup_check_logs_primary_readiness_and_fallback_model(monkeypatch, caplog):
    caplog.set_level(logging.INFO, logger="ragstack.api.deps")
    _vllm_settings(monkeypatch)

    def handler(request):
        if request.url.path == "/setup":
            return httpx.Response(200, json={"models": [{"backends": [{"state": "running"}]}]})
        if request.url.path == "/health":
            return httpx.Response(200, json={"model": "BAAI/other"})
        raise AssertionError(request.url)

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        rr = deps._build_reranker(http)
        await deps._check_vllm_reranker_at_startup(rr, http)
    text = caplog.text
    assert f"reranker primary ready: {MODEL} @ {BASE}" in text
    assert "reranker fallback model mismatch" in text
    assert KEY not in text


@pytest.mark.asyncio
async def test_startup_check_is_never_fatal(monkeypatch, caplog):
    caplog.set_level(logging.INFO, logger="ragstack.api.deps")
    _vllm_settings(monkeypatch)

    def handler(request):
        raise httpx.ConnectError("nobody home")

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        rr = deps._build_reranker(http)
        await deps._check_vllm_reranker_at_startup(rr, http)
    assert f"reranker primary not ready: {MODEL} @ {BASE}" in caplog.text
    assert "could not verify the reranker fallback model" in caplog.text


@pytest.mark.asyncio
async def test_chain_ready_names_which_side_is_ready():
    def handler(request):
        if request.url.path == "/setup":
            return httpx.Response(200, json={"models": [{"backends": [{"state": "starting"}]}]})
        return httpx.Response(200, json={"status": "ok"})  # sidecar /ready

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        chain = ChainReranker(
            VllmReranker(BASE, http, model=MODEL),
            SidecarReranker(SIDECAR, http, model="bge"),
            primary_id=MODEL, fallback_id="bge", breaker=CircuitBreaker(),
        )
        r = await chain.ready()
    assert r.ready and r.degraded
    assert "primary NOT ready" in r.detail and "fallback ready" in r.detail
    assert "breaker closed" in r.detail


def test_module_sleep_is_patchable():
    assert scorers._strict_sleep is asyncio.sleep


# --- review fixes (PR #1056) -------------------------------------------------


def test_a_late_trial_failure_does_not_reopen_a_closed_breaker():
    """The trial is in flight, something else succeeds and closes the breaker,
    then the trial fails: that is one ordinary failure, not a re-open."""
    clock = _Clock()
    b = CircuitBreaker(threshold=3, cooldown=60, clock=clock)
    for _ in range(3):
        b.record_failure()
    clock.t += 61
    assert b.acquire() == "trial"
    b.record_success()  # e.g. a strict request answered meanwhile
    b.record_failure(trial=True)
    assert b.state == BREAKER_CLOSED
    assert b.consecutive_failures == 1
    assert b.acquire() == "call"


@pytest.mark.asyncio
async def test_a_non_exception_abort_of_the_trial_frees_the_trial_slot():
    clock = _Clock()
    p = _Scorer("nemo", [RerankerHTTPError(503), KeyboardInterrupt(), None])
    chain = _chain(p, _Scorer("bge"), threshold=1, cooldown=60, clock=clock)
    await chain.score_with_outcome("q", _chunks(1))
    clock.t += 61
    with pytest.raises(KeyboardInterrupt):
        await chain.score_with_outcome("q", _chunks(1))
    _, o = await chain.score_with_outcome("q", _chunks(1))
    assert o.used == "nemo"


@pytest.mark.asyncio
async def test_one_strict_request_counts_as_one_breaker_failure():
    """Three 429s inside ONE strict request must not open a threshold-3
    breaker for everyone else."""
    slept: list[float] = []

    async def sleep(d: float) -> None:
        slept.append(d)

    p = _Scorer("nemo", [RerankerHTTPError(429, "busy", retry_after=5)] * 3 + [None])
    chain = _chain(p, _Scorer("bge"), threshold=3, cooldown=60, clock=_Clock())
    chain._sleep = sleep
    _, o = await chain.score_with_outcome("q", _chunks(1), strict=True)
    assert o.used == "nemo" and len(slept) == 3
    assert chain.breaker.state == BREAKER_CLOSED

    p2 = _Scorer("nemo", default=RerankerHTTPError(401, "authentication_error"))
    chain2 = _chain(p2, _Scorer("bge"), threshold=3, cooldown=60, clock=_Clock())
    with pytest.raises(RerankUnavailable):
        await chain2.score_with_outcome("q", _chunks(1), strict=True)
    assert chain2.breaker.consecutive_failures == 1


@pytest.mark.parametrize("key", ["RERANKER_BREAKER_COOLDOWN", "RERANKER_STRICT_MAX_WAIT"])
def test_infinite_waits_are_refused(monkeypatch, key):
    from pydantic import ValidationError

    from ragstack.config import Settings

    monkeypatch.setenv(key, "inf")
    with pytest.raises(ValidationError):
        Settings(_env_file=None)


def test_settings_errors_never_print_the_input(monkeypatch):
    """A model-level validation error must not echo the settings input, whose
    first fields are API keys."""
    from pydantic import ValidationError

    from ragstack.config import Settings

    monkeypatch.setenv("OPENAI_API_KEY", "ABCDEFGHIJ-not-a-real-key")
    monkeypatch.setenv("RERANKER_API_KEY", "KLMNOPQRST-not-a-real-key")
    monkeypatch.setenv("RERANKER_PROVIDER", "vllm")
    monkeypatch.delenv("RERANKER_BASE_URL", raising=False)
    with pytest.raises(ValidationError) as ei:
        Settings(_env_file=None)
    text = str(ei.value)
    assert "RERANKER_BASE_URL" in text
    assert "ABCDE" not in text and "KLMNO" not in text and "input_value" not in text
