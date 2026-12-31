"""Generate golden.json for go/internal/tenantapi/retrieval from the PYTHON code.

Run from anywhere with the shared env and this checkout's python/ on the path,
in a clean environment (no .env in the working directory, no RAG_* settings):

    cd "$(mktemp -d)" && env -i PATH=/usr/bin:/bin HOME="$PWD" \
      PYTHONPATH=<worktree>/python \
      /rag/envs/ragstack/bin/python <worktree>/go/internal/tenantapi/retrieval/testdata/gen_golden.py \
      <worktree>/go/internal/tenantapi/retrieval/testdata/golden.json

Every store, embedder and reranker is an in-process fake: nothing is sent
anywhere. Three sections:

* ``rrf``: random ranked lists (heavy ties, duplicates inside a list, empty
  lists, multi-collection stamps) through ``RRFScorer(k).fuse``; each fused
  score is recorded as ``float.hex()`` so the Go side compares bits.
* ``pipeline``: random requests through the router's own functions
  (``_retrieve_fused`` → ``_glossary_for_sources`` → ``_expand_sources`` →
  ``_to_sources``) over real ``HybridRetriever`` / ``MultiCollectionRetriever``
  objects whose stores are the fakes below; the expected value is
  ``RetrieveResponse.model_dump(mode="json")`` plus every store call.
* ``boilerplate``: ``is_boilerplate(content)`` for every chunk text used, so
  the Go test's classifier answers what Python's does.
"""
from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import random
import sys

import httpx

from ragstack.api.routers import query as q
from ragstack.config import settings
from ragstack.ingestion.boilerplate import is_boilerplate
from ragstack.models import Chunk, ScoredChunk
from ragstack.retrieval.retriever import CollectionLeg, HybridRetriever, MultiCollectionRetriever
from ragstack.scoring.scorers import RRFScorer, rerank_passage
from ragstack.tenancy import scope_filters

SEED = 1061
TENANT = "t1"

BODY = [
    "Aspirin reduces the risk of heart attack in some patients.",
    "The spike protein binds the ACE2 receptor.",
    "Mitochondria produce most of the cell's ATP.",
    "Dengue virus has four serotypes.",
    "CRISPR enables targeted genome editing.",
    "Results were consistent across all three cohorts.",
]
BOILER = [
    "This article is licensed under a Creative Commons Attribution 4.0 International "
    "License. To view a copy of this licence, visit "
    "http://creativecommons.org/licenses/by/4.0/. All rights reserved.",
    "Acknowledgements\nWe thank the staff of the core facility for their help. "
    "This work was funded by grant 123.",
    "References\n1. Smith J, et al. Nature. 2020;580:1-5.\n2. Doe A, et al. Cell. "
    "2019;177:2-9.\n3. Roe B. Science. 2018;360:3-4.\n4. Poe C. Lancet. 2017;1:5-6.",
]


# --------------------------------------------------------------------------- #
# RRF section
# --------------------------------------------------------------------------- #


def rrf_cases(rng: random.Random) -> list[dict]:
    out = []
    for n in range(320):
        k = rng.choice([60, 60, 60, 0, 1, 10, 59])
        n_lists = rng.choice([0, 1, 1, 2, 2, 2, 3, 4])
        pool = rng.randint(1, 12) if n % 4 else 1000  # every 4th: disjoint lists, rank ties
        stamped = rng.random() < 0.3
        lists = []
        for _ in range(n_lists):
            length = rng.choice([0, 0, 1, 3, 5, 8, 12])
            lst = []
            for _ in range(length):
                cid = f"c{rng.randrange(pool)}"
                coll = rng.choice(["A", "B", None]) if stamped else None
                lst.append({"id": cid, "collection": coll, "doc": f"d{rng.randrange(3)}"})
            if rng.random() < 0.5:  # mostly distinct ids within a list, as stores give
                seen, dedup = set(), []
                for e in lst:
                    if (e["collection"], e["id"]) not in seen:
                        seen.add((e["collection"], e["id"]))
                        dedup.append(e)
                lst = dedup
            lists.append(lst)
        if n % 10 == 0 and len(lists) >= 2:  # equal scores across legs: mirrored lists
            lists[1] = list(lists[0])
        # tag each element with its list index so "last list wins" is visible
        sc_lists = [
            [
                ScoredChunk(
                    chunk=Chunk(id=e["id"], doc_id=e["doc"], content=f"L{li}:{e['id']}"),
                    score=0.5,
                    collection=e["collection"],
                )
                for e in lst
            ]
            for li, lst in enumerate(lists)
        ]
        fused = RRFScorer(k=k).fuse(sc_lists)
        out.append({
            "k": k,
            "lists": lists,
            "fused": [
                {"id": f.chunk.id, "collection": f.collection, "content": f.chunk.content,
                 "score_hex": f.score.hex()}
                for f in fused
            ],
        })
    return out


# --------------------------------------------------------------------------- #
# fakes
# --------------------------------------------------------------------------- #


def to_chunk(c: dict, glossary: bool) -> Chunk:
    return Chunk(
        id=c["id"], doc_id=c["doc_id"], content=c["content"], metadata=dict(c["metadata"]),
        start_char=c["start_char"], end_char=c["end_char"],
        symbol_glossary=c["symbol_glossary"] if glossary else "",
    )


class Calls:
    def __init__(self) -> None:
        self.vector: list[list] = []
        self.text: list[list] = []
        self.get_chunks: list[list] = []
        self.glossary: list[list] = []
        self.passages: list[list[str]] = []


class FakeEmbedder:
    def __init__(self, queries: list[str]) -> None:
        self.queries = queries

    async def embed(self, texts):
        return [[float(self.queries.index(t))] for t in texts]


class FakeVector:
    def __init__(self, cid: str, coll: dict, queries: list[str], calls: Calls) -> None:
        self.cid, self.coll, self.queries, self.calls = cid, coll, queries, calls
        self.by_id = {c["id"]: c for c in coll["universe"]}

    async def search(self, query_vector, top_k=5, filters=None):
        query = self.queries[int(query_vector[0])]
        self.calls.vector.append([self.cid, query, top_k])
        ids = self.coll["vector"].get(query, [])[:top_k]
        return [ScoredChunk(chunk=to_chunk(self.by_id[i], False), score=1.0 - j * 0.01,
                            retrieval_method="vector") for j, i in enumerate(ids)]

    async def get_chunks(self, chunk_ids, filters=None):
        self.calls.get_chunks.append([self.cid, list(chunk_ids)])
        tenants = filters["tenant_id"]
        return [to_chunk(self.by_id[i], False) for i in chunk_ids
                if i in self.by_id and self.by_id[i]["metadata"]["tenant_id"] in tenants]


class FakeText:
    def __init__(self, cid: str, coll: dict, calls: Calls) -> None:
        self.cid, self.coll, self.calls = cid, coll, calls
        self.by_id = {c["id"]: c for c in coll["universe"]}

    async def search(self, query, top_k=5, filters=None):
        self.calls.text.append([self.cid, query, top_k])
        ids = self.coll["text"].get(query, [])[:top_k]
        return [ScoredChunk(chunk=to_chunk(self.by_id[i], True), score=9.0 - j * 0.1,
                            retrieval_method="bm25") for j, i in enumerate(ids)]

    async def get_symbol_glossaries(self, chunk_ids, tenants, *, timeout=None):
        self.calls.glossary.append([self.cid, list(chunk_ids)])
        out = {}
        for i in chunk_ids:
            c = self.by_id.get(i)
            if c and c["metadata"]["tenant_id"] in tenants and c["symbol_glossary"]:
                out[(c["metadata"]["tenant_id"], i)] = c["symbol_glossary"]
        return out


class FakeReranker:
    def __init__(self, spec: dict, calls: Calls) -> None:
        self.model = spec["model"]
        self.include_symbol_glossary = spec["include_glossary"]
        self.fail = spec["fail"]
        self.calls = calls

    async def score(self, query, chunks, top_k=None):
        passages = [rerank_passage(c, self.include_symbol_glossary) for c in chunks]
        self.calls.passages.append(passages)
        if self.fail == "connect":
            raise httpx.ConnectError("boom")
        if self.fail == "invalid":
            raise ValueError("rerank response invalid: no results")
        scores = [passage_score(p) for p in passages]
        order = sorted(range(len(chunks)), key=lambda i: (-scores[i], i))
        if top_k is not None:
            order = order[:top_k]
        return [ScoredChunk(chunk=chunks[i], score=scores[i]) for i in order]


def passage_score(passage: str) -> float:
    """The fake cross-encoder: a coarse hash of the passage text (seven
    buckets, so ties are common; the Go fake computes the same)."""
    return (int(hashlib.sha1(passage.encode("utf-8")).hexdigest()[:8], 16) % 7) / 7.0


# --------------------------------------------------------------------------- #
# pipeline section
# --------------------------------------------------------------------------- #


def make_collection(rng: random.Random, cid: str, queries: list[str], shared_ids: list[str]) -> dict:
    universe = []
    n_docs = rng.randint(1, 3)
    ids_here = []
    for d in range(n_docs):
        n_chunks = rng.randint(1, 6)
        doc_ids = [f"{cid}-d{d}-c{j}" for j in range(n_chunks)]
        if shared_ids and d == 0:  # the same chunk ids in several collections
            doc_ids[: len(shared_ids)] = shared_ids[:n_chunks]
            doc_ids = doc_ids[:n_chunks]
        for j, chunk_id in enumerate(doc_ids):
            md: dict = {
                "tenant_id": rng.choice([TENANT, TENANT, TENANT, "public", "t2"]),
                "title": f"Doc {d}",
                "year": rng.choice([2019, 2020, 2021]),
            }
            prev = doc_ids[j - 1] if j > 0 else None
            nxt = doc_ids[j + 1] if j + 1 < n_chunks else None
            style = rng.random()
            if style < 0.1:
                prev = "None" if prev is None else prev
                nxt = "None" if nxt is None else nxt
            elif style < 0.15:
                nxt = f"{cid}-dangling-{j}"
            elif style < 0.2:
                prev = "" if prev is None else f"  {prev} "
            md["prev_chunk_id"] = prev
            md["next_chunk_id"] = nxt
            if style > 0.95:
                del md["next_chunk_id"]
            b = rng.random()
            if b < 0.15:
                md["is_boilerplate"] = True
            elif b < 0.2:
                md["is_boilerplate"] = False
            elif b < 0.23:
                md["is_boilerplate"] = "true"  # not a bool: the classifier decides
            if rng.random() < 0.05:
                md["_rs_collection"] = "stale"
            content = rng.choice(BOILER) if rng.random() < 0.2 else rng.choice(BODY)
            content = f"{content} [{chunk_id}]" if rng.random() < 0.1 else content
            start = rng.randint(0, 500)
            end = start + rng.choice([0, 0, 50, 120]) if rng.random() < 0.8 else max(0, start - 3)
            universe.append({
                "id": chunk_id, "doc_id": f"{cid}-doc{d}", "content": content, "metadata": md,
                "start_char": start, "end_char": end,
                "symbol_glossary": rng.choice(["", "", "µ — micro", "× — times"]),
            })
            ids_here.append(chunk_id)
    readable = [c["id"] for c in universe if c["metadata"]["tenant_id"] in (TENANT, "public")]
    vec, txt = {}, {}
    for qtext in queries:
        def pick():
            if not readable or rng.random() < 0.08:
                return []
            n = rng.randint(1, len(readable))
            return rng.sample(readable, n)
        vec[qtext] = pick()
        txt[qtext] = pick() if rng.random() < 0.7 else list(vec[qtext])  # mirrored legs: equal scores
    return {"id": cid, "universe": universe, "vector": vec, "text": txt}


def make_case(rng: random.Random, n: int) -> dict:
    multi = rng.random() < 0.45
    n_coll = rng.randint(1, 5) if multi else 1
    base = f"query {n}"
    variants = [base]
    if rng.random() < 0.2:
        variants += [f"{base} variant {i}" for i in range(rng.randint(1, 2))]
    shared = [f"shared-{n}-{j}" for j in range(rng.randint(0, 3))] if multi else []
    colls = [make_collection(rng, f"col{n}x{i}", variants, shared) for i in range(n_coll)]
    reranker = None
    if rng.random() < 0.55:
        reranker = {
            "model": rng.choice(["bge-reranker", "", "nemotron-rerank"]),
            "include_glossary": rng.random() < 0.5,
            "fail": rng.choice([None] * 8 + ["connect", "invalid"]),
        }
    strict = reranker is not None and rng.random() < 0.15
    if rng.random() < 0.02:
        strict = True  # rerank_required with no reranker / with rerank=false
    rerank_flag = rng.choice([None, None, None, True, False])
    if strict and reranker is not None and rerank_flag is False and rng.random() < 0.7:
        rerank_flag = None
    return {
        "name": f"case{n}",
        "config": {
            "multiplier": rng.choice([1, 2, 2, 3]),
            "rerank_candidates": rng.choice([3, 10, 50]),
            "max_per_doc": rng.choice([0, 0, 1, 2]),
            "demote": rng.random() < 0.3,
            "glossary_timeout": rng.choice([2.0, 2.0, 0.0]),
        },
        "request": {
            "query": base,
            "variants": variants,
            "top_k": rng.choice([1, 2, 3, 5, 8]),
            "mode": rng.choice(["hybrid", "hybrid", "vector", "bm25"]),
            "multi": multi,
            "rerank": rerank_flag,
            "rerank_candidates": rng.choice([None, None, 2, 6]),
            "reranker": reranker,
            "rerank_required": strict,
            "context_window": rng.choice([0, 0, 1, 2, 3]),
            "include_symbol_glossary": rng.random() < 0.3,
        },
        "collections": colls,
    }


async def run_case(case: dict) -> dict:
    cfg, req = case["config"], case["request"]
    settings.rerank_candidates = cfg["rerank_candidates"]
    settings.rerank_glossary_timeout = cfg["glossary_timeout"]
    settings.reranker_strict_max_wait = 0.0
    calls = Calls()
    scoped = scope_filters({}, TENANT, [])
    retrievers, stores = [], []
    for col in case["collections"]:
        vs = FakeVector(col["id"], col, req["variants"], calls)
        ti = FakeText(col["id"], col, calls)
        hr = HybridRetriever(
            vs, ti, FakeEmbedder(req["variants"]), graph_store=None,
            rrf_scorer=RRFScorer(k=60), candidate_multiplier=cfg["multiplier"],
            collection=f"phys-{col['id']}", max_per_doc=cfg["max_per_doc"],
            demote_boilerplate=cfg["demote"], boilerplate_config=None,
        )
        retrievers.append(hr)
        stores.append(vs)
    if not req["multi"]:
        retriever, filters = retrievers[0], scoped
        targets = {None: (stores[0], scoped)}
    else:
        legs = [CollectionLeg(id=col["id"], retriever=hr, physical=f"phys-{col['id']}",
                              vector_store=vs, extra_tenants=[])
                for col, hr, vs in zip(case["collections"], retrievers, stores, strict=True)]
        retriever = MultiCollectionRetriever(legs, graph_store=None, rrf_scorer=RRFScorer(k=60))
        filters = {}
        targets = {col["id"]: (vs, scope_filters({}, TENANT, []))
                   for col, vs in zip(case["collections"], stores, strict=True)}
    reranker = FakeReranker(req["reranker"], calls) if req["reranker"] else None
    degraded: list = []
    report = q.RerankReport()
    expect: dict = {}
    try:
        q._check_rerank_required(req["rerank_required"], reranker, req["rerank"])
        scored = await q._retrieve_fused(
            retriever, reranker, req["query"], req["variants"], req["top_k"], filters, False,
            rerank=req["rerank"], rerank_candidates=req["rerank_candidates"], tenant_id=TENANT,
            mode=req["mode"], degraded=degraded, rerank_shared=False,
            rerank_required=req["rerank_required"], rerank_report=report,
        )
        if req["include_symbol_glossary"]:
            scored = await q._glossary_for_sources(retriever, scored, filters, TENANT)
        context = await q._expand_sources(targets, scored, req["context_window"])
        resp = q.RetrieveResponse(
            sources=q._to_sources(scored, context, include_symbol_glossary=req["include_symbol_glossary"]),
            degraded=degraded or None, reranker_model=report.model,
        )
        expect["response"] = resp.model_dump(mode="json")
    except Exception as e:  # noqa: BLE001 — the error is the expectation
        detail = getattr(e, "detail", None)
        expect["error"] = {"class": type(e).__name__, "message": detail if detail is not None else str(e),
                           "status": getattr(e, "status_code", None)}
    expect["vector_calls"] = sorted(calls.vector)
    expect["text_calls"] = sorted(calls.text)
    expect["get_chunks_calls"] = calls.get_chunks
    expect["glossary_calls"] = calls.glossary
    expect["rerank_passages"] = calls.passages
    return {**case, "readable": scoped["tenant_id"], "expect": expect}


def main() -> None:
    out_path = sys.argv[1]
    logging.disable(logging.CRITICAL)  # the fallbacks log by design
    rng = random.Random(SEED)
    rrf = rrf_cases(rng)
    pipeline = [asyncio.run(run_case(make_case(rng, n))) for n in range(220)]
    contents = sorted({c["content"] for case in pipeline for col in case["collections"]
                       for c in col["universe"]})
    golden = {
        "generator": "go/internal/tenantapi/retrieval/testdata/gen_golden.py",
        "seed": SEED,
        "rrf": rrf,
        "pipeline": pipeline,
        "boilerplate": {c: is_boilerplate(c) for c in contents},
    }
    with open(out_path, "w", encoding="utf-8") as f:
        json.dump(golden, f, ensure_ascii=False, separators=(",", ":"), sort_keys=True)
        f.write("\n")
    n_err = sum(1 for p in pipeline if "error" in p["expect"])
    print(f"rrf={len(rrf)} pipeline={len(pipeline)} errors={n_err}", file=sys.stderr)


if __name__ == "__main__":
    main()
