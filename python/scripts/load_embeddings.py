#!/usr/bin/env python
"""**Load** stage for the decoupled bulk pipeline (ADR-0001 offline plane, #141).

Reads one or more JSONL **embedding files** (produced by ``embed_shard.py``) and
upserts them into Qdrant/ES by reusing ``IngestionPipeline.index_chunks`` — the
same delete-prior → upsert → index logic as the coupled pipeline, no fork. The
embed work is already done, so this stage needs **only** the stores (no embedding
fleet). The collection's vector dim is taken from the embedding file **header**
(no embedder probe), and mismatched-dim files are rejected before any write.

**Backpressure follow-up:** #141's must-have — throttling upserts on Qdrant's
live health — will land as a ``BackpressuredVectorStore`` decorator wrapping the
pipeline's ``vector_store``; ``index_chunks`` is unchanged when it arrives, so is
this tool. Until then it loads at full rate (safe on an uncapped Qdrant).

Idempotent: deterministic ids + upsert-only + per-doc delete-prior, so re-running
(engine retry / resume) overwrites in place.

**Chunk cap** (#291, #849): the cap is ``--max-chunks N`` (default 0 = off) —
an INPUT, decided by whoever submits the load (the API for a user job, the
operator for a bulk job), never derived here from the worker's settings. The
registry entry's explicit ``max_chunks`` override still wins (``0`` = exempt):
it is per-collection data the tool already resolves, not deployment policy.
The invocation is the job: the files' header ``count`` values are summed, ONE
live ``count()`` is taken before the first file is read, and a load that would
cross the cap is refused whole (exit 1, nothing written, the summary and stderr
report ``live``/``incoming``/``cap``/``would_fit`` under ``chunk_cap_exceeded``).
Every summary — refused or not — and the manifest record the cap applied:
``chunk_cap: {effective, source}``, ``source`` one of ``input`` /
``registry_override`` / ``none`` (``effective`` 0 = unlimited).
``--replay`` is never capped: it restores what was already admitted.

**Replay mode** (``--replay``, #358): instead of embedding files, an ORDERED list
of archive version directories (``ragstack-archive/1``, the ``versions/<n>/``
folders the ingest workflows archive into the owner's Workspace) — the
restore-collection workflow's tool. Every version is verified (sha256s,
geometry, and ``manifest.spec_hash == --spec-hash``, the registry row's) BEFORE
anything is written — or created: the physical stores are ensured only after
verification passes. A refusal exits **3** with an ``ArchiveCorrupt:`` /
``SpecMismatch:`` line (the API marks the collection ``lost``); a registry
disagreement between this worker and the API exits **2**; a mid-stream failure
exits **1** (both leave it ``dormant``, retried). Chunk versions replace their
documents and upsert both legs; tombstone versions delete by doc id.

**SIGTERM** (#341, either mode): while ``--bulk-refresh`` has the refresh
interval parked, a SIGTERM restores it and exits **143**, which ``restore.py``'s
``classify_failure`` treats like any non-3 code: ``dormant``, retried.

**Store URLs have no default** (#636, the #454 rule): on the deployment host
``localhost:6333`` / ``:9200`` are the PRODUCTION stores. Per leg the URL comes
from the collection's route (``QDRANT_COLLECTION_ROUTES`` /
``ES_COLLECTION_ROUTES``, which always wins), else ``--qdrant-url`` /
``--es-url``, else an EXPLICITLY configured ``QDRANT_URL`` / ``ELASTICSEARCH_URL``
— never the code default. With none of those the run exits 2 naming the flag.
A collection is required on every backend; ``--vector-backend memory`` needs
no URL.

**Glossary from a file** (``--glossary-file``, #847 G1): every chunk's
``symbol_glossary`` field and ``metadata.symbol_glossary_version`` are rendered
from a ``glossary.jsonl`` (:mod:`ragstack.ingestion.glossary_file`) with the
file's own config — positional, value-only, ``Glossary.for_chunk`` — instead of
what the embedding file carries; the stamp is ``<glossary_version>@file/1``.
Before any store is created or written, every document of every embedding file
is checked, and one failing document refuses the whole load (exit 2):

* *The text.* An embedding file holds chunks, not documents, so the text a
  document's chunks were cut from is REASSEMBLED from them (``content`` pasted
  by ``start_char``, ``ingestion/reassembly.py``, the backfill's procedure) and
  its ``content_key`` compared with the row's ``text_sha256``. The chunkers
  slice ``content`` from the document's own spans; when they tile it (every
  chunker but ``fixed_token`` under a WordPiece tokenizer), the reassembly is
  exact. When they do not, the row's masked identity (``text_chars`` +
  ``text_ws_sha256``: whitespace and ignorable characters replaced by spaces,
  offsets pinned) verifies it as ``verified_ws``. A document neither check
  verifies is ``unverifiable`` when the reassembly has a gap (e.g.
  ``--boilerplate drop``), refused unless ``--glossary-allow-unverifiable``,
  and otherwise a real ``mismatch``, refused regardless.
* *A document with no row* is refused, never given the rules instead: the file
  is the record of what is attached, so a silent fallback would load a
  glossary nothing records, and the absent row is itself evidence that the file
  was built over another document set.

Without ``--glossary-file`` the chunks load exactly as the embedding file holds
them.

Usage (substitute the stores you actually mean to write to)::

    python scripts/load_embeddings.py shard.s0.emb.jsonl shard.s1.emb.jsonl \
        --collection-id my-collection \
        --qdrant-url http://CHANGE-ME-QDRANT:6333 --es-url http://CHANGE-ME-ES:9200 \
        --out load-summary.json
"""
from __future__ import annotations

import argparse
import asyncio
import contextlib
import json
import os
import signal
import sys

from ragstack.ingestion.chunk_cap import ChunkCapExceeded, check_chunk_cap
from ragstack.ingestion.chunker_config import (
    structure_from_params,
    text_render_glossary_refusal,
)
from ragstack.ingestion.chunkers import RecursiveCharacterChunker
from ragstack.ingestion.embedding_file import EmbeddingFileError, read_header
from ragstack.ingestion.glossary_file import (
    GlossaryFileError,
    file_provenance,
    read_glossary_file,
    resolve_documents,
)
from ragstack.ingestion.load_embeddings import (
    REPLAY_BATCH,
    GlossaryAttach,
    ReplayRefused,
    run_load_file,
    run_replay,
    verify_replay,
)
from ragstack.ingestion.loaders import JsonlLoader
from ragstack.ingestion.pipeline import IngestionPipeline
from ragstack.ingestion.reassembly import Reassembled, reassemble
from ragstack.ingestion.receipts import (
    DuplicateReceiptError,
    check_distinct_receipt_paths,
    distinct_provenance,
    merge_summary,
)
from ragstack.ops import ingest_target
from ragstack.provenance import add_provenance_arguments, provenance_from_args
from ragstack.stores.backpressure import BackpressuredVectorStore
from ragstack.stores.elasticsearch import ElasticsearchTextIndex
from ragstack.stores.memory import InMemoryTextIndex, InMemoryVectorStore
from ragstack.stores.qdrant import UPSERT_MAX_BYTES_DEFAULT, QdrantVectorStore


# Placeholder embedder/chunker: the load stage never embeds or chunks. A stub
# with no dependencies keeps the pipeline constructor happy without importing the
# embedding stack.
class _NoEmbed:
    async def embed(self, texts):  # pragma: no cover - never called
        raise RuntimeError("load stage does not embed")


async def _build_pipeline(args, target=None) -> IngestionPipeline:
    if (args.vector_backend == "qdrant") != (args.text_backend == "elasticsearch"):
        raise SystemExit(
            "vector-backend and text-backend must be consistent (both durable or "
            f"both in-memory); got vector={args.vector_backend} text={args.text_backend}"
        )
    if args.backpressure and args.backpressure_poll <= 0:
        # A zero/negative poll would busy-loop get_collection at full request rate
        # while the collection is not green — throttle, don't hammer.
        raise SystemExit("--backpressure-poll must be > 0")
    # Replay does its own per-version delete-prior (a document's chunks may
    # span two upsert batches, and index_chunks' per-batch delete would remove
    # the first batch's rows) — see run_replay.
    replay = bool(getattr(args, "replay", None))
    # The graph leg rides along ONLY for replay (#380): a tombstone version
    # must drop its documents' triples too, scoped to THIS collection — the
    # stamp `collection=` is what keeps `delete_by_doc` from crossing into
    # another collection's copy of the same doc id (#209). The load path
    # deliberately gets none: it never wrote triples, so it has none to drop.
    # Built FIRST, so a missing graph URI is refused before any store is
    # opened or created (#454).
    graph_store = _graph_store_for_replay() if replay and target is not None else None
    if args.vector_backend == "memory":
        vstore = InMemoryVectorStore()
        tindex = InMemoryTextIndex()
    else:
        if target is None:  # pragma: no cover — main() resolves before calling
            raise SystemExit("internal: no ingest target resolved")
        # Dim comes from the embedding files themselves (their header), and every
        # file must agree — a wrong-dim file (e.g. 768-d BGE into a 4096-d SFR
        # collection) is caught here, before the collection is created/written.
        dims = set()
        if getattr(args, "replay", None):
            # The archive manifests carry the geometry (already verified by
            # _replay before this runs); a tombstone-only version has none,
            # and the registry entry's dim is authoritative anyway
            # (check_build below refuses a disagreeing archive).
            from ragstack.ingestion.archive import read_manifest

            for vdir in args.replay:
                geom = read_manifest(vdir).get("vectors") or {}
                if geom.get("dim"):
                    dims.add(int(geom["dim"]))
            dims = dims or {target.vector_dim}
        for f in args.embeddings:
            d = read_header(f).get("dim")
            if not d:
                raise SystemExit(f"{f}: embedding file header missing/zero 'dim'")
            dims.add(int(d))
        if len(dims) > 1:
            raise SystemExit(f"embedding files disagree on dim: {sorted(dims)}")
        dim = next(iter(dims))
        # The files' dim must also match the registry entry, or this load builds a
        # store whose vectors are not the ones the entry promises (#263/ADR-0002).
        # The STORED size (#1061): embedding_output_dim when the entry sets one
        # (the vectors must already be cut — a load applies nothing), else the
        # model's dim, exactly as before.
        target.check_vector_dim(dim)
        # Both names come from the registry entry, never from the command line.
        # A contradicting --es-index was refused during resolution.
        es_index = target.es_index
        # The cluster comes from the entry too: a routed index (ES_COLLECTION_ROUTES)
        # overrides --es-url, so a bulk load cannot fill the default cluster's copy
        # of an index the API reads from another one.
        es_url = target.es_url or args.es_url
        vstore = QdrantVectorStore(url=target.qdrant_url, collection=target.collection,
                                   vector_size=dim, timeout=args.qdrant_timeout,
                                   upsert_batch_size=args.upsert_batch_size,
                                   upsert_concurrency=args.upsert_concurrency,
                                   upsert_max_bytes=args.upsert_max_bytes,
                                   vector_datatype=target.qdrant_vector_datatype,
                                   vector_datatype_explicit=target.qdrant_vector_datatype_explicit)
        await vstore.ensure_collection()
        if args.backpressure:
            # #141: hold each upsert until the collection is green, so a bulk load
            # never piles unindexed vectors onto a Qdrant that is optimizing (the
            # VMA-exhaustion driver). Transparent to index_chunks/the pipeline.
            vstore = BackpressuredVectorStore(
                vstore, poll_interval=args.backpressure_poll,
                max_wait=args.backpressure_max_wait,
            )
        # --bulk-refresh turns OFF the per-write forced refresh. That is the whole
        # win: measured mid-build, forced refreshes were ~99% of the text leg's
        # wall clock. Parking index.refresh_interval (below) is the smaller,
        # complementary half — it governs the periodic background refresh, which an
        # explicit per-request refresh bypasses entirely.
        tindex = ElasticsearchTextIndex(url=es_url, index=es_index,
                                        refresh_on_write=not args.bulk_refresh)
        await tindex.ensure_index()
    return IngestionPipeline(loader=JsonlLoader(), chunker=RecursiveCharacterChunker(),
                             embedder=_NoEmbed(), vector_store=vstore, text_index=tindex,
                             graph_store=graph_store,
                             collection=target.collection if target is not None else None,
                             delete_concurrency=args.delete_concurrency,
                             delete_prior=not (args.no_delete_prior or replay))


def _graph_store_for_replay(settings=None):
    """The durable graph backend the API writes triples to, built from the
    same settings (``GRAPH_BACKEND`` / ``NEO4J_*``) — or ``None``. Only
    ``neo4j`` counts: an in-memory graph is process-local, so a worker's copy
    would hold nothing to delete. Constructed directly rather than through
    ``api.deps`` so the worker stays free of the FastAPI app.

    ``NEO4J_URI`` must be explicitly configured and non-empty (#454): its code
    default, ``bolt://localhost:7687``, is the PRODUCTION graph on the
    deployment host, and replay deletes triples. Otherwise: exit 2."""
    if settings is None:
        from ragstack.config import settings

    if settings.graph_backend != "neo4j":
        return None
    uri = (getattr(settings, "neo4j_uri", "") or "").strip()
    if not (uri and ingest_target.configured_explicitly(settings, "neo4j_uri")):
        _refuse("NEO4J_URI is required with GRAPH_BACKEND=neo4j: it is not configured "
                "(or is empty), and replay writes the graph leg — there is no "
                "default, because the conventional bolt://localhost:7687 is the "
                "PRODUCTION graph on the deployment host (#454).")
    from ragstack.stores.neo4j import Neo4jGraphStore

    return Neo4jGraphStore(uri=uri, user=settings.neo4j_user,
                           password=settings.neo4j_password,
                           database=settings.neo4j_database or None)


#: Exit status when SIGTERM stopped a load after the parked refresh interval
#: was restored: the shell convention for "terminated by signal 15" (128 + 15),
#: so a supervisor reads it the same as a default-action SIGTERM death (#341).
EXIT_SIGTERM = 128 + signal.SIGTERM


class Terminated(Exception):
    """SIGTERM stopped the load; the parked refresh interval was restored first."""


@contextlib.asynccontextmanager
async def parked_refresh(tindex, enabled: bool):
    """Park the text index's refresh interval for a bulk load and restore it on
    the way out — normal return, failure, cancellation, SIGINT **or SIGTERM**.

    Both load paths (embedding files and ``--replay``) go through this one
    manager so the park/restore pair cannot drift between them. Yields the
    prior value (``None`` when nothing was parked: ``enabled`` false, or a text
    index without ``bulk_load_refresh`` such as the in-memory one).

    #341: SIGTERM's default action kills the process without unwinding, so a
    plain ``kill``, a container/supervisor teardown or an engine cancellation
    used to leave the index at ``refresh_interval: -1``. While parked, a
    one-shot SIGTERM handler cancels the running task instead, the restore
    below runs, and :class:`Terminated` is raised (``main`` maps it to
    :data:`EXIT_SIGTERM`). The handler removes itself on first delivery, so a
    second SIGTERM gets the default action and still kills; it is also removed
    when the manager exits. Outside the parked window nothing is installed —
    there is nothing to restore there.
    """
    if not (enabled and hasattr(tindex, "bulk_load_refresh")):
        yield None
        return
    loop = asyncio.get_running_loop()
    task = asyncio.current_task()
    term = {"seen": False, "armed": False}

    def _on_sigterm() -> None:
        term["seen"] = True
        loop.remove_signal_handler(signal.SIGTERM)  # a second SIGTERM kills
        print("SIGTERM: stopping; restoring refresh_interval before exit "
              "(send SIGTERM again to kill without restoring)",
              file=sys.stderr, flush=True)
        if term["armed"] and task is not None:
            task.cancel()

    # Installed BEFORE parking: a SIGTERM that lands while the park request is
    # in flight is held (not armed yet) and honoured as soon as it returns,
    # rather than killing the process with the setting possibly applied.
    try:
        loop.add_signal_handler(signal.SIGTERM, _on_sigterm)
        installed = True
    except (NotImplementedError, RuntimeError):  # pragma: no cover — no unix signals
        installed = False
    try:
        prior = await tindex.bulk_load_refresh(True)
        print(f"refresh_interval parked (was {prior or 'default'})", flush=True)
        try:
            term["armed"] = True
            if term["seen"]:
                raise asyncio.CancelledError
            yield prior
        except asyncio.CancelledError:
            if not term["seen"]:
                raise  # SIGINT / an outer cancellation: unchanged behaviour
            if task is not None:
                task.uncancel()
            raise Terminated("terminated by SIGTERM; refresh_interval was restored") from None
        finally:
            term["armed"] = False
            await tindex.restore_refresh(prior)
            try:
                await tindex.refresh()
            except Exception as e:
                if not term["seen"]:
                    raise  # a normal exit must not report a stale index as fresh
                # Stopping on SIGTERM: the interval is restored, so the index
                # refreshes on its own; a failed forced refresh must not turn
                # the 143 into a traceback and exit 1.
                print(f"refresh_interval restored; forced refresh failed: {e!r}",
                      file=sys.stderr, flush=True)
            else:
                print("refresh_interval restored + index refreshed", flush=True)
        if term["seen"]:
            # Landed during the restore itself: the load finished, but the
            # stop was asked for — exit as terminated, not as success.
            raise Terminated("terminated by SIGTERM; refresh_interval was restored")
    finally:
        if installed:
            loop.remove_signal_handler(signal.SIGTERM)


async def _replay(args, target) -> int:
    """``--replay``: verify every version, THEN build the stores, then replay.

    Exit codes are the API's classification signal (restore.py): **3** = the
    archive was refused (nothing written, not even the physical collection —
    verification runs before ``_build_pipeline`` ensures it) → ``lost``;
    **2** = the worker's registry disagrees with the API's (a deployment
    misconfiguration, retried once fixed) → ``dormant``; **1** = a mid-stream
    failure after verification → ``dormant``, retried.
    """
    spec_hash = args.spec_hash or (target.spec.spec_hash() if target is not None else "")
    if target is not None and args.spec_hash and target.spec.spec_hash() != args.spec_hash:
        # The API passed the registry row's hash; the worker resolved the same
        # id to a different spec. Not an archive problem — the two processes
        # read different registries — so exit 2 (dormant, retried), not 3.
        print(f"registry disagreement: --spec-hash {args.spec_hash!r} != registry entry "
              f"{target.collection_id!r} spec_hash {target.spec.spec_hash()!r} as this "
              "worker reads it; fix the worker's registry configuration",
              file=sys.stderr, flush=True)
        return 2
    collection_id = target.collection_id if target is not None else (args.collection_id or "")
    try:
        manifests = verify_replay(list(args.replay), spec_hash=spec_hash,
                                  collection_id=collection_id)
    except ReplayRefused as e:
        # Nothing was written — and nothing created: the stores are ensured
        # only below. Exit 3 is what the API's restore watcher classifies as
        # `lost` (the marker line is its secondary signal).
        print(str(e), file=sys.stderr, flush=True)
        return 3
    pipeline = await _build_pipeline(args, target)
    try:
        async with parked_refresh(pipeline.text_index, args.bulk_refresh):
            summary = await run_replay(
                pipeline, list(args.replay), spec_hash=spec_hash, collection_id=collection_id,
                batch_size=args.replay_batch, delete_concurrency=args.delete_concurrency,
                log=lambda msg: print(msg, flush=True), manifests=manifests,
            )
    finally:
        if pipeline.graph_store is not None and hasattr(pipeline.graph_store, "close"):
            await pipeline.graph_store.close()
    out = summary.as_dict()
    # ADR-0010 decision 8: a restore writes no version, so its load summary is
    # where "which workflow / image replayed this" is recorded.
    out["provenance"] = provenance_from_args(args)
    with open(args.out, "w", encoding="utf-8") as fh:
        json.dump(out, fh, indent=2, sort_keys=True)
    print(f"replayed {summary.n_versions} version(s): {summary.n_chunks} chunk(s) upserted, "
          f"{summary.n_docs_deleted} doc(s) tombstoned in {summary.seconds:.1f}s → {args.out}",
          flush=True)
    if summary.status != "completed":
        print(summary.error, file=sys.stderr, flush=True)
        return 1
    return 0


#: Where the cap a load applied came from (#849).
CAP_FROM_INPUT, CAP_FROM_REGISTRY, CAP_NONE = "input", "registry_override", "none"


def _chunk_cap_for(args, target) -> tuple[int | None, dict]:
    """The cap this load is bounded by (``None`` = unlimited) and its record
    ``{"effective": N, "source": ...}`` (``effective`` 0 = unlimited).

    Precedence (#849): the registry entry's explicit ``max_chunks`` override
    (``0`` = exempt), else ``--max-chunks`` (0 = off). Nothing comes from the
    worker's settings: who is capped, at what, is the submitter's policy —
    the API derives it per job and passes it, as it does for ``ingest_shard``."""
    spec = getattr(target, "spec", None) if target is not None else None
    override = getattr(spec, "max_chunks", None)
    if override is not None:
        cap = int(override) if int(override) > 0 else None
        return cap, {"effective": cap or 0, "source": CAP_FROM_REGISTRY}
    flag = max(0, int(getattr(args, "max_chunks", 0) or 0))
    if flag:
        return flag, {"effective": flag, "source": CAP_FROM_INPUT}
    return None, {"effective": 0, "source": CAP_NONE}


def _record_provenance(args, summary: dict) -> None:
    """ADR-0010 decision 8, #821: the load summary says which workflow and
    which tools image loaded it (``provenance``, this step's own record) and
    which image(s) embedded the files it loaded (``embed_provenance``: the
    distinct header ``provenance`` objects, sorted, plus
    ``n_files_without_provenance`` for files whose header carries none — an
    embed step older than v1.6.20, or a file that cannot be read)."""
    summary["provenance"] = provenance_from_args(args)
    headers: list[dict | None] = []
    for f in args.embeddings:
        try:
            headers.append(read_header(f).get("provenance"))
        except (OSError, EmbeddingFileError):
            headers.append(None)
    summary["embed_provenance"], summary["n_files_without_provenance"] = \
        distinct_provenance(headers)


def _file_chunk_count(path: str) -> int:
    """Chunks in one embedding file: the header's ``count`` (what
    ``write_embedding_file`` records), else one line per record."""
    header = read_header(path)
    if header.get("count") is not None:
        return int(header["count"])
    with open(path, encoding="utf-8") as fh:
        return max(0, sum(1 for line in fh if line.strip()) - 1)


async def _refuse_over_cap(args, pipeline, cap: int | None, record: dict) -> int | None:
    """The bulk path's cap gate (#291): sum the files' header counts, take ONE
    live count, and refuse the whole invocation before the first file is read
    when it would cross ``cap``. Returns an exit code on refusal, else None.
    ``record`` is :func:`_chunk_cap_for`'s, merged into the refusal's
    ``chunk_cap``."""
    if cap is None:
        return None
    incoming = sum(_file_chunk_count(f) for f in args.embeddings)
    try:
        await check_chunk_cap(pipeline.vector_store, incoming, cap)
    except ChunkCapExceeded as e:
        files = list(args.embeddings)
        summary = {
            "n_shards": len(files), "n_shards_failed": len(files), "n_docs": 0,
            "n_chunks": 0, "failed_shards": sorted(files),
            "errors": dict.fromkeys(files, str(e)), "chunk_cap": {**e.detail(), **record},
        }
        _record_provenance(args, summary)
        with open(args.out, "w", encoding="utf-8") as fh:
            json.dump(summary, fh, indent=2, sort_keys=True)
        print(str(e), file=sys.stderr, flush=True)
        print(f"refused: nothing written → {args.out}", flush=True)
        return 1
    return None


async def amain(args, target=None) -> int:
    if getattr(args, "replay", None):
        return await _replay(args, target)
    pipeline = await _build_pipeline(args, target)
    # The chunk cap (#291): whole-invocation, one count, before the first read.
    cap, cap_record = _chunk_cap_for(args, target)
    refused = await _refuse_over_cap(args, pipeline, cap, cap_record)
    if refused is not None:
        return refused
    # Files hold disjoint document sets and chunk ids are deterministic, so
    # concurrent files cannot race on a doc_id or duplicate a point (#323). Receipts
    # are collected positionally, so the summary is identical to the serial run
    # regardless of completion order.
    sem = asyncio.Semaphore(max(1, args.file_concurrency))
    receipts: list = [None] * len(args.embeddings)

    # #847 G1: resolved and verified in main(), before any store was built.
    # Passed only when given, so a load without --glossary-file makes exactly
    # today's call.
    glossary = getattr(args, "glossary_attach", None)
    extra = {"glossary": glossary} if glossary is not None else {}

    async def _one(i: int, path: str) -> None:
        async with sem:
            r = await run_load_file(pipeline, path, file_id=path, tenant=args.tenant, **extra)
        receipts[i] = r
        print(f"[{path}] status={r.status} chunks={r.n_chunks}"
              + (f"  ERROR: {r.error}" if r.error else ""), flush=True)

    # Refresh off for the duration, restored in `finally` even on failure — and an
    # explicit refresh before we return, so the count-based verification the driver
    # runs immediately after does not read a stale index (#323). SIGTERM too
    # (#341): see parked_refresh.
    async with parked_refresh(pipeline.text_index, args.bulk_refresh):
        # return_exceptions + re-raise, for the same reason index_chunks does it:
        # a bare gather propagates the first failure while the other files keep
        # loading unsupervised. run_load_file already converts per-file errors into
        # FAILED receipts, so this should be unreachable — but "should be" is what
        # the sequential version looked like too, and an unreachable guard is
        # cheaper than a load that keeps writing after it reported failure.
        outcomes = await asyncio.gather(
            *(_one(i, p) for i, p in enumerate(args.embeddings)),
            return_exceptions=True,
        )
        for o in outcomes:
            if isinstance(o, BaseException):
                raise o
    summary = merge_summary(receipts)
    # #849: the cap this load applied, recorded whether or not it bit.
    summary["chunk_cap"] = cap_record
    _record_provenance(args, summary)
    if glossary is not None:
        # #847 G1: which file every chunk's glossary field was rendered from.
        summary["glossary_file"] = glossary.provenance
    with open(args.out, "w", encoding="utf-8") as fh:
        json.dump(summary, fh, indent=2, sort_keys=True)
    print(f"loaded {summary['n_chunks']} chunk(s) from {summary['n_shards']} file(s); "
          f"failed={summary['n_shards_failed']} → {args.out}", flush=True)
    # Arm ADR-0002's build-spec guard for this store. Without a manifest,
    # check_ingest_build_spec early-returns forever and a later API ingest with a
    # different chunker interleaves silently — the failure #263 is about.
    manifest_dir = args.manifest_dir or os.getenv("COLLECTION_MANIFEST_DIR", "")
    if target is not None and manifest_dir and not summary["n_shards_failed"]:
        spec_hash = target.write_manifest(
            manifest_dir,
            corpus=f"{summary['n_shards']} embedding file(s)",
            chunk_count=summary["n_chunks"],
            limits={"chunk_cap": cap_record},
            # #847 G1: the hash-excluded enrichment record (ADR-0011) names
            # the glossary file; absent without --glossary-file, as before.
            **({"enrichment": {"symbol_glossary": {"source": "glossary_file",
                                                   **glossary.provenance}}}
               if glossary is not None else {}),
        )
        print(f"wrote provenance manifest ({spec_hash}) to {manifest_dir}", flush=True)
    if args.fail_on_error and summary["n_shards_failed"]:
        return 1
    return 0


def parse_args(argv=None):
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("embeddings", nargs="*", help="one or more JSONL embedding files "
                   "(omit with --replay)")
    p.add_argument("--replay", nargs="+", metavar="VERSION_DIR", default=[],
                   help="RESTORE mode (#358): replay these ragstack-archive/1 version "
                        "directories IN ORDER instead of loading embedding files. Every "
                        "directory is verified (sha256s, geometry, spec_hash) before any "
                        "write; a failure exits 3 with an ArchiveCorrupt:/SpecMismatch: "
                        "line and nothing written. Chunk versions replace their documents, "
                        "tombstone versions delete by doc id")
    p.add_argument("--spec-hash", default="",
                   help="with --replay: the registry row's build-spec hash every manifest "
                        "must match (default: the resolved entry's own hash)")
    p.add_argument("--replay-batch", type=int, default=REPLAY_BATCH,
                   help=f"with --replay: chunks per upsert batch (default {REPLAY_BATCH})")
    p.add_argument("--out", default="load-summary.json", help="output summary path")
    p.add_argument("--tenant", default=None,
                   help="override tenant (default: each file's header tenant)")
    p.add_argument("--max-chunks", type=int, default=0,
                   help="per-collection chunk cap (#291, #849): refuse this load, whole, "
                        "when the collection's live chunk count plus the files' chunks "
                        "would exceed N (one count, before any write; exit 1). 0 (default) "
                        "= off. The registry entry's explicit max_chunks override wins "
                        "(0 = exempt). Nothing is derived from this worker's settings: the "
                        "submitter (the API, or the operator) decides the cap")
    p.add_argument("--fail-on-error", action="store_true",
                   help="exit non-zero if any file failed to load")
    p.add_argument("--backpressure", action="store_true",
                   help="hold each upsert until the Qdrant collection is green (#141). "
                        "OFF by default: the capped-Qdrant A/B benchmark showed it adds "
                        "latency without preventing drops below crash-scale (millions of "
                        "vectors + deferred indexing). Enable for a very large corpus on a "
                        "capped Qdrant")
    p.add_argument("--backpressure-poll", type=float, default=2.0,
                   help="seconds between health polls while holding (default 2.0)")
    p.add_argument("--backpressure-max-wait", type=float, default=None,
                   help="give up (error) if not green after this many seconds; "
                        "default None = wait indefinitely")
    p.add_argument("--vector-backend", choices=["qdrant", "memory"], default="qdrant")
    p.add_argument("--collection", default=None,
                   help="DEPRECATED — the PHYSICAL store name. Accepted only when "
                        "a registry entry already claims it; prefer --collection-id")
    p.add_argument("--qdrant-url", default="",
                   help="Qdrant instance to WRITE to. NO default (#636): the "
                        "conventional localhost:6333 is the PRODUCTION instance on "
                        "the deployment host, and this is a write path. Required "
                        "with --vector-backend qdrant unless the collection is "
                        "routed (QDRANT_COLLECTION_ROUTES) or QDRANT_URL is "
                        "explicitly configured; a route always wins")
    p.add_argument("--qdrant-timeout", type=int, default=120)
    p.add_argument("--upsert-batch-size", type=int, default=256,
                   help="points per Qdrant upsert request (bounds payload size)")
    p.add_argument("--upsert-max-bytes", type=int, default=UPSERT_MAX_BYTES_DEFAULT,
                   help="estimated-bytes cap per Qdrant upsert request (#177); a "
                        "batch closes early rather than exceed it, so a few "
                        "metadata-heavy chunks cannot push a request over Qdrant's "
                        "max_request_size_mb (32 MiB default). Default 28 MiB")
    p.add_argument("--upsert-concurrency", type=int, default=4,
                   help="concurrent upsert batches (pipelines the load; default 4). "
                        "1 = serial, safest under a capped/optimizing collection")
    p.add_argument("--delete-concurrency", type=int, default=8,
                   help="concurrent delete-prior operations (default 8)")
    p.add_argument("--no-delete-prior", action="store_true",
                   help="skip the per-doc_id delete before upserting. ONLY safe when "
                        "the chunk ids cannot have moved since the last load of these "
                        "documents — i.e. a replay from UNCHANGED embedding files, "
                        "where ids are read from the file rather than recomputed. "
                        "Saves ~550k round-trips per 64-shard batch. If any document "
                        "here was ever ingested with different chunk boundaries, its "
                        "old chunks survive as orphans: do not use it to 'speed up' a "
                        "load whose inputs were re-extracted or re-chunked")
    p.add_argument("--bulk-refresh", action="store_true",
                   help="stop forcing a synchronous text-index refresh on every "
                        "write, and park the periodic refresh interval too. Measured "
                        "mid-build on an 11.9M-doc index: 1,355 refreshes in 90s "
                        "(~15/s, one per bulk and per delete) burning 89.1s of that "
                        "90s window, against 1.5s deleting and 0.0s indexing — "
                        "refresh was ~99%% of the text leg's wall clock. The loader "
                        "forces one explicit refresh before returning, so a count "
                        "check straight after the load is still accurate. Do not use "
                        "it if something must search the index DURING the load")
    p.add_argument("--file-concurrency", type=int, default=1,
                   help="embedding files loaded concurrently (default 1 = serial, the "
                        "previous behaviour). Files hold disjoint documents and ids "
                        "are deterministic, so concurrency cannot race or duplicate. "
                        "COSTS MEMORY: each in-flight file is read fully into RAM — "
                        "measured ~6 GB resident for a 1.3 GB file (~4.6x expansion, "
                        "float lists dominate), so N files is ~6N GB. Size this "
                        "against free memory, NOT against store headroom; overshoot "
                        "evicts the page cache the stores read through. It also "
                        "MULTIPLIES the other knobs: the delete semaphore is "
                        "per-call, so N files means N x --delete-concurrency "
                        "concurrent deletes and N x --upsert-concurrency upserts")
    p.add_argument("--text-backend", choices=["elasticsearch", "memory"], default="elasticsearch")
    p.add_argument("--es-url", default="",
                   help="Elasticsearch cluster to WRITE to. NO default — see "
                        "--qdrant-url (#636). Required with --text-backend "
                        "elasticsearch unless the index is routed "
                        "(ES_COLLECTION_ROUTES) or ELASTICSEARCH_URL is explicitly "
                        "configured")
    p.add_argument("--es-index", default=None)
    p.add_argument("--manifest-dir", default="",
                   help="write a provenance manifest here (defaults to "
                        "$COLLECTION_MANIFEST_DIR). Arms ADR-0002's build-spec "
                        "guard for this store; skipped if neither is set")
    p.add_argument("--glossary-file", default=None,
                   help="#847: render every chunk's symbol_glossary field and "
                        "metadata.symbol_glossary_version from this glossary.jsonl "
                        "(scripts/glossary_file.py) instead of what the embedding files "
                        "carry. Before any write, each document is reassembled from its "
                        "chunks and its text_sha256 checked against the file; a mismatch "
                        "or a document with no row refuses the whole load (exit 2)")
    p.add_argument("--glossary-allow-unverifiable", action="store_true",
                   help="with --glossary-file: render documents whose chunks do not "
                        "reassemble their full text (a gap or a length mismatch, e.g. "
                        "--boilerplate drop), whose text_sha256 therefore cannot be "
                        "checked. A complete reassembly that mismatches is refused regardless")
    ingest_target.add_arguments(p)
    add_provenance_arguments(p)
    return p.parse_args(argv)


def _refuse(message: str) -> None:
    """Exit 2 with an operator-facing line — ``resolve_or_exit``'s shape."""
    print(f"error: {message}", file=sys.stderr, flush=True)
    raise SystemExit(2)


def _refuse_header_mismatch(args, target) -> None:
    """Exit 2 if any embedding file's header ``chunking`` object contradicts the
    registry entry (#828 PR 3): a different ``collection_id``, or an applied
    method/size/overlap/size unit the entry contradicts, or (#828 PR 4)
    document-structure markers other than the entry's. Every file is checked
    before any write. A header with no ``chunking`` object (an older embed
    image) loads as before into an unmarked entry and is refused by a marked
    one. ``--replay`` reads
    archive versions, not embedding files, so there is nothing to check."""
    for f in args.embeddings:
        try:
            ingest_target.check_header_chunking(read_header(f), target, path=f)
        except ingest_target.TargetError as e:
            _refuse(str(e))


def _documents_in(paths) -> list[Reassembled]:
    """Every document of the embedding files, reassembled from its chunks
    (``content`` + ``start_char``/``end_char``) — the text the chunks were cut
    from, as far as the chunks can tell (see ``reassembly.reassemble``). Reads
    line by line and keeps only the text fields, never the vectors. A document
    split across files (the embed stage never does that) is reassembled from
    all of its chunks."""
    by_doc: dict[str, list[dict]] = {}
    for path in paths:
        read_header(path)
        with open(path, encoding="utf-8") as fh:
            for lineno, line in enumerate(fh, start=1):
                if lineno == 1 or not line.strip():
                    continue
                try:
                    rec = json.loads(line)
                except json.JSONDecodeError as e:
                    raise EmbeddingFileError(f"{path}:{lineno}: bad chunk: {e}") from e
                by_doc.setdefault(str(rec.get("doc_id", "")), []).append(
                    {k: rec.get(k) for k in ("content", "start_char", "end_char")})
    return [reassemble(doc_id, rows) for doc_id, rows in sorted(by_doc.items())]


def _resolve_glossary_file(args) -> GlossaryAttach:
    """#847 G1: read the glossary file strictly and verify EVERY document of
    EVERY embedding file against it — before any store is created or written.
    Exit 2 on an unreadable file, a ``text_sha256`` mismatch, a document with no
    row, or (without the override) a document whose text cannot be verified."""
    try:
        # Validate the whole file first, keeping no row, so a malformed file
        # fails before any embedding file is parsed; then read it again keeping
        # only this load's documents. Every load validates the whole file
        # (twice) — the cost of one file per collection version, shard-wise.
        read_glossary_file(args.glossary_file, doc_ids=())
        docs = _documents_in(args.embeddings)
        gfile = read_glossary_file(args.glossary_file, doc_ids=[d.doc_id for d in docs])
    except (GlossaryFileError, EmbeddingFileError, OSError) as e:
        _refuse(f"--glossary-file: {e}")
    res = resolve_documents(gfile, docs, allow_unverifiable=args.glossary_allow_unverifiable)
    if res.problems:
        _refuse(res.refusal(repr(args.glossary_file)))
    if res.unverified:
        print(f"glossary file: {len(res.unverified)} document(s) rendered UNVERIFIED "
              f"(--glossary-allow-unverifiable), e.g. {res.unverified[:5]}",
              file=sys.stderr, flush=True)
    c = res.counts()
    print(f"glossary file {args.glossary_file}: {c['verified']} document(s) verified exactly, "
          f"{c['verified_ws']} by the masked identity, {c['unverified']} unverified; "
          "rendering from the file", flush=True)
    return GlossaryAttach(res.glossaries, gfile.config, file_provenance(gfile, res))


def main(argv=None, *, settings=None) -> int:
    args = parse_args(argv)
    if bool(args.replay) == bool(args.embeddings):
        raise SystemExit("give either embedding files or --replay VERSION_DIR..., not both/neither")
    if args.glossary_file and args.replay:
        _refuse("--glossary-file applies to embedding files; --replay restores archived "
                "chunks as they were recorded")
    if args.glossary_allow_unverifiable and not args.glossary_file:
        _refuse("--glossary-allow-unverifiable needs --glossary-file")
    if args.replay and args.replay_batch < 1:
        raise SystemExit("--replay-batch must be >= 1")
    if args.embeddings:
        # #852: the summary's merge_summary refuses a repeated shard id (each
        # file's id is its path); refuse it HERE, before any store is touched,
        # rather than after the same file was loaded twice.
        try:
            check_distinct_receipt_paths(list(args.embeddings), what="embedding files")
        except DuplicateReceiptError as e:
            _refuse(str(e))
    if args.vector_backend == "qdrant":
        # Resolve the registry entry before any store is created or written (#263).
        target = ingest_target.resolve_or_exit(args, settings=settings)
        # Then decide WHERE, with no guessing (#636): a route, the flag, or an
        # explicitly configured QDRANT_URL / ELASTICSEARCH_URL — never the code
        # default, which is localhost and therefore production on this host.
        try:
            ingest_target.require_store_urls(
                target, qdrant_url=args.qdrant_url, es_url=args.es_url,
                settings=settings, text=args.text_backend == "elasticsearch",
            )
        except ingest_target.TargetError as e:
            _refuse(str(e))
        # #828 PR 3: the embed step's header says which entry it resolved and
        # what chunking it applied; refuse a file that contradicts this entry
        # before any store is created or written.
        _refuse_header_mismatch(args, target)
    else:
        # The in-memory backend owns no physical store and has nothing to
        # register or connect to, so it needs no URL. It still needs a
        # collection: "no collection" is refused on every path (#636).
        if not (args.collection_id or args.collection):
            _refuse("--collection-id is required, on --vector-backend memory too: "
                    "a load that names no collection is refused rather than guessed "
                    "(#636).")
        target = None
        if args.embeddings:
            # Nothing resolved, so nothing to check the headers against; the
            # memory backend owns no physical store, so nothing durable can be
            # forked by a mismatched file.
            print("header chunking check skipped: --vector-backend memory resolves "
                  "no registry entry (#828)", file=sys.stderr, flush=True)
    if args.glossary_file and target is not None:
        # #828 PR 4 review: the file is built over the RAW text and a
        # text_render collection's chunks are the rendered text — refuse the
        # combination before anything is read or written.
        try:
            markers = structure_from_params(target.spec.chunk_method,
                                            target.spec.chunk_params, unapplied=())
        except ValueError as e:
            _refuse(f"collection {target.collection_id!r} {e}")
        refusal = text_render_glossary_refusal(markers)
        if refusal is not None:
            _refuse(f"--glossary-file: {refusal}")
    if args.glossary_file:
        # #847 G1: every document verified against the file before amain
        # builds (ensure_collection) or writes any store.
        args.glossary_attach = _resolve_glossary_file(args)
    try:
        return asyncio.run(amain(args, target))
    except Terminated as e:
        print(str(e), file=sys.stderr, flush=True)
        return EXIT_SIGTERM


if __name__ == "__main__":
    sys.exit(main())
