"""Capture what the PYTHON embedding and reranking clients send and decide.

The Go packages ``tenantapi/embed`` and ``tenantapi/rerank`` are ports of
``ragstack/embedders.py``, ``embed_pool.py``, ``embed_input.py``,
``scoring/scorers.py`` and the reranker parts of ``api/deps.py`` and
``api/routers/query.py``. This script runs THAT code against a throwaway
recording HTTP server bound to 127.0.0.1 port 0 (this process's own server,
nothing else) and writes, per case, every request it received (method, path,
the headers that are not transport noise, with the test key replaced by
``<KEY>``, and the body bytes) plus what the Python code returned or raised.

Usage (from the repository root)::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \\
        go/internal/tenantapi/embed/testdata/gen_golden.py embed OUT.json
    ... gen_golden.py rerank OUT.json

The Go tests run it into a temp file whenever Python is available and compare
with the committed copies (``embed/testdata/golden.json``,
``rerank/testdata/golden.json``); the committed copies are what the Go code is
held to when Python is absent.

SAFETY: every URL handed to the Python code is the recording server's; the
script refuses to run a case whose settings name any other host. The process
environment is cleared before ``ragstack`` is imported, and the working
directory is a fresh temp dir, so no ``.env`` or deployed setting is read.
"""
from __future__ import annotations

import os
import sys
import tempfile

# Clear the environment BEFORE importing ragstack: config.py builds a module
# level Settings() from the environment and a .env in the working directory.
_KEEP = {"PATH", "PYTHONPATH", "HOME", "LANG", "LC_ALL", "TMPDIR"}
for _k in list(os.environ):
    if _k not in _KEEP:
        del os.environ[_k]
# The output path is resolved before the working directory changes.
OUT_PATH = os.path.abspath(sys.argv[2]) if len(sys.argv) > 2 else ""
os.chdir(tempfile.mkdtemp(prefix="gen-golden-"))

import asyncio  # noqa: E402
import json  # noqa: E402
import random  # noqa: E402
import threading  # noqa: E402
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer  # noqa: E402
from types import SimpleNamespace  # noqa: E402
from typing import Any  # noqa: E402
from urllib.parse import urlsplit  # noqa: E402

import httpx  # noqa: E402

from ragstack import embed_input as ei  # noqa: E402
from ragstack.api import deps  # noqa: E402
from ragstack.api import model_registry as mr  # noqa: E402
from ragstack.api.routers import query as qr  # noqa: E402
from ragstack.collection_store import CollectionSpec  # noqa: E402
from ragstack.config import Settings, url_allowed  # noqa: E402
from ragstack.embedders import embed_as  # noqa: E402
from ragstack.models import Chunk  # noqa: E402
from ragstack.observability.fallbacks import degraded_reason  # noqa: E402
from ragstack.scoring import scorers as sc  # noqa: E402

KEY = "sk-test-0123456789abcdef-SECRET"
RKEY = "rk-test-fedcba9876543210-SECRET"
#: Headers compared byte for byte. Everything else (User-Agent, Accept,
#: Accept-Encoding, Connection, Host, Content-Length) is transport noise;
#: Content-Length follows from the body.
KEPT_HEADERS = ("content-type", "authorization", "x-model-router-fallback")


# --------------------------------------------------------------------------- #
# Recording server
# --------------------------------------------------------------------------- #

class Recorder:
    def __init__(self) -> None:
        self.lock = threading.Lock()
        self.requests: list[dict[str, Any]] = []
        self.responses: list[tuple[int, dict[str, str], bytes]] = []

    def reset(self, responses: list[tuple[int, dict[str, str], Any]]) -> None:
        with self.lock:
            self.requests = []
            self.responses = [
                (st, hd, b if isinstance(b, bytes) else json.dumps(b).encode())
                for st, hd, b in responses
            ]


REC = Recorder()


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a: Any) -> None:  # silence
        pass

    def _serve(self) -> None:
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else b""
        hdrs = {}
        for k in KEPT_HEADERS:
            v = self.headers.get(k)
            if v is not None:
                hdrs[k] = v.replace(KEY, "<KEY>").replace(RKEY, "<KEY>")
        with REC.lock:
            REC.requests.append({
                "method": self.command, "path": self.path, "headers": hdrs,
                "body": body.decode("utf-8"),
            })
            if REC.responses:
                st, hd, out = REC.responses.pop(0)
            else:
                st, hd, out = 599, {}, b'{"error":"no canned response"}'
        self.send_response(st)
        self.send_header("Content-Type", "application/json")
        for k, v in hd.items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    do_POST = _serve
    do_GET = _serve


SERVER = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
BASE = f"http://127.0.0.1:{SERVER.server_address[1]}"
threading.Thread(target=SERVER.serve_forever, daemon=True).start()


def scrub(s: Any) -> Any:
    """Replace the server's base URL by {base} in captured strings."""
    if isinstance(s, str):
        return s.replace(BASE, "{base}").replace(KEY, "<KEY>").replace(RKEY, "<KEY>")
    if isinstance(s, list):
        return [scrub(x) for x in s]
    if isinstance(s, dict):
        return {k: scrub(v) for k, v in s.items()}
    return s


def expand(v: Any) -> Any:
    if isinstance(v, str):
        return v.replace("{base}", BASE)
    if isinstance(v, list):
        return [expand(x) for x in v]
    if isinstance(v, dict):
        return {k: expand(x) for k, x in v.items()}
    return v


def make_settings(env: dict[str, str]) -> Settings:
    env = expand(env)
    for k, v in env.items():
        if "://" in v and BASE not in v and k != "MODEL_URL_ALLOWLIST":
            raise SystemExit(f"refusing case: {k}={v!r} is not the recording server")
    saved = dict(os.environ)
    try:
        os.environ.update(env)
        s = Settings(_env_file=None)
    finally:
        os.environ.clear()
        os.environ.update(saved)
    # Belt and braces: no default URL may survive into a case.
    for name in ("embedding_sidecar_url", "crossencoder_sidecar_url", "reranker_base_url"):
        url = getattr(s, name)
        if url and BASE not in url:
            setattr(s, name, BASE + "/unset-" + name)
    s.embedding_endpoints = [u for u in s.embedding_endpoints if BASE in u]
    return s


def install(s: Settings) -> None:
    deps.settings = s
    qr.settings = s


def exc_record(e: BaseException) -> dict[str, Any]:
    return scrub({"class": type(e).__name__, "message": str(e),
                  "degraded_reason": degraded_reason(e),
                  "status_code": getattr(e, "status_code", None)})


# --------------------------------------------------------------------------- #
# Embedding
# --------------------------------------------------------------------------- #

def ok_openai(vecs: list[list[float]], order: list[int] | None = None) -> tuple:
    idx = order or list(range(len(vecs)))
    return (200, {}, {"data": [{"index": i, "embedding": vecs[i], "object": "embedding"}
                               for i in idx], "model": "m"})


def ok_sidecar(vecs: list[list[float]]) -> tuple:
    return (200, {}, {"embeddings": vecs})


V5 = [0.5, -0.25, 0.125, 3.0, 1e-3]
V4 = [0.1, 0.2, 0.3, 0.4]

BASE_ENV = {
    "EMBEDDING_API": "openai",
    "EMBEDDING_MODEL": "m1",
    "EMBEDDING_SIDECAR_URL": "{base}",
    "OPENAI_API_KEY": KEY,
    "EMBEDDING_MODEL_DIM": "4",
}


def env(**kw: str) -> dict[str, str]:
    out = dict(BASE_ENV)
    for k, v in kw.items():
        if v is None:
            out.pop(k, None)
        else:
            out[k] = v
    return out


def spec(**kw: Any) -> dict[str, Any]:
    out = {"id": "c1", "collection": "phys_c1", "embedding_api": "openai",
           "embedding_model": "m1", "embedding_model_dim": 4,
           "embedding_sidecar_url": "{base}"}
    out.update(kw)
    return out


EMBED_CASES: list[dict[str, Any]] = [
    {"name": "tenant_openai_plain", "env": env(), "spec": None, "query": "what is x?",
     "responses": [ok_openai([V4])]},
    {"name": "tenant_openai_no_key", "env": env(OPENAI_API_KEY=None), "spec": None,
     "query": "q", "responses": [ok_openai([V4])]},
    {"name": "tenant_extra_and_query_extra",
     "env": env(EMBEDDING_EXTRA_BODY='{"a":1,"b":{"c":[1.5,true,null,"s"]},"z":1e-7}',
                EMBEDDING_QUERY_PREFIX='"query: "',
                EMBEDDING_QUERY_EXTRA_BODY='{"b":"override","q":1.0}'),
     "spec": None, "query": "q1", "responses": [ok_openai([V4])]},
    {"name": "tenant_extra_unsorted_keys",
     "note": "key order only: Python keeps the env's key order, Go sorts",
     "key_order_only": True,
     "env": env(EMBEDDING_EXTRA_BODY='{"zeta":1,"alpha":2}'), "spec": None, "query": "q",
     "responses": [ok_openai([V4])]},
    {"name": "tenant_normalize_and_prefix",
     "env": env(EMBEDDING_INPUT_NORMALIZE="uppercase,strip_whitespace",
                EMBEDDING_QUERY_PREFIX='"Instruct: find\\nQuery: "'),
     "spec": None, "query": " straße\tdie ﬁx  ǰ  x　y\x1cz ",
     "responses": [ok_openai([V4])]},
    {"name": "tenant_unicode_escapes",
     "env": env(EMBEDDING_EXTRA_BODY='{"s":"quote\\" back\\\\ \\u2028 \\u0001 \\u007f \\u00e9 \\ud83d\\ude00 </>&"}'),
     "spec": None,
     "query": "a\"b\\c d e\x01f\x7fgéh\U0001F600i</script>&\n\t\r\b\f",
     "responses": [ok_openai([V4])]},
    {"name": "tenant_float_spelling",
     "env": env(EMBEDDING_EXTRA_BODY=(
         '{"f1":1.0,"f2":1e16,"f3":1e-5,"f4":0.1,"f5":123456789012345678,'
         '"f6":-0.0,"f7":1E+2,"f8":2.5e-300,"f9":-0,"g1":1.5e15,"g2":1.2345678901234567e-7,'
         '"g3":100000000000000000000000,"g4":0.0001,"g5":12345678901234567890.0}')),
     "spec": None, "query": "q", "responses": [ok_openai([V4])]},
    {"name": "tenant_role_defaults_not_inherited_by_spec",
     "env": env(EMBEDDING_QUERY_PREFIX='"tenant: "', EMBEDDING_QUERY_EXTRA_BODY='{"t":1}'),
     "spec": spec(), "query": "q", "responses": [ok_openai([V4])]},
    {"name": "spec_inherits_tenant_extra_with_roles",
     "env": env(EMBEDDING_EXTRA_BODY='{"modality":"codon","mode":"x"}',
                EMBEDDING_MODEL_DIM="5"),
     "spec": spec(embedding_model_dim=5, embedding_query_prefix="q: ",
                  embedding_query_extra_body={"mode": "query", "zz": [1, 2]},
                  embedding_output_dim=3),
     "query": "hello", "responses": [ok_openai([V5])]},
    {"name": "spec_other_model_gets_defaults",
     "env": env(EMBEDDING_EXTRA_BODY='{"modality":"codon"}',
                EMBEDDING_INPUT_NORMALIZE="uppercase"),
     "spec": spec(embedding_model="m2"), "query": "Hello There",
     "responses": [ok_openai([V4])]},
    {"name": "spec_own_extra_replaces",
     "env": env(EMBEDDING_EXTRA_BODY='{"modality":"codon","k":1}'),
     "spec": spec(embedding_extra_body={"k": 2}), "query": "q",
     "responses": [ok_openai([V4])]},
    {"name": "spec_empty_extra_sends_none",
     "env": env(EMBEDDING_EXTRA_BODY='{"modality":"codon"}'),
     "spec": spec(embedding_extra_body={}), "query": "q",
     "responses": [ok_openai([V4])]},
    {"name": "spec_sidecar_prefix",
     "env": env(), "spec": spec(embedding_api="sidecar", embedding_query_prefix="p: "),
     "query": "q", "responses": [ok_sidecar([V4])]},
    {"name": "tenant_sidecar_ignores_extra",
     "env": env(EMBEDDING_API="sidecar", EMBEDDING_EXTRA_BODY='{"x":1}',
                EMBEDDING_QUERY_PREFIX='"s: "'),
     "spec": None, "query": "q", "responses": [ok_sidecar([V4])]},
    {"name": "spec_endpoints_single",
     "env": env(), "spec": spec(embedding_endpoints=["{base}/only/"]), "query": "q",
     "responses": [ok_openai([V4])]},
    {"name": "spec_no_url_uses_tenant_sidecar_url",
     "env": env(EMBEDDING_SIDECAR_URL="{base}/tenant"), "spec": spec(embedding_sidecar_url=""),
     "query": "q", "responses": [ok_openai([V4])]},
    {"name": "pooled_failover_503",
     "env": env(EMBEDDING_ENDPOINTS="{base}/a,{base}/b"), "spec": None, "query": "q",
     "responses": [(503, {}, {"error": "busy"}), ok_openai([V4])]},
    {"name": "pooled_failover_429",
     "env": env(EMBEDDING_ENDPOINTS="{base}/a,{base}/b"), "spec": None, "query": "q",
     "responses": [(429, {}, {"error": "busy"}), ok_openai([V4])]},
    {"name": "pooled_400_no_failover",
     "env": env(EMBEDDING_ENDPOINTS="{base}/a,{base}/b"), "spec": None, "query": "q",
     "responses": [(400, {}, {"error": "bad"}), ok_openai([V4])]},
    {"name": "pooled_all_fail",
     "env": env(EMBEDDING_ENDPOINTS="{base}/a,{base}/b"), "spec": None, "query": "q",
     "responses": [(500, {}, {}), (502, {}, {})]},
    {"name": "single_500",
     "env": env(), "spec": None, "query": "q", "responses": [(500, {}, {})]},
    {"name": "output_dim_short_answer",
     "env": env(EMBEDDING_MODEL_DIM="5"),
     "spec": spec(embedding_model_dim=5, embedding_output_dim=4), "query": "q",
     "responses": [ok_openai([[0.1, 0.2, 0.3]])]},
    {"name": "output_dim_zero_head",
     "env": env(EMBEDDING_MODEL_DIM="5"),
     "spec": spec(embedding_model_dim=5, embedding_output_dim=2), "query": "q",
     "responses": [ok_openai([[0.0, 0.0, 1.0, 2.0, 3.0]])]},
    {"name": "spec_openai_without_model",
     "env": env(), "spec": spec(embedding_model=""), "query": "q", "responses": []},
]


async def run_embed_case(case: dict[str, Any]) -> dict[str, Any]:
    s = make_settings(case["env"])
    install(s)
    REC.reset(case["responses"])
    out: dict[str, Any] = {"name": case["name"], "env": case["env"], "spec": case["spec"],
                           "query": case["query"], "responses": [
                               {"status": st, "headers": hd, "body": b if not isinstance(b, bytes)
                                else b.decode()} for st, hd, b in case["responses"]]}
    for k in ("note", "key_order_only"):
        if k in case:
            out[k] = case[k]
    async with httpx.AsyncClient() as http:
        try:
            if case["spec"] is None:
                emb = deps._build_embedder(http)
                policy = ei.resolve_policy(s)
            else:
                sp = CollectionSpec(**expand(case["spec"]))
                emb = deps._embedder_for_spec(http, sp)
                policy = ei.resolve_policy(s, sp)
            out["policy"] = policy_record(policy)
            vecs = await embed_as(emb, [case["query"]], role="query")
            out["vector"] = vecs[0]
        except Exception as e:  # noqa: BLE001
            out["error"] = exc_record(e)
    out["requests"] = scrub(REC.requests)
    return out


def policy_record(p: ei.EmbedInputPolicy) -> dict[str, Any]:
    return {
        "extra_body": p.extra_body, "normalize": list(p.normalize), "max_chars": p.max_chars,
        "overflow": p.overflow, "query_prefix": p.query_prefix,
        "passage_prefix": p.passage_prefix, "query_extra_body": p.query_extra_body,
        "output_dim": p.output_dim, "body_for_query": p.body_for("query"),
        "body_for_passage": p.body_for("passage"),
    }


POLICY_ENVS = {
    "plain": env(),
    "full": env(EMBEDDING_EXTRA_BODY='{"a":1}', EMBEDDING_INPUT_NORMALIZE="strip_whitespace",
                EMBEDDING_MAX_INPUT_CHARS="10", EMBEDDING_INPUT_OVERFLOW="refuse",
                EMBEDDING_QUERY_PREFIX='"Q: "', EMBEDDING_PASSAGE_PREFIX='"P: "',
                EMBEDDING_QUERY_EXTRA_BODY='{"r":"q"}'),
    "sidecar": env(EMBEDDING_API="sidecar", EMBEDDING_EXTRA_BODY='{"a":1}',
                   EMBEDDING_QUERY_EXTRA_BODY='{"r":"q"}', EMBEDDING_MAX_INPUT_CHARS="3"),
}
POLICY_SPECS = {
    "none": None,
    "same_backend": spec(),
    "same_backend_empty_model": spec(embedding_model=""),
    "other_model": spec(embedding_model="m2"),
    "other_api": spec(embedding_api="sidecar"),
    "own_fields": spec(embedding_extra_body={"b": 2}, embedding_input_normalize=["uppercase"],
                       embedding_max_input_chars=0, embedding_input_overflow="warn",
                       embedding_query_prefix="sq: ", embedding_passage_prefix="sp: ",
                       embedding_query_extra_body={"r": "s"}, embedding_output_dim=2),
    "roles_only": spec(embedding_query_prefix="", embedding_query_extra_body={},
                       embedding_output_dim=None),
    "sidecar_roles": spec(embedding_api="sidecar", embedding_query_prefix="x: ",
                          embedding_max_input_chars=5),
}
MEASURE_TEXTS = ["", "abc", " a b c ", "abcdefghijk", "ééééé 　x",
                 "a\x1cb\x1dc\x1ed\x1ff", "12345678"]


def policy_table() -> list[dict[str, Any]]:
    rows = []
    for en, e in POLICY_ENVS.items():
        s = make_settings(e)
        for sn, sp in POLICY_SPECS.items():
            row: dict[str, Any] = {"env_name": en, "env": e, "spec_name": sn, "spec": sp}
            try:
                spec_obj = CollectionSpec(**expand(sp)) if sp is not None else None
                p = ei.resolve_policy(s, spec_obj)
                row["policy"] = policy_record(p)
                row["measure"] = [{"text": t, "query": p.measure(t, "query"),
                                   "passage": p.measure(t, "passage"),
                                   "over_query": p.over_limit(t, "query"),
                                   "prepared_query": p.prepared([t], "query")[0]}
                                  for t in MEASURE_TEXTS]
            except Exception as ex:  # noqa: BLE001
                row["error"] = exc_record(ex)
            rows.append(row)
    return rows


def finish_vectors() -> list[dict[str, Any]]:
    rng = random.Random(1061)
    rows = []
    for dim, n in ((8, 8), (8, 3), (16, 5), (768, 256), (4096, 1024), (5, 1), (3, 3)):
        v = [rng.uniform(-1, 1) * (10 ** rng.randint(-8, 3)) for _ in range(dim)]
        rows.append({"in": v, "n": n, "out": ei.slice_and_normalize(v, n)})
    rows.append({"in": [0.0, 0.0, 5.0], "n": 2, "out": ei.slice_and_normalize([0.0, 0.0, 5.0], 2)})
    rows.append({"in": [1e-200, 1e-200], "n": 2, "out": ei.slice_and_normalize([1e-200, 1e-200], 2)})
    rows.append({"in": [1e200, 1e200], "n": 1, "out": ei.slice_and_normalize([1e200, 1e200], 1)})
    rows.append({"in": [3, 4], "n": 2, "out": ei.slice_and_normalize([3, 4], 2)})
    return rows


def unicode_tables() -> dict[str, Any]:
    space, upper = [], []
    for cp in range(0x110000):
        if 0xD800 <= cp <= 0xDFFF:
            continue
        c = chr(cp)
        if c.isspace():
            space.append(cp)
        u = c.upper()
        if u != c:
            upper.append([cp, u])
    return {"isspace": space, "upper": upper}


# --------------------------------------------------------------------------- #
# Reranking
# --------------------------------------------------------------------------- #

def chunks(n: int, glossary_every: int = 2) -> list[Chunk]:
    out = []
    for i in range(n):
        out.append(Chunk(
            id=f"ch{i}", doc_id="d", content=f"doc {i} text é\"\\",
            symbol_glossary=(f"g{i}: sym" if i % glossary_every == 0 else ""),
        ))
    return out


R_ENV = {
    "RERANK_ENABLED": "true",
    "CROSSENCODER_SIDECAR_URL": "{base}/side",
    "RERANKER_MODEL": "BAAI/bge-reranker-base",
    "EMBEDDING_SIDECAR_URL": "{base}",
}


def renv(**kw: str | None) -> dict[str, str]:
    out = dict(R_ENV)
    for k, v in kw.items():
        if v is None:
            out.pop(k, None)
        else:
            out[k] = v
    return out


VLLM = dict(RERANKER_PROVIDER="vllm", RERANKER_BASE_URL="{base}/router",
            RERANKER_MODEL="nvidia/nemotron-rerank", RERANKER_API_KEY=RKEY,
            RERANKER_FALLBACK_MODEL="BAAI/bge-reranker-v2-m3")


def side_ok(scores: list[float], indices: list[int]) -> tuple:
    return (200, {}, {"scores": scores, "indices": indices})


def vllm_ok(pairs: list[tuple[int, float]]) -> tuple:
    return (200, {"X-Model-Router-Config": "cfg1"},
            {"model": "nvidia/nemotron-rerank",
             "results": [{"index": i, "relevance_score": s} for i, s in pairs]})


MODELS_FILE = {
    "models": [
        {"id": "side-x", "task": "reranker", "provider": "sidecar",
         "base_urls": ["{base}/regside", "{base}/ignored"], "model": " "},
        {"id": "side-m", "task": "reranker", "provider": "openai",
         "base_urls": ["{base}/regside2"], "model": "bge-m"},
        {"id": "vllm-y", "task": "reranker", "provider": "vllm",
         "base_urls": ["{base}/regvllm/"], "model": "bge-v2"},
        {"id": "vllm-nomodel", "task": "reranker", "provider": "vllm",
         "base_urls": ["{base}/x"], "model": ""},
        {"id": "llm-z", "task": "llm", "provider": "openai", "base_urls": ["{base}/llm"]},
    ],
    "assignments": {},
}

RERANK_CASES: list[dict[str, Any]] = [
    {"name": "sidecar_default_glossary", "env": renv(), "n": 3, "top_k": 2,
     "responses": [side_ok([0.9, 0.5], [2, 0])]},
    {"name": "sidecar_no_glossary", "env": renv(RERANK_INCLUDE_SYMBOL_GLOSSARY="false"),
     "n": 3, "top_k": None, "responses": [side_ok([0.9, 0.5, 0.1], [1, 0, 2])]},
    {"name": "sidecar_top_k_over_pool", "env": renv(), "n": 2, "top_k": 9,
     "responses": [side_ok([0.9, 0.5], [1, 0])]},
    {"name": "sidecar_dup_index", "env": renv(), "n": 3, "top_k": 3,
     "responses": [side_ok([0.9, 0.5, 0.1], [1, 1, 2])]},
    {"name": "sidecar_missing_key", "env": renv(), "n": 2, "top_k": 2,
     "responses": [(200, {}, {"scores": [1.0]})]},
    {"name": "sidecar_500", "env": renv(), "n": 2, "top_k": 2, "responses": [(500, {}, {})]},
    {"name": "vllm_no_fallback_sorted_ties", "env": renv(**VLLM, RERANKER_FALLBACK="none"),
     "n": 4, "top_k": 3,
     "responses": [vllm_ok([(3, 0.5), (1, 2.0), (0, 0.5), (2, -1.25)])]},
    {"name": "vllm_no_key", "env": renv(**{**VLLM, "RERANKER_API_KEY": None},
                                        RERANKER_FALLBACK="none"),
     "n": 1, "top_k": None, "responses": [vllm_ok([(0, 1)])]},
    {"name": "vllm_chain_primary_500", "env": renv(**VLLM), "n": 3, "top_k": 2,
     "responses": [(500, {"X-Model-Router-Request-Id": "rid-1"},
                    {"error": {"type": "internal_error", "message": "boom"}}),
                   side_ok([0.7, 0.2], [1, 2])]},
    {"name": "vllm_chain_primary_400_config", "env": renv(**VLLM), "n": 2, "top_k": 2,
     "responses": [(400, {}, {"error": {"type": "invalid_request_error",
                                        "message": "truncate_prompt_tokens too large"}}),
                   side_ok([0.7, 0.2], [0, 1])]},
    {"name": "vllm_chain_both_fail", "env": renv(**VLLM), "n": 2, "top_k": 2,
     "responses": [(503, {"Retry-After": "7"}, {"error": {"type": "model_starting"}}),
                   (503, {}, {})]},
    {"name": "vllm_short_list", "env": renv(**VLLM, RERANKER_FALLBACK="none"), "n": 3,
     "top_k": 3, "responses": [vllm_ok([(0, 1.0), (1, 0.5)])]},
    {"name": "vllm_bad_score", "env": renv(**VLLM, RERANKER_FALLBACK="none"), "n": 2,
     "top_k": 2, "responses": [(200, {}, {"results": [{"index": 0, "relevance_score": "x"},
                                                      {"index": 1, "relevance_score": 1}]})]},
    {"name": "vllm_bool_index", "env": renv(**VLLM, RERANKER_FALLBACK="none"), "n": 2,
     "top_k": 2, "responses": [(200, {}, {"results": [{"index": True, "relevance_score": 1},
                                                      {"index": 0, "relevance_score": 1}]})]},
    {"name": "vllm_float_index", "env": renv(**VLLM, RERANKER_FALLBACK="none"), "n": 1,
     "top_k": 1, "responses": [(200, {}, {"results": [{"index": 0.0, "relevance_score": 1}]})]},
    {"name": "vllm_top_k_zero", "env": renv(**VLLM, RERANKER_FALLBACK="none"), "n": 2,
     "top_k": 0, "responses": []},
    {"name": "override_sidecar_entry", "env": renv(), "override": "side-x", "n": 2,
     "top_k": 2, "responses": [side_ok([0.3, 0.2], [1, 0])]},
    {"name": "override_openai_provider_is_sidecar", "env": renv(), "override": "side-m",
     "n": 1, "top_k": 1, "responses": [side_ok([0.3], [0])]},
    {"name": "override_vllm_entry", "env": renv(RERANKER_API_KEY=RKEY), "override": "vllm-y",
     "n": 2, "top_k": None, "responses": [vllm_ok([(0, 0.1), (1, 0.9)])]},
    {"name": "override_vllm_entry_fails_no_chain", "env": renv(**VLLM), "override": "vllm-y",
     "n": 2, "top_k": None, "responses": [(500, {}, {})]},
    {"name": "override_unknown", "env": renv(), "override": "nope", "n": 1, "top_k": 1,
     "responses": []},
    {"name": "override_wrong_task", "env": renv(), "override": "llm-z", "n": 1, "top_k": 1,
     "responses": []},
    {"name": "override_vllm_without_model", "env": renv(), "override": "vllm-nomodel",
     "n": 1, "top_k": 1, "responses": []},
    {"name": "strict_chain_429_then_ok", "env": renv(**VLLM, RERANKER_STRICT_MAX_WAIT="10"),
     "strict": True, "n": 2, "top_k": 2,
     "responses": [(429, {"Retry-After": "2"}, {"error": {"type": "busy"}}),
                   (503, {"Retry-After": "100"}, {"error": {"type": "model_starting"}}),
                   (429, {}, {}),
                   vllm_ok([(0, 0.1), (1, 0.9)])]},
    {"name": "strict_chain_wait_bound", "env": renv(**VLLM, RERANKER_STRICT_MAX_WAIT="6"),
     "strict": True, "n": 2, "top_k": 2,
     "responses": [(429, {"Retry-After": "5"}, {"error": {"type": "busy"}}),
                   (429, {"Retry-After": "5", "X-Model-Router-Request-Id": "rid-9"},
                    {"error": {"type": "busy"}})]},
    {"name": "strict_chain_500", "env": renv(**VLLM), "strict": True, "n": 2, "top_k": 2,
     "responses": [(500, {"X-Model-Router-Request-Id": "rid-5"}, {})]},
    {"name": "strict_sidecar_default_500", "env": renv(), "strict": True, "n": 2, "top_k": 2,
     "responses": [(500, {}, {})]},
    {"name": "strict_override_vllm_ok", "env": renv(), "strict": True, "override": "vllm-y",
     "n": 2, "top_k": 1, "responses": [vllm_ok([(0, 0.1), (1, 0.9)])]},
    {"name": "rerank_disabled", "env": renv(RERANK_ENABLED="false"), "n": 2, "top_k": 2,
     "responses": []},
    {"name": "assignment_replaces_default", "env": renv(**VLLM, RERANK_ENABLED="false"),
     "assign": "side-m", "n": 1, "top_k": 1, "responses": [side_ok([0.3], [0])]},
    {"name": "empty_pool", "env": renv(), "n": 0, "top_k": 2, "responses": []},
]


def models_file(assign: str | None) -> str:
    data = expand(MODELS_FILE)
    data = json.loads(json.dumps(data))
    if assign:
        data["assignments"] = {"reranker": assign}
    path = os.path.join(tempfile.mkdtemp(prefix="models-"), "models.json")
    with open(path, "w") as f:
        json.dump(data, f)
    return path


async def run_rerank_case(case: dict[str, Any]) -> dict[str, Any]:
    s = make_settings(case["env"])
    install(s)
    REC.reset(case["responses"])
    out: dict[str, Any] = {k: case[k] for k in ("name", "env", "n", "top_k")}
    for k in ("override", "strict", "assign"):
        if k in case:
            out[k] = case[k]
    out["responses"] = [{"status": st, "headers": hd, "body": b} for st, hd, b in case["responses"]]
    sleeps: list[float] = []

    async def fake_sleep(d: float) -> None:
        sleeps.append(d)

    sc._strict_sleep = fake_sleep
    cands = chunks(case["n"])
    async with httpx.AsyncClient() as http:
        app = SimpleNamespace(state=SimpleNamespace(http_client=http))
        app.state.reranker = deps._build_reranker(http)
        registry = mr.ModelRegistry.load(models_file(case.get("assign")),
                                         allowlist=s.model_url_allowlist)
        for task, mid in list(registry.assignments.items()):
            entry = registry.get(mid)
            if entry is not None:
                try:
                    deps.apply_assignment(app, task, entry)
                except Exception as e:  # noqa: BLE001
                    out["assignment_error"] = exc_record(e)
        default = app.state.reranker
        if isinstance(default, sc.ChainReranker):
            default._sleep = None  # use the module sleep (patched above)
        try:
            reranker = qr._override_model(deps.build_reranker_for, registry, http,
                                          case.get("override"), default)
        except Exception as e:  # noqa: BLE001
            out["override_error"] = {"class": type(e).__name__,
                                     "status_code": getattr(e, "status_code", None),
                                     "detail": scrub(getattr(e, "detail", str(e)))}
            out["requests"] = scrub(REC.requests)
            return out
        out["reranker"] = describe(reranker)
        scored = [sc.ScoredChunk(chunk=c, score=1.0 / (60 + i + 1), retrieval_method="hybrid")
                  for i, c in enumerate(cands)]
        degraded: list[Any] = []
        report = qr.RerankReport()
        try:
            res = await qr._maybe_rerank(reranker, "what is é?", scored, case["top_k"],
                                         degraded, shared=reranker is default,
                                         strict=bool(case.get("strict")), report=report)
            out["result"] = [[r.chunk.id, r.score, r.retrieval_method] for r in res]
        except Exception as e:  # noqa: BLE001
            out["error"] = exc_record(e)
        out["degraded"] = scrub([d.model_dump() for d in degraded])
        out["reranker_model"] = report.model
        out["sleeps"] = sleeps
        if isinstance(reranker, sc.ChainReranker):
            out["breaker"] = {"state": reranker.breaker.state,
                              "failures": reranker.breaker.consecutive_failures}
    out["requests"] = scrub(REC.requests)
    return out


def describe(r: Any) -> Any:
    if r is None:
        return None
    if isinstance(r, sc.ChainReranker):
        return {"kind": "chain", "primary": describe(r.primary), "fallback": describe(r.fallback),
                "primary_id": r.primary_id, "fallback_id": r.fallback_id,
                "threshold": r.breaker.threshold, "cooldown": r.breaker.cooldown,
                "strict_max_wait": r.strict_max_wait}
    if isinstance(r, sc.VllmReranker):
        return scrub({"kind": "vllm", "base_url": r.base_url, "model": r.model,
                      "timeout": r.timeout, "glossary": r.include_symbol_glossary,
                      "truncate_prompt_tokens": r.truncate_prompt_tokens,
                      "key_set": r.describe()["api_key_set"]})
    return scrub({"kind": "sidecar", "base_url": r.base_url, "model": r.model,
                  "glossary": r.include_symbol_glossary})


async def truncation_cases() -> list[dict[str, Any]]:
    rows = []
    async with httpx.AsyncClient() as http:
        for t in (-1, 1, 512, 0, -2, True, 1.5):
            row: dict[str, Any] = {"truncate_prompt_tokens": t if not isinstance(t, bool) else "true"}
            try:
                r = sc.VllmReranker(BASE + "/t", http, model="m", truncate_prompt_tokens=t)
                REC.reset([vllm_ok([(0, 1.0)])])
                await r.score("q", chunks(1), top_k=None)
                row["requests"] = scrub(REC.requests)
            except Exception as e:  # noqa: BLE001
                row["error"] = exc_record(e)
            rows.append(row)
    return rows


def breaker_trace() -> list[dict[str, Any]]:
    """A scripted breaker run on a fake clock: every step's decision/state."""
    now = [100.0]
    b = sc.CircuitBreaker(3, 60.0, clock=lambda: now[0])
    script = [
        ("acquire",), ("fail",), ("acquire",), ("fail",), ("acquire",), ("ok",),
        ("acquire",), ("fail",), ("fail",), ("fail",), ("acquire",), ("advance", 59.9),
        ("acquire",), ("advance", 0.1), ("acquire",), ("acquire",), ("fail_trial",),
        ("acquire",), ("advance", 60), ("acquire",), ("release",), ("acquire",),
        ("ok",), ("acquire",), ("fail",), ("fail",), ("fail",), ("advance", 61),
        ("acquire",), ("ok",), ("fail_trial",), ("acquire",), ("fail",),
    ]
    rows = []
    for step in script:
        op = step[0]
        r: dict[str, Any] = {"op": op}
        if op == "acquire":
            r["decision"] = b.acquire()
        elif op == "fail":
            b.record_failure()
        elif op == "fail_trial":
            b.record_failure(trial=True)
        elif op == "ok":
            b.record_success()
        elif op == "release":
            b.release_trial()
        elif op == "advance":
            now[0] += step[1]
            r["by"] = step[1]
        r["state"] = b.state
        r["failures"] = b.consecutive_failures
        rows.append(r)
    b0 = sc.CircuitBreaker(0, 60.0, clock=lambda: now[0])
    for _ in range(5):
        b0.record_failure()
    rows.append({"op": "disabled", "decision": b0.acquire(), "state": b0.state,
                 "failures": b0.consecutive_failures})
    return rows


def allowlist_table() -> list[dict[str, Any]]:
    lists = [
        [], ["http://localhost", "http://127.0.0.1"], ["http://localhost:9005"],
        ["https://router.example"], ["http://Host.Example"], ["http://bad:port", "http://ok"],
        ["http://ok", "http://bad:port"], ["http://[::1]"], ["http://h:0"],
    ]
    urls = [
        "http://localhost:9005", "http://localhost", "http://localhost:6333/collections",
        "http://localhost.evil.com", "https://localhost", "http://127.0.0.1:9200",
        "http://LOCALHOST:9005", "http://user:pw@localhost:9005", "localhost:9005",
        "http://localhost:99999", "http://localhost:abc", "https://router.example:443/v1",
        "https://router.example/v1", "http://host.example/x", "http://ok/x", "http://[::1]:5",
        "http://h:0", "http://h", "", "http:///x", "ftp://localhost",
    ]
    return [{"allowlist": al, "url": u, "allowed": url_allowed(u, al)}
            for al in lists for u in urls]


def strict_messages() -> list[dict[str, Any]]:
    rows = []
    for name, reason, rid, waited in (
        ("m", "RerankerHTTPError: reranker answered HTTP 500", None, 0.0),
        ("m", "x request_id=r1", "r1", 2.5),
        ("m", "y", "r2", 0.30000000000000004),
        ("m", "z", None, 1234567.0),
    ):
        rows.append({"name": name, "reason": reason, "request_id": rid, "waited": waited,
                     "message": str(sc.RerankUnavailable(name, reason, request_id=rid,
                                                         waited=waited))})
    return rows


def reason_cases() -> list[dict[str, Any]]:
    rows = []
    for exc in (RuntimeError(""), RuntimeError("line1\nline2"),
                RuntimeError("see http://user:pw@h:1/x and https://a@b"),
                ValueError("x" * 300), sc.RerankerHTTPError(503, "busy", "rid", 5)):
        rows.append({"class": type(exc).__name__, "message": str(exc),
                     "reason": degraded_reason(exc)})
    return rows


async def main() -> None:
    mode, path = sys.argv[1], OUT_PATH
    if mode == "embed":
        data: dict[str, Any] = {"cases": [await run_embed_case(c) for c in EMBED_CASES],
                                "policy_table": policy_table(),
                                "finish": finish_vectors(), "unicode": unicode_tables()}
    elif mode == "rerank":
        data = {"cases": [await run_rerank_case(c) for c in RERANK_CASES],
                "models_file": MODELS_FILE,
                "truncation": await truncation_cases(), "breaker": breaker_trace(),
                "allowlist": allowlist_table(), "strict_messages": strict_messages(),
                "reasons": reason_cases()}
    else:
        raise SystemExit(f"unknown mode {mode!r}")
    # The test keys are fakes, but no key value is committed: the Go test
    # substitutes its own for <KEY>.
    data = scrub(data)
    with open(path, "w") as f:
        json.dump(data, f, indent=1, ensure_ascii=False, sort_keys=True)
        f.write("\n")
    SERVER.shutdown()


if __name__ == "__main__":
    asyncio.run(main())
