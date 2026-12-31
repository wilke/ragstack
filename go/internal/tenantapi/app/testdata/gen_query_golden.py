"""Generate the generation routes' golden answers from the PYTHON API.

The Go test ``TestQueryGolden`` (go/internal/tenantapi/app) serves the same
state through the Go handlers and compares every status, the selected
headers, the JSON body and every request the route sent to the model
service with what the Python routes did here.

Routes: POST /v1/query, GET /v1/prompt-templates, GET /v1/models/available,
and POST /v1/retrieve with rewrite strategies.

The collections, owners, grants, lifecycle states, principals and corpus are
gen_read_golden.py's (imported from this directory). Nothing is sent
anywhere: the app's shared httpx client runs over an httpx.MockTransport
that plays a deterministic LLM (``llm_reply``) and crossencoder sidecar
(``rerank_reply``), and the Go test replays the same two functions. The
answer of a chat request names a digest of its model, token ceiling and
messages, so a prompt that differs by one byte gives a different answer.

Profiles (one Python app state each, one Go app each):

    llm       LLM_ENDPOINT + OPENAI_API_KEY, the sidecar reranker on, the
              prompt templates file, the model registry
    nollm     no LLM, no reranker, no templates (registry kept: an `llm`
              override still generates)
    assigned  the registry's persisted assignment llm -> llm-params
    tight     LLM_MAX_CONTEXT_CHARS=260, LLM_MAX_OUTPUT_TOKENS=77,
              MULTIQUERY_N=2

Markers in the text a chat request carries choose the fake LLM's answer:
``[llm:500]`` ``[llm:503]`` ``[llm:401]`` (that status), ``[llm:empty]``,
``[llm:null]`` (no content, finish_reason length), ``[llm:length]`` (an
answer cut at its ceiling), ``[llm:nochoices]``, ``[llm:notjson]``,
``[llm:array]``, ``[llm:space]``; on a rewrite prompt ``[rw:fail]`` (500)
and ``[rw:empty]``. ``[rr:500]`` in the query fails the reranker.

Usage (from the repository root, in a clean environment)::

    env -i PATH=/usr/bin:/bin HOME="$(mktemp -d)" PYTHONPATH=python \\
        /rag/envs/ragstack/bin/python \\
        go/internal/tenantapi/app/testdata/gen_query_golden.py \\
        go/internal/tenantapi/app/testdata/query
"""
from __future__ import annotations

import asyncio
import hashlib
import importlib.util
import json
import os
import sys
from typing import Any

import httpx
from httpx import ASGITransport, AsyncClient

HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location("gen_read_golden", os.path.join(HERE, "gen_read_golden.py"))
R = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(R)  # type: ignore[union-attr]

from ragstack import acl_store  # noqa: E402
from ragstack.api import deps, lifecycle  # noqa: E402
from ragstack.api.collections import CollectionEntry, CollectionRegistry  # noqa: E402
from ragstack.api.deps import build_rate_limiters  # noqa: E402
from ragstack.api.main import app  # noqa: E402
from ragstack.api.model_registry import ModelRegistry  # noqa: E402
from ragstack.api.security import reset_disabled_cache, reset_role_cache  # noqa: E402
from ragstack.collection_store import CollectionSpec, SqliteCollectionStore  # noqa: E402
from ragstack.config import settings  # noqa: E402
from ragstack.group_store import SqliteGroupStore  # noqa: E402
from ragstack.identity import factory as identity_factory  # noqa: E402
from ragstack.llm import RagGenerator  # noqa: E402
from ragstack.quota import TenantQuota  # noqa: E402
from ragstack.retrieval.retriever import HybridRetriever  # noqa: E402
from ragstack.stores import InMemoryGraphStore, InMemoryTextIndex, InMemoryVectorStore  # noqa: E402

DERIVED, DIM, KEYS = R.DERIVED, R.DIM, R.KEYS
LLM_BASE = "http://llm.invalid:18080"
OTHER_BASE = "http://other.invalid:18081"
RR_BASE = "http://rr.invalid:18090"
LLM_KEY = "sk-golden-not-a-real-key"
ALLOWLIST = [LLM_BASE, RR_BASE]
Q1 = R.QUERIES[1]

# ---------------------------------------------------------------- fakes


def digest(body: dict[str, Any]) -> str:
    msgs = body.get("messages") or []
    key = f"{body.get('model')}|{body.get('max_tokens')}|" + "\x00".join(
        f"{m.get('role')}\x01{m.get('content')}" for m in msgs)
    return hashlib.sha256(key.encode("utf-8", "surrogatepass")).hexdigest()[:16]


def llm_reply(body: Any) -> tuple[int, Any]:
    """(status, JSON body or a str for a non-JSON body). Mirrored in Go
    (query_golden_test.go fakeLLMReply)."""
    if not isinstance(body, dict):
        return 400, {"error": "bad request"}
    msgs = body.get("messages") or []
    text = "\n".join(str(m.get("content")) for m in msgs)
    d = digest(body)
    model = body.get("model")

    def answer(content: Any, finish: str = "stop") -> tuple[int, Any]:
        return 200, {"id": "x", "model": model,
                     "choices": [{"index": 0, "message": {"role": "assistant", "content": content},
                                  "finish_reason": finish}]}

    if "alternative phrasings of the following question" in text or "Hypothetical answer:" in text:
        if "[rw:fail]" in text:
            return 500, {"error": "rewrite failed"}
        if "[rw:empty]" in text:
            return answer("")
        if "Hypothetical answer:" in text:
            return answer(f"  hypothetical passage {d[:8]} about the receptor  \n")
        return answer(f"  first variant {d[:6]}\n\nfirst variant {d[:6]}\r\nsecond variant {d[6:12]}\n"
                      f"    third variant {d[12:16]}\n")
    for code in ("500", "503", "401"):
        if f"[llm:{code}]" in text:
            return int(code), {"error": {"type": "upstream", "message": "fake failure"}}
    if "[llm:empty]" in text:
        return answer("")
    if "[llm:null]" in text:
        return answer(None, "length")
    if "[llm:length]" in text:
        return answer(f"PARTIAL[{model}] {d}", "length")
    if "[llm:nochoices]" in text:
        return 200, {"choices": []}
    if "[llm:notjson]" in text:
        return 200, "not json at all"
    if "[llm:array]" in text:
        return 200, []
    if "[llm:space]" in text:
        return answer("   ")
    return answer(f"ANS[{model}] {d}")


def rr_score(query: str, doc: str) -> float:
    h = hashlib.sha256((query + "\x00" + doc).encode("utf-8", "surrogatepass")).hexdigest()
    return int(h[:6], 16) / float(1 << 24)


def rerank_reply(body: Any) -> tuple[int, Any]:
    """The crossencoder sidecar: scores, indices sorted by (-score, index),
    cut to top_k. Mirrored in Go (fakeRerankReply)."""
    query, docs, top_k = body["query"], body["documents"], body["top_k"]
    if "[rr:500]" in query:
        return 500, {"detail": "rerank failed"}
    scored = sorted(((rr_score(query, d), i) for i, d in enumerate(docs)), key=lambda t: (-t[0], t[1]))
    scored = scored[:top_k]
    return 200, {"scores": [s for s, _ in scored], "indices": [i for _, i in scored]}


CALLS: list[dict[str, Any]] = []


def handler(request: httpx.Request) -> httpx.Response:
    try:
        body = json.loads(request.content)
    except ValueError:
        body = None
    path = request.url.path
    if path.endswith("/v1/chat/completions"):
        CALLS.append({"url": str(request.url), "auth": request.headers.get("authorization"), "body": body})
        status, out = llm_reply(body)
    elif path.endswith("/rerank"):
        status, out = rerank_reply(body)
    else:
        status, out = 404, {"detail": "Not Found"}
    if isinstance(out, str):
        return httpx.Response(status, content=out.encode(), headers={"content-type": "text/plain"})
    return httpx.Response(status, json=out)


SEEN_TEXTS: set[str] = set()


class Embedder(R.Embedder):
    async def embed(self, texts: list[str]) -> list[list[float]]:
        SEEN_TEXTS.update(texts)
        return await super().embed(texts)


class TextIndex(InMemoryTextIndex):
    async def search(self, query: str, top_k: int = 5, filters: dict[str, Any] | None = None):
        SEEN_TEXTS.add(query)
        return await super().search(query, top_k=top_k, filters=filters)


# ---------------------------------------------------------------- files

TEMPLATES: list[dict[str, Any]] = [
    {
        "id": "ppi-extraction", "version": 2, "max_output_tokens": 2500,
        "label": "Protein-Protein Interaction (PPI)", "output": "table",
        "columns": ["Pathogen", "Protein A", "Protein B", "Interaction Type", "Method", "Assertion", "Reference"],
        "slots": [
            {"name": "organism", "required": True, "max_len": 120, "label": "Organism of interest"},
            {"name": "genes", "required": False, "max_len": 200, "label": "Genes of interest"},
            {"name": "other_terms", "required": False, "max_len": 200, "label": "Other terms"},
        ],
        "system": "You extract structured data from scientific literature. Use ONLY the provided "
                  "context passages. If the context does not support an entry, do not invent one.",
        "user": "Based on the literature context below, extract structured data about {{label}} for organism "
                "\"{{organism}}\"{{#genes}} involving genes/proteins: {{genes}}{{/genes}}{{#other_terms}}, "
                "related to: {{other_terms}}{{/other_terms}}.\n\nReturn ONLY a TSV (tab-separated values) table "
                "with these columns:\n{{columns}}\n\nRules:\n- Output the header row first, then data rows.\n\n"
                "--- LITERATURE CONTEXT ---\n\n{{context}}\n",
    },
    {
        "id": "literature-summary", "version": 1, "label": "Literature summary", "output": "text",
        "slots": [
            {"name": "organism", "required": True, "max_len": 120, "label": "Organism of interest"},
            {"name": "genes", "required": False, "max_len": 200, "label": "Genes of interest"},
            {"name": "other_terms", "required": False, "max_len": 200},
        ],
        "system": "You answer questions about scientific literature using ONLY the provided context passages.",
        "user": "Based on the literature context below, provide a comprehensive answer about relevant findings "
                "for organism \"{{organism}}\"{{#genes}} involving genes/proteins: {{genes}}{{/genes}}"
                "{{#other_terms}}, related to: {{other_terms}}{{/other_terms}}.\n\n--- LITERATURE CONTEXT ---\n\n"
                "{{context}}\n",
    },
    {
        "id": "nested", "version": 3, "label": "Nested sections", "output": "text", "max_output_tokens": 40,
        "slots": [
            {"name": "a", "required": False, "max_len": 5},
            {"name": "b", "required": False, "max_len": 8, "label": "B"},
            {"name": "c", "required": True, "max_len": 3},
        ],
        "system": "Plain system text with { single } braces and a lone } and {.",
        "user": "start{{#a}}[A={{a}}{{#b}}(B={{b}}){{/b}}]{{/a}}{{#b}}<b {{b}}>{{/b}} c={{c}} {{label}} "
                "single { brace } ok\nCTX:{{context}}:END",
    },
    {
        "id": "no-context", "version": 1, "label": "Slots only", "output": "table", "columns": ["X", "Y Z"],
        "slots": [{"name": "topic", "required": True, "max_len": 50}],
        "system": "s",
        "user": "Topic {{topic}}; header {{columns}}; again {{topic}}",
    },
]

MODELS: dict[str, Any] = {
    "models": [
        {"id": "llm-alt", "task": "llm", "provider": "openai", "base_urls": [LLM_BASE], "model": "fake-alt"},
        {"id": "llm-params", "task": "llm", "base_urls": [LLM_BASE + "/"], "model": "fake-params",
         "params": {"chat_template_kwargs": {"enable_thinking": False}}},
        {"id": "llm-temp", "task": "llm", "base_urls": [LLM_BASE], "model": "fake-temp",
         "params": {"max_tokens": 64, "temperature": 0.3}},
        {"id": "llm-noname", "task": "llm", "base_urls": [LLM_BASE], "model": ""},
        {"id": "llm-blocked", "task": "llm", "base_urls": [OTHER_BASE], "model": "fake-blocked"},
        {"id": "llm-nourl", "task": "llm", "base_urls": [], "model": "fake-nourl"},
        {"id": "llm-cred", "task": "llm", "base_urls": [LLM_BASE], "model": "fake-cred",
         "params": {"api_key": "not-a-real-secret"}},
        {"id": "llm-modelparam", "task": "llm", "base_urls": [LLM_BASE], "model": "fake-mp",
         "params": {"model": "something-else"}},
        {"id": "rr-side", "task": "reranker", "provider": "sidecar", "base_urls": [RR_BASE], "model": "fake-rr"},
        {"id": "rr-vllm-nomodel", "task": "reranker", "provider": "vllm", "base_urls": [RR_BASE], "model": ""},
        {"id": "emb", "task": "embedding", "provider": "openai", "base_urls": [LLM_BASE], "model": "e", "dim": 4},
        {"id": "tok", "task": "tokenizer", "base_urls": [LLM_BASE], "model": "t"},
    ],
    "assignments": {},
}

BASE_ENV = {"MODEL_URL_ALLOWLIST": json.dumps(ALLOWLIST)}
PROFILES: dict[str, dict[str, Any]] = {
    "llm": {"env": {"LLM_ENDPOINT": LLM_BASE, "LLM_MODEL": "fake-default", "OPENAI_API_KEY": LLM_KEY,
                    "RERANK_ENABLED": "true", "CROSSENCODER_SIDECAR_URL": RR_BASE,
                    "RERANKER_MODEL": "fake-default-rr", "PROMPT_TEMPLATES_FILE": "{dir}/templates.json",
                    "MODELS_REGISTRY_FILE": "{dir}/models.json"},
            "models": MODELS},
    "nollm": {"env": {"LLM_ENDPOINT": "", "OPENAI_API_KEY": LLM_KEY, "RERANK_ENABLED": "false",
                      "PROMPT_TEMPLATES_FILE": "", "MODELS_REGISTRY_FILE": "{dir}/models.json"},
              "models": MODELS},
    "assigned": {"env": {"LLM_ENDPOINT": LLM_BASE, "LLM_MODEL": "fake-default", "OPENAI_API_KEY": LLM_KEY,
                         "RERANK_ENABLED": "false", "PROMPT_TEMPLATES_FILE": "{dir}/templates.json",
                         "MODELS_REGISTRY_FILE": "{dir}/models.json"},
                 "models": {**MODELS, "assignments": {"llm": "llm-params"}}},
    "tight": {"env": {"LLM_ENDPOINT": LLM_BASE, "LLM_MODEL": "fake-tight", "OPENAI_API_KEY": "",
                      "RERANK_ENABLED": "false", "LLM_MAX_CONTEXT_CHARS": "260", "LLM_MAX_OUTPUT_TOKENS": "77",
                      "MULTIQUERY_N": "2", "PROMPT_TEMPLATES_FILE": "{dir}/templates.json",
                      "MODELS_REGISTRY_FILE": ""},
              "models": None},
}

# ---------------------------------------------------------------- cases


def cases() -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []

    def q(profile: str, name: str, who: str | None, body: Any, path: str = "/v1/query", raw: str | None = None) -> None:
        out.append({"profile": profile, "name": f"{profile}/{name}", "method": "POST", "path": path, "who": who,
                    "body": raw if raw is not None else json.dumps(body)})

    def get(profile: str, name: str, who: str | None, path: str) -> None:
        out.append({"profile": profile, "name": f"{profile}/{name}", "method": "GET", "path": path, "who": who,
                    "body": None})

    people = ["admin", "alice", "bob", "carol"]
    targets = [None, DERIVED, "pub", "team", "solo", "dorm", "rest", "gone", "nope"]

    # --- every principal x target x mode, with generation
    for who in people:
        for t in targets:
            for mode in ("hybrid", "bm25"):
                body: dict[str, Any] = {"query": Q1, "top_k": 3, "retrieval_mode": mode}
                if t is not None:
                    body["collection"] = t
                q("llm", f"single/{who}/{t}/{mode}", who, body)
    for who in ("alice", "carol"):
        for t in (None, "pub", "team", "dorm", "nope"):
            body = {"query": Q1, "top_k": 3}
            if t is not None:
                body["collection"] = t
            q("nollm", f"single/{who}/{t}", who, body)

    # --- queries x shape: top_k, context window, rerank
    for qi, query in enumerate(R.QUERIES):
        for top_k in (1, 4):
            for cw in (0, 1, 3):
                q("llm", f"shape/q{qi}/k{top_k}/cw{cw}", "alice",
                  {"query": query, "top_k": top_k, "context_window": cw, "collection": "team"})
                q("tight", f"shape/q{qi}/k{top_k}/cw{cw}", "alice",
                  {"query": query, "top_k": top_k, "context_window": cw, "collection": "team"})
        q("tight", f"shape/q{qi}/k10/cw2", "bob", {"query": query, "top_k": 10, "context_window": 2})
        q("nollm", f"shape/q{qi}", "bob", {"query": query, "top_k": 2, "collection": "team"})

    # --- rewrite strategies (query and retrieve)
    strategies = [["passthrough"], ["hyde"], ["multiquery"], ["hyde", "multiquery"], ["multiquery", "hyde", "hyde"],
                  ["nonexistent"], [], ["passthrough", "passthrough"], ["hyde", "nonexistent", "passthrough"]]
    rq = [Q1, Q1 + " [rw:fail]", Q1 + " [rw:empty]", R.QUERIES[2]]
    for si, st in enumerate(strategies):
        for qi, query in enumerate(rq):
            for prof in ("llm", "nollm", "tight", "assigned"):
                if prof != "llm" and qi in (2, 3):
                    continue
                q(prof, f"rewrite/s{si}/q{qi}", "alice",
                  {"query": query, "rewrite_strategies": st, "collection": "pub", "top_k": 4})
            q("llm", f"retrieve-rewrite/s{si}/q{qi}", "alice",
              {"query": query, "rewrite_strategies": st, "collection": "pub", "top_k": 4}, path="/v1/retrieve")
    q("llm", "rewrite/eight", "alice", {"query": Q1, "rewrite_strategies": ["hyde"] * 8, "collection": "pub"})
    q("llm", "rewrite/nine", "alice", {"query": Q1, "rewrite_strategies": ["hyde"] * 9, "collection": "pub"})
    q("llm", "rewrite/multi", "alice", {"query": Q1, "rewrite_strategies": ["hyde"], "collections": ["pub", "team"],
                                        "top_k": 5, "context_window": 1})
    q("llm", "rewrite/unreadable", "carol", {"query": Q1, "rewrite_strategies": ["hyde"], "collection": "team"})
    q("llm", "rewrite/dormant", "alice", {"query": Q1, "rewrite_strategies": ["hyde"], "collection": "dorm"})

    # --- templates and template_vars
    long120 = "x" * 120
    var_sets: list[tuple[str, dict[str, Any]]] = [
        ("organism", {"organism": "E. coli"}),
        ("all", {"organism": "E. coli", "genes": "lacZ, lacY", "other_terms": "lactose"}),
        ("genes-only-optional", {"organism": "Dengue virus", "genes": "NS1"}),
        ("empty-optional", {"organism": "E. coli", "genes": ""}),
        ("missing-required", {}),
        ("empty-required", {"organism": ""}),
        ("max-len", {"organism": long120}),
        ("over-max-len", {"organism": long120 + "y"}),
        ("emoji-len", {"organism": "🧬" * 120}),
        ("emoji-over", {"organism": "🧬" * 121}),
        ("combining", {"organism": "é" * 60}),
        ("unknown-key", {"organism": "E. coli", "orgnaism": "typo"}),
        ("unknown-keys-sorted", {"zeta": "1", "alpha": "2"}),
        ("reserved-context", {"organism": "E. coli", "context": "my own passages"}),
        ("reserved-label", {"organism": "E. coli", "label": "x"}),
        ("reserved-columns", {"columns": "x"}),
        ("hostile-marker", {"organism": "{{context}}"}),
        ("hostile-section", {"organism": "{{#genes}}x{{/genes}}", "genes": "{{organism}}"}),
        ("hostile-path", {"organism": "{{../../etc/passwd}}"}),
        ("hostile-env", {"organism": "${OPENAI_API_KEY} $HOME %(x)s {0} {query}"}),
        ("hostile-jinja", {"organism": "{% for x in y %}{{ x }}{% endfor %}"}),
        ("hostile-control", {"organism": "a\u0000b‮c\nd\te"}),
        ("hostile-quotes", {"organism": "\" ' \\  "}),
        ("hostile-close", {"organism": "x\"}}{{/organism}}"}),
        ("value-int", {"organism": 5}),
        ("value-null", {"organism": None}),
        ("value-list", {"organism": ["E. coli"]}),
    ]
    tmpl_ids = ["ppi-extraction", "literature-summary", "nested", "no-context"]
    for tid in tmpl_ids:
        for vname, vars_ in var_sets:
            q("llm", f"template/{tid}/{vname}", "alice",
              {"query": Q1, "collection": "pub", "top_k": 3, "template": tid, "template_vars": vars_})
    for vname, vars_ in [("c", {"c": "abc"}), ("a", {"a": "AA", "c": "z"}), ("ab", {"a": "AA", "b": "BBB", "c": "1"}),
                         ("b", {"b": "B", "c": "1"}), ("c-long", {"c": "abcd"}), ("a-long", {"a": "aaaaaa", "c": "1"}),
                         ("hostile", {"a": "{{c}}", "b": "{{#a}}", "c": "}}"})]:
        q("llm", f"template-nested/{vname}", "alice",
          {"query": Q1, "collection": "team", "top_k": 4, "context_window": 2, "template": "nested",
           "template_vars": vars_})
        q("tight", f"template-nested/{vname}", "alice",
          {"query": Q1, "collection": "team", "top_k": 4, "context_window": 2, "template": "nested",
           "template_vars": vars_})
    q("no-context" and "llm", "template/topic", "alice",
      {"query": Q1, "template": "no-context", "template_vars": {"topic": "Ebola"}})
    for name, body in [
        ("unknown", {"query": Q1, "template": "nope"}),
        ("empty-id", {"query": Q1, "template": ""}),
        ("null", {"query": Q1, "template": None, "template_vars": {"organism": "x"}}),
        ("vars-without-template", {"query": Q1, "collection": "pub", "template_vars": {"anything": "x"}}),
        ("int", {"query": Q1, "template": 5}),
        ("vars-not-object", {"query": Q1, "template": "literature-summary", "template_vars": ["organism"]}),
        ("vars-null", {"query": Q1, "template": "literature-summary", "template_vars": None}),
        ("upper", {"query": Q1, "template": "Literature-Summary", "template_vars": {"organism": "x"}}),
        ("unknown-then-unknown-collection", {"query": Q1, "template": "nope", "collection": "nope"}),
        ("badvars-then-unknown-collection", {"query": Q1, "template": "literature-summary", "collection": "nope"}),
        ("badvars-then-dormant", {"query": Q1, "template": "literature-summary", "collection": "dorm"}),
        ("badvars-then-bad-filter", {"query": Q1, "template": "literature-summary", "filters": {"year": 1.5}}),
        ("good-then-unreadable", {"query": Q1, "template": "literature-summary", "template_vars": {"organism": "x"},
                                  "collection": "team"}),
        ("cw", {"query": Q1, "template": "literature-summary", "template_vars": {"organism": "x"},
                "collection": "team", "context_window": 3, "top_k": 5}),
        ("no-sources", {"query": Q1, "template": "literature-summary", "template_vars": {"organism": "x"},
                        "collection": "pub", "filters": {"year": []}}),
        ("llm-length", {"query": Q1, "template": "ppi-extraction", "template_vars": {"organism": "x [llm:length]"},
                        "collection": "pub"}),
        ("llm-500", {"query": Q1, "template": "ppi-extraction", "template_vars": {"organism": "x [llm:500]"},
                     "collection": "pub"}),
        ("llm-empty", {"query": Q1, "template": "ppi-extraction", "template_vars": {"organism": "x [llm:empty]"},
                       "collection": "pub"}),
        ("llm-null", {"query": Q1, "template": "ppi-extraction", "template_vars": {"organism": "x [llm:null]"},
                      "collection": "pub"}),
        ("override-alt", {"query": Q1, "template": "literature-summary", "template_vars": {"organism": "x"},
                          "llm": "llm-alt"}),
        ("override-noname", {"query": Q1, "template": "literature-summary", "template_vars": {"organism": "x"},
                             "llm": "llm-noname"}),
        ("override-temp", {"query": Q1, "template": "nested", "template_vars": {"c": "x"}, "llm": "llm-temp"}),
    ]:
        for prof in ("llm", "nollm", "assigned"):
            q(prof, f"template-req/{name}", "alice", body)

    # --- the llm and reranker overrides
    llms = [None, "", "llm-alt", "llm-params", "llm-temp", "llm-noname", "llm-blocked", "llm-nourl", "llm-cred",
            "llm-modelparam", "rr-side", "emb", "tok", "nope", "LLM-ALT"]
    for prof in ("llm", "nollm", "assigned"):
        for lid in llms:
            body = {"query": Q1, "collection": "pub", "top_k": 3}
            if lid is not None:
                body["llm"] = lid
            q(prof, f"override/llm/{lid}", "alice", body)
    for lid in ("llm-alt", "llm-params", "llm-blocked"):
        q("llm", f"override/llm-rewrite/{lid}", "alice",
          {"query": Q1, "collection": "pub", "llm": lid, "rewrite_strategies": ["hyde"]})
    for rid in (None, "", "rr-side", "rr-vllm-nomodel", "emb", "llm-alt", "nope"):
        for prof in ("llm", "nollm"):
            body = {"query": Q1, "collection": "pub", "top_k": 3}
            if rid is not None:
                body["reranker"] = rid
            q(prof, f"override/reranker/{rid}", "alice", body)
    for name, body in [
        ("llm-unknown-then-template-unknown", {"query": Q1, "llm": "nope", "template": "nope"}),
        ("llm-unknown-then-unreadable", {"query": Q1, "llm": "nope", "collection": "team"}),
        ("llm-unknown-then-bad-filter", {"query": Q1, "llm": "nope", "filters": {"year": None}}),
        ("llm-wrongtask-then-reranker-unknown", {"query": Q1, "llm": "emb", "reranker": "nope"}),
        ("reranker-unknown-then-bad-filter", {"query": Q1, "reranker": "nope", "filters": {"year": None}}),
        ("reranker-unknown-then-unreadable", {"query": Q1, "reranker": "nope", "collection": "team"}),
        ("template-unknown-then-reranker-unknown", {"query": Q1, "template": "nope", "reranker": "nope"}),
        ("required-then-unknown-collection", {"query": Q1, "rerank_required": True, "collection": "nope"}),
        ("llm-int", {"query": Q1, "llm": 5}),
        ("llm-list", {"query": Q1, "llm": ["llm-alt"]}),
    ]:
        for prof in ("llm", "nollm"):
            q(prof, f"order/{name}", "carol", body)

    # --- generation failure modes
    for marker in ("500", "503", "401", "empty", "null", "length", "nochoices", "notjson", "array", "space"):
        for prof in ("llm", "tight"):
            q(prof, f"llm-fail/{marker}", "alice", {"query": f"{Q1} [llm:{marker}]", "collection": "pub", "top_k": 3})
        q("llm", f"llm-fail/{marker}/override", "alice",
          {"query": f"{Q1} [llm:{marker}]", "collection": "pub", "llm": "llm-alt"})
        q("llm", f"llm-fail/{marker}/no-sources", "alice",
          {"query": f"{Q1} [llm:{marker}]", "collection": "pub", "filters": {"year": []}})
    q("llm", "llm-fail/blocked-host", "alice", {"query": Q1, "collection": "pub", "llm": "llm-blocked"})
    for qi, query in enumerate(["it's", 'say "hi"', "both ' and \"", "back\\slash", "tab\tnew\nline", "ünï ß 🧬",
                                "​ zero width", "\x07 bell"]):
        q("nollm", f"fallback-repr/{qi}", "alice", {"query": query, "collection": "pub", "top_k": 2})
        q("nollm", f"fallback-repr/{qi}/none", "alice",
          {"query": query, "collection": "pub", "filters": {"year": []}})
        q("llm", f"fallback-repr/{qi}", "alice", {"query": query + " [llm:500]", "collection": "pub", "top_k": 2})

    # --- rerank paths
    for name, extra in [
        ("default", {}), ("off", {"rerank": False}), ("on", {"rerank": True}),
        ("candidates", {"rerank_candidates": 2}), ("required", {"rerank_required": True}),
        ("required-off", {"rerank_required": True, "rerank": False}),
        ("fail", {"query": Q1 + " [rr:500]"}), ("fail-required", {"query": Q1 + " [rr:500]", "rerank_required": True}),
        ("override", {"reranker": "rr-side"}), ("override-fail", {"reranker": "rr-side", "query": Q1 + " [rr:500]"}),
        ("cw", {"context_window": 2}), ("multi", {"collections": ["pub", "team"], "collection": None}),
    ]:
        body = {"query": Q1, "collection": "pub", "top_k": 4, **extra}
        if body.get("collection") is None:
            body.pop("collection")
        for prof in ("llm", "nollm"):
            q(prof, f"rerank/{name}", "alice", body)

    # --- multi-collection
    multis = [["pub"], ["pub", "team"], ["team", "pub"], ["pub", "solo"], ["pub", "dorm"], ["pub", "pub"],
              ["default", DERIVED], [DERIVED, "pub"], ["gone", "rest"], []]
    for who in ("alice", "bob"):
        for ids in multis:
            q("llm", f"multi/{who}/{'+'.join(ids)}", who,
              {"query": R.QUERIES[0], "top_k": 5, "collections": ids, "context_window": 1})

    # --- validation and odd bodies
    for name, body in [
        ("no-query", {}), ("query-int", {"query": 3}), ("top_k-0", {"query": "x", "top_k": 0}),
        ("top_k-101", {"query": "x", "top_k": 101}), ("stream-true", {"query": Q1, "stream": True, "collection": "pub"}),
        ("stream-str", {"query": "x", "stream": "x"}), ("both-forms", {"query": "x", "collection": "pub",
                                                                     "collections": ["team"]}),
        ("unknown-field", {"query": Q1, "collection": "pub", "no_such_field": 1}),
        ("strategies-str", {"query": "x", "rewrite_strategies": "hyde"}),
        ("mode-bad", {"query": "x", "retrieval_mode": "dense"}),
        ("cw-4", {"query": "x", "context_window": 4}),
        ("body-array", [1]), ("empty-query", {"query": "", "collection": "pub"}),
        ("long-query", {"query": ("spike " * 400).strip(), "collection": "pub"}),
        ("boiler", {"query": Q1, "collection": "pub", "exclude_boilerplate": True, "top_k": 8}),
        ("filters", {"query": Q1, "collection": "pub", "filters": {"year": 2020}, "top_k": 8}),
        ("bad-filter", {"query": Q1, "filters": {"year": 2020.5}}),
        ("use_graph-false", {"query": Q1, "use_graph": False, "collection": "pub"}),
    ]:
        q("llm", f"validate/{name}", "alice", body)
    q("llm", "raw/text-plain", "alice", None, raw=json.dumps({"query": Q1}))
    out[-1]["content_type"] = "text/plain"
    q("llm", "raw/garbage", "alice", None, raw="{nope")
    q("llm", "auth/none", None, {"query": Q1})
    q("llm", "auth/bad", "nobody", {"query": Q1})

    # --- the listing routes
    for prof in PROFILES:
        for who in (None, "nobody", "alice", "carol", "admin"):
            get(prof, f"templates/{who}", who, "/v1/prompt-templates")
            get(prof, f"models/{who}", who, "/v1/models/available")
        get(prof, "templates/query-param", "alice", "/v1/prompt-templates?id=nested")
    return out


# ---------------------------------------------------------------- state


async def build_state(out_dir: str) -> tuple[Any, Any, list[CollectionEntry], dict[str, tuple[Any, Any]]]:
    reg_path, acl_path = os.path.join(out_dir, "registry.db"), os.path.join(out_dir, "acl.db")
    for p in (reg_path, acl_path):
        if os.path.exists(p):
            os.unlink(p)
    reg = SqliteCollectionStore(reg_path)
    acl = SqliteGroupStore(acl_path)
    for cid, owner in R.OWNERS.items():
        await reg.put(CollectionSpec(
            id=cid, label=cid, owner=owner, collection=f"phys_{cid}", embedding_api="sidecar",
            embedding_model="golden-model", embedding_model_dim=DIM, chunk_method="fixed",
            chunk_size=200, chunk_overlap=20))
        await acl.grant(cid, "user", owner, "owner", granted_by=owner)
    await acl.grant("pub", "group", "public", "read", granted_by="alice")
    await acl.grant("team", "user", "bob", "read", granted_by="alice")
    await acl.grant(DERIVED, "user", "legacy:admin", "owner", granted_by="system:backfill")
    await acl.grant(DERIVED, "group", "public", "read", granted_by="system:backfill")
    await reg.set_state("dorm", "dormant", reason="evicted for capacity")
    await reg.set_state("rest", "restoring", reason="restore requested")
    await reg.set_state("gone", "lost", reason="archive checksum mismatch")

    embedder = Embedder()
    stores: dict[str, tuple[Any, Any]] = {}
    entries: list[CollectionEntry] = []
    for cid, tenants in R.COLLECTIONS.items():
        vs, ti = InMemoryVectorStore(), TextIndex()
        chunks = R.corpus(cid, tenants)
        await vs.upsert(chunks)
        await ti.index(chunks)
        stores[cid] = (vs, ti)
        shared = cid == DERIVED
        entries.append(CollectionEntry(
            id=cid, label=cid, collection=cid if shared else f"phys_{cid}", model="golden-model",
            dim=DIM, chunk_method="fixed", chunk_size=200, chunk_overlap=20, chunk_params={},
            is_shared_surface=shared, retriever=HybridRetriever(vs, ti, embedder),
            vector_store=vs, text_index=ti, owner="" if shared else R.OWNERS[cid]))
    app.state.embedder = embedder
    return reg, acl, entries, stores


def apply_profile(name: str, out_dir: str, http: httpx.AsyncClient) -> None:
    """The Python app state of a profile, built by the boot code's own
    functions (deps._build_llm, _build_rewriters, _build_reranker,
    load_prompt_templates, ModelRegistry.load, apply_assignment)."""
    prof = PROFILES[name]
    env = {**BASE_ENV, **prof["env"]}
    path = lambda v: v.replace("{dir}", out_dir)  # noqa: E731
    settings.llm_endpoint = env.get("LLM_ENDPOINT", "")
    settings.llm_model = env.get("LLM_MODEL", "gpt-4o-mini")
    settings.openai_api_key = env.get("OPENAI_API_KEY", "")
    settings.rerank_enabled = env.get("RERANK_ENABLED", "true") == "true"
    settings.crossencoder_sidecar_url = env.get("CROSSENCODER_SIDECAR_URL", "http://localhost:50052")
    settings.reranker_model = env.get("RERANKER_MODEL", "BAAI/bge-reranker-v2-m3")
    settings.reranker_provider = "sidecar"
    settings.llm_max_context_chars = int(env.get("LLM_MAX_CONTEXT_CHARS", "8000"))
    settings.llm_max_output_tokens = int(env.get("LLM_MAX_OUTPUT_TOKENS", "512"))
    settings.multiquery_n = int(env.get("MULTIQUERY_N", "3"))
    settings.model_url_allowlist = json.loads(env["MODEL_URL_ALLOWLIST"])
    settings.prompt_templates_file = path(env.get("PROMPT_TEMPLATES_FILE", ""))
    settings.models_registry_file = path(env.get("MODELS_REGISTRY_FILE", ""))
    with open(os.path.join(out_dir, "templates.json"), "w", encoding="utf-8") as f:
        json.dump(TEMPLATES, f, ensure_ascii=False, indent=1)
    models_path = os.path.join(out_dir, "models.json")
    if prof["models"] is not None:
        with open(models_path, "w", encoding="utf-8") as f:
            json.dump(prof["models"], f, indent=2)

    app.state.http_client = http
    llm = deps._build_llm(http)
    app.state.generator = RagGenerator(llm, max_context_chars=settings.llm_max_context_chars) if llm else None
    app.state.rewriters = deps._build_rewriters(llm)
    app.state.reranker = deps._build_reranker(http)
    app.state.prompt_templates = deps.load_prompt_templates(settings.prompt_templates_file)
    app.state.model_registry = ModelRegistry.load(settings.models_registry_file,
                                                  allowlist=settings.model_url_allowlist)
    for task, model_id in list(app.state.model_registry.assignments.items()):
        entry = app.state.model_registry.get(model_id)
        if entry is not None:
            deps.apply_assignment(app, task, entry)


async def main(out_dir: str) -> None:
    os.makedirs(out_dir, exist_ok=True)
    reg, acl, entries, stores = await build_state(out_dir)
    settings.api_keys = list(R.TENANTS)
    settings.api_key_tenants = dict(R.TENANTS)
    settings.api_key_roles = dict(R.ROLES)
    settings.identity_provider = "none"
    settings.tenant_collections = {}
    settings.default_collection_id = ""
    identity_factory.reset_identity_provider()
    reset_disabled_cache()
    reset_role_cache()
    acl_store.set_acl_store(acl)
    lifecycle.set_lifecycle_gate(lifecycle.LifecycleGate(reg, cache_seconds=0))
    app.state.vector_store, app.state.text_index = stores[DERIVED]
    app.state.graph_store = InMemoryGraphStore()
    app.state.tenant_quota = TenantQuota(0)
    app.state.rate_limiters = build_rate_limiters()
    app.state.retriever = entries[0].retriever
    app.state.collections = CollectionRegistry(entries, default_id=DERIVED)

    http = httpx.AsyncClient(transport=httpx.MockTransport(handler), timeout=120.0)
    recorded: list[dict[str, Any]] = []
    all_cases = cases()
    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        for prof in PROFILES:
            apply_profile(prof, out_dir, http)
            for case in (c for c in all_cases if c["profile"] == prof):
                headers: dict[str, str] = {}
                who = case["who"]
                if who is not None:
                    headers["X-API-Key"] = KEYS.get(who, "gk-not-a-key")
                content = None
                if case["method"] == "POST":
                    content = case["body"].encode("utf-8", "surrogatepass")
                    ct = case.get("content_type", "application/json")
                    if ct:
                        headers["Content-Type"] = ct
                CALLS.clear()
                resp = await client.request(case["method"], case["path"], headers=headers, content=content)
                try:
                    body: Any = resp.json()
                except ValueError:
                    body = {"__not_json__": resp.text}
                recorded.append({
                    "profile": prof, "name": case["name"], "method": case["method"], "path": case["path"],
                    "who": who, "body": case["body"], "content_type": case.get("content_type", "application/json"),
                    "status": resp.status_code,
                    "headers": {h: resp.headers[h] for h in ("retry-after", "content-type") if h in resp.headers},
                    "response": body, "llm_calls": list(CALLS),
                })
    await http.aclose()
    await reg.close()
    await acl.close()
    lifecycle.set_lifecycle_gate(None)
    acl_store.set_acl_store(None)
    R.checkpoint(os.path.join(out_dir, "registry.db"))
    R.checkpoint(os.path.join(out_dir, "acl.db"))

    texts = sorted(SEEN_TEXTS)
    doc_collections: list[dict[str, Any]] = []
    for cid, tenants in R.COLLECTIONS.items():
        vs, ti = stores[cid]
        chunks = R.corpus(cid, tenants)
        rank_v, rank_t = {}, {}
        for text in texts:
            rank_v[text] = [[s.chunk.id, s.score] for s in await vs.search(R.vec(text), top_k=10_000)]
            rank_t[text] = [[s.chunk.id, s.score] for s in await InMemoryTextIndex.search(ti, text, top_k=10_000)]
        doc_collections.append({
            "id": cid, "physical": cid if cid == DERIVED else f"phys_{cid}",
            "chunks": [{"id": c.id, "doc_id": c.doc_id, "content": c.content, "metadata": c.metadata,
                        "start_char": c.start_char, "end_char": c.end_char,
                        "symbol_glossary": c.symbol_glossary} for c in chunks],
            "vector": rank_v, "text": rank_t,
        })
    profiles = {name: {"env": {**BASE_ENV, **p["env"]}, "models": p["models"]} for name, p in PROFILES.items()}
    doc = {
        "derived": DERIVED, "dim": DIM, "keys": KEYS, "tenants": R.TENANTS, "roles": R.ROLES,
        "templates": TEMPLATES, "profiles": profiles,
        "collections": doc_collections, "cases": recorded,
    }
    os.unlink(os.path.join(out_dir, "models.json"))
    os.unlink(os.path.join(out_dir, "templates.json"))
    with open(os.path.join(out_dir, "golden.json"), "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=True, sort_keys=True, indent=0, separators=(",", ":"))
        f.write("\n")
    by: dict[int, int] = {}
    for r in recorded:
        by[r["status"]] = by.get(r["status"], 0) + 1
    print(f"{len(recorded)} cases; statuses {dict(sorted(by.items()))}; {len(texts)} query texts")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    asyncio.run(main(sys.argv[1]))
