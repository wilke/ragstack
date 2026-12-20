#!/usr/bin/env python
"""Per-shard **embed** tool for the decoupled bulk pipeline (ADR-0001 offline
plane, #141). Embeds ONE shard (a JSONL file of document records) → a JSONL
**embedding file** (vectors + metadata + deterministic ids). The workflow
scatters this over the shards; the separate load stage
(``scripts/load_embeddings.py``) reads the embedding files and upserts to
Qdrant/ES with backpressure. Splitting embed from load keeps the GPU fleet from
ever being blocked by a busy/capped Qdrant — the point of #141.

**No store contact.** This tool reuses ``IngestionPipeline.embed_source`` (load →
chunk → embed → link), which never touches the vector/text stores, so it needs
**only the embedding fleet + tokenizer** — no Qdrant, no Elasticsearch. The
pipeline's ``vector_store``/``text_index`` are in-memory placeholders that are
never called. Stateless + idempotent: the engine owns scatter/retry/resume, and a
re-run overwrites the embedding file in place.

Usage::

    python scripts/embed_shard.py shard.s0.jsonl --tenant public \
        --embedding-api openai --embedding-model Salesforce/SFR-Embedding-Mistral \
        --embedding-url http://localhost:9001 --chunk-method fixed_token \
        --chunk-size 256 --chunk-overlap 32 --out shard.s0.emb.jsonl \
        --receipt receipt.json

**Registry resolution** (#828 PR 3). With ``--collection-id`` (and, as on the
load step, ``--registry`` for a named registry) the tool resolves the registry
entry the load step will write into, exactly as ``ingest_shard.py`` does, and
checks ``--chunk-method``/``--chunk-size``/``--chunk-overlap``/
``--embedding-model`` against it: a contradicting flag exits 2 before anything
is embedded. ``size_unit`` then comes from the entry (``sentence``/``words``
only; a contradicting ``--chunk-size-unit`` exits 2). Resolution reads the
registry only — no store is contacted — and ``--create-via-api`` is refused,
since an embed step must not mint a collection. Without ``--collection-id`` the
tool behaves as before. ``--collection-id`` defaults from
``RAGSTACK_COLLECTION_ID`` (the shared ``ingest_target.add_arguments``
behaviour), so setting that variable on a worker turns resolution on; nothing
sets it today. ``--registry`` without ``--collection-id`` is refused. Either way the embedding-file header carries a
``chunking`` object: the resolved ``collection_id`` (only when resolved) and the
method/size/overlap/size unit as applied, which ``load_embeddings.py`` checks
against the entry before any write.

**Structure markers** (#828 PR 4). A resolved entry's document-structure
markers (``chunk_params.text_render`` …) are read through
``chunker_config.structure_from_params``, the reader every path uses, and
applied (``text_render``: ``.md`` records are rendered to plain text before
chunking); the header's ``chunking`` object and the receipt record them as
applied. There is no marker flag; unresolved, there is no marker.
"""
from __future__ import annotations

import argparse
import asyncio
import os
import sys

import httpx

from ragstack.embed_pool import make_embedder_auto
from ragstack.ingestion.boilerplate import filter_from_mode
from ragstack.ingestion.chunker_config import (
    CHUNK_SIZE_UNIT_CHOICES,
    CHUNK_SIZE_UNIT_HELP,
    NO_STRUCTURE_MARKERS,
    StructureMarkers,
    build_chunker,
    needs_embed_fn,
    semantic_cap_from_params,
    size_unit_from_params,
    structure_from_params,
)
from ragstack.ingestion.chunkers import sentence_tolerance_provenance
from ragstack.ingestion.doi_metadata import add_doi_enrichment_args, enricher_from_args
from ragstack.ingestion.embed_shard import run_embed_shard
from ragstack.ingestion.loaders import JsonlLoader
from ragstack.ingestion.pipeline import IngestionPipeline
from ragstack.ingestion.receipts import COMPLETED
from ragstack.ingestion.structure import (
    merge_enrichment,
    require_structure_backends_or_exit,
    structure_metadata_enabled,
)
from ragstack.ingestion.symbol_glossary import attacher_from_mode
from ragstack.ops import ingest_target
from ragstack.provenance import add_provenance_arguments, provenance_from_args
from ragstack.stores.memory import InMemoryTextIndex, InMemoryVectorStore


def _size_unit(args, spec=None) -> str:
    """What ``chunk_size`` counts. Resolved (a registry ``spec``): from the entry,
    as ``ingest_shard._size_unit`` reads it — method-conditional, only
    ``sentence``/``words`` read it, none recorded means ``chars``; ``main`` has
    already refused a ``--chunk-size-unit`` that contradicts it. Unresolved: the
    flag, as before #828 PR 3."""
    if spec is None:
        return getattr(args, "chunk_size_unit", "chars")
    try:
        return size_unit_from_params(args.chunk_method, getattr(spec, "chunk_params", None))
    except ValueError as e:
        raise SystemExit(f"collection {e}") from None


def _structure_markers(args, spec=None) -> StructureMarkers:
    """The document-structure markers (#828 §7), **from the resolved registry
    entry** through :func:`~ragstack.ingestion.chunker_config.structure_from_params`
    — the reader ``ingest_shard.py``, ``ingest_jsonl.py`` and the API use. There
    is no marker flag, so nothing on the command line can contradict them.
    Unresolved (no ``--collection-id``): no marker, as before #828 PR 4. An
    unknown value, or a marker this build cannot apply, exits 2."""
    if spec is None:
        return NO_STRUCTURE_MARKERS
    try:
        return structure_from_params(args.chunk_method, getattr(spec, "chunk_params", None))
    except ValueError as e:
        print(f"error: collection {getattr(spec, 'id', '')!r} {e}", file=sys.stderr, flush=True)
        raise SystemExit(2) from None


def _build_chunker(args, spec=None):
    # A LOCAL refusal, on purpose (#609). ingest_shard.py now builds the breakpoint
    # embed bridge and can chunk semantically; THIS tool does not build one, so the
    # semantic methods have nothing to call here whatever a deployment's
    # INGEST_WORKER_UNSUPPORTED_METHODS says. Sharing that setting would mean
    # flipping it for ingest_shard silently turned this tool's clear message into
    # make_chunker's "requires an embed_fn" mid-shard.
    #
    # Reached by embed-bulk.cwl / pdf-ingest.cwl / jats-ingest.cwl — operator
    # workflows, not the API's ingest path. Wiring a bridge here is a separate
    # decision; until then the refusal names where semantic DOES work.
    if needs_embed_fn(args.chunk_method):
        raise SystemExit(
            f"--chunk-method {args.chunk_method} needs a breakpoint embedding bridge, "
            "which embed_shard does not build; use fixed/fixed_token/sentence/words "
            "here, or ingest_shard.py / ingest_jsonl.py for the semantic methods."
        )
    chunker, _counter, _max_tokens = build_chunker(
        args.chunk_method,
        chunk_size=args.chunk_size,
        chunk_overlap=args.chunk_overlap,
        model=args.embedding_model,
        token_backend=args.chunk_token_counter,
        max_tokens=args.chunk_max_tokens,
        base_url=args.embedding_url[0] if args.embedding_url else None,
        api_key=args.embedding_api_key or os.getenv("OPENAI_API_KEY"),
        size_unit=_size_unit(args, spec),
        # #828 PR 7: section cuts, and on `sentence` the #831 tolerance under
        # them, from the resolved entry through the readers every path uses.
        # Unresolved: neither (no marker), as before.
        **_structure_cut_kwargs(args, spec),
    )
    return chunker


def _structure_cut_kwargs(args, spec=None) -> dict:
    """``structure_cuts`` (and, on ``sentence``, ``size_tolerance`` /
    ``min_piece``) for :func:`build_chunker`, from the resolved entry; ``{}``
    for an entry without the marker, so the chunker is built as before."""
    cuts = _structure_markers(args, spec).structure_cuts
    if spec is None or cuts is None:
        return {}
    try:
        tol = semantic_cap_from_params(args.chunk_method, getattr(spec, "chunk_params", None),
                                       recorded_size=getattr(spec, "chunk_size", None))
    except ValueError as e:
        raise SystemExit(f"collection {e}") from None
    return {"structure_cuts": cuts, **tol}


def _applied_chunking(args, chunker, target=None,
                      markers: StructureMarkers = NO_STRUCTURE_MARKERS) -> dict:
    """The header's ``chunking`` object (#828 PR 3): the ``collection_id``
    resolved (only when one was), and the method, size, overlap and size unit
    as APPLIED — size, overlap and unit read off the built chunker, so a key a
    method does not apply (``size_unit`` on ``fixed``/``fixed_token``) is absent
    rather than echoed from a flag the chunker ignored. From #828 PR 4 also the
    document-structure markers as applied (``text_render`` …), each key absent
    when not applied; ``load_embeddings.py`` refuses a file whose markers differ
    from the entry's."""
    out: dict = {}
    if target is not None:
        out["collection_id"] = target.collection_id
        # #1061: the role fields applied to every passage (absent = none);
        # load_embeddings.py refuses a file whose fields differ from the entry's.
        out.update(target.applied_role_fields())
    out["method"] = args.chunk_method
    out["chunk_size"] = chunker.chunk_size
    out["chunk_overlap"] = chunker.chunk_overlap
    unit = getattr(chunker, "size_unit", None)
    if unit is not None:
        out["size_unit"] = unit
    if getattr(chunker, "size_tolerance", None) is not None and not needs_embed_fn(
            args.chunk_method):
        # #828 PR 7: `sentence` under structure_cuts with the #831 tolerance,
        # as applied (informative; the marker comparison is the load check).
        out["size_tolerance"] = chunker.size_tolerance
        out["min_piece"] = chunker.min_piece_tokens
    out.update(markers.applied())
    return out


def _build_pipeline(args, http: httpx.AsyncClient, spec=None) -> IngestionPipeline:
    chunker = _build_chunker(args, spec)  # fail fast on a bad chunk config, before any I/O
    markers = _structure_markers(args, spec)
    if markers:
        # What this worker applies (#828 §7), as ingest_shard prints it; the
        # header's and the receipt's `chunking` objects carry the same keys.
        print("[chunker] structure markers: " + " ".join(
            f"{k}={v}" for k, v in markers.applied().items()), file=sys.stderr)
    # None -> scale with the fleet: 8 in-flight PER endpoint. A fixed total
    # silently caps a wider fleet at a narrower fleet's throughput.
    concurrency = args.embedding_max_concurrency or 8 * max(len(args.embedding_url), 1)
    embedder = make_embedder_auto(
        api=args.embedding_api, http=http, base_urls=args.embedding_url,
        model=args.embedding_model,
        api_key=args.embedding_api_key or os.getenv("OPENAI_API_KEY"),
        max_concurrency=concurrency,
    )
    # The loader is REAL (embed_source loads through it); only the stores are
    # placeholders — embed_source never touches them.
    loader = JsonlLoader(passthrough_keys=_passthrough_keys(args))
    return IngestionPipeline(loader=loader, chunker=chunker, embedder=embedder,
                             vector_store=InMemoryVectorStore(), text_index=InMemoryTextIndex(),
                             # #596. This is the embed half of the decoupled
                             # plane (cwl/pdf-ingest.cwl), and enrichment runs
                             # between load and chunk, so it has to happen HERE:
                             # the load stage downstream only sees chunks that
                             # already carry their metadata. None when
                             # --doi-enrichment is off.
                             doi_enricher=enricher_from_args(args, http),
                             boilerplate_filter=filter_from_mode(
                                 args.boilerplate, args.boilerplate_config),
                             # #754. Default rules since #783 (None when
                             # --symbol-glossary off). The glossary is its own
                             # BM25 field: content, the embedded text and the
                             # chunk ids are unchanged either way.
                             glossary_attacher=attacher_from_mode(
                                 args.symbol_glossary, args.symbol_glossary_config,
                                 args.symbol_glossary_cache),
                             # #828: section/role/block metadata on the chunks of
                             # documents whose record carries a `structure` key.
                             # Payload only (not collection identity). getattr:
                             # hand-built Namespaces in tests predate the flag.
                             structure_metadata=structure_metadata_enabled(
                                 getattr(args, "structure_metadata", "off")),
                             # #828 §7: the resolved entry's markers (none when
                             # unresolved); text_render is applied at ingest.
                             structure_markers=markers)


def _passthrough_keys(args) -> list[str]:
    """The record-metadata keys to carry through the loader verbatim.

    The fixed EnrichedDoc schema has no slot for corpus-specific keys (JATS/PMC:
    ``content_type``, ``pmcid``, ``licence``, ``section_title``, …), and the
    loader drops what it has no slot for. The allow-list is a property of the
    CORPUS, so it arrives as a flag per run rather than server config. getattr
    default: hand-built Namespaces (tests) predate the flag."""
    raw = getattr(args, "metadata_passthrough", "") or ""
    return [k.strip() for k in raw.split(",") if k.strip()]


def _derive_group_size(args) -> int:
    """Docs per embed() call, sized so the POOL has something to distribute (#334).

    One group is one ``embed()`` call, and the pool spreads a call across at most
    ``ceil(chunks / request_batch)`` endpoints — so the group, not the permit
    count, is the fan-out ceiling. The old fixed 64 docs yielded ~1.5
    sub-requests on the production corpus (~3 chunks/doc, 128-chunk batches) and
    a six-GPU fleet measurably ran on ~1.3 GPUs.

    128 docs per endpoint ≈ 384 chunks ≈ 3 sub-requests per endpoint at 3
    chunks/doc — fleet fully engaged with in-flight depth to spare, while a
    single-endpoint run keeps a memory profile close to the old behaviour.
    Corpora with fewer chunks/doc under-fan rather than over-allocate, which is
    the safe direction; --embed-group-size overrides either way.
    """
    return 128 * max(1, len(args.embedding_url))


async def amain(args, target=None) -> int:
    timeout = httpx.Timeout(300.0, connect=30.0)
    limits = httpx.Limits(max_connections=64, max_keepalive_connections=32)
    async with httpx.AsyncClient(timeout=timeout, limits=limits) as http:
        pipeline = _build_pipeline(args, http,
                                   spec=target.spec if target is not None else None)
        if target is not None:
            # #1061: the resolved entry's passage prefix / output dimension,
            # from the registry entry (unchanged for an entry that sets
            # neither); the header records them as applied (_applied_chunking).
            pipeline.embedder = target.role_embedder(pipeline.embedder)
        shard_id = args.shard_id or os.path.basename(args.shard)
        group = args.embed_group_size or _derive_group_size(args)
        # ADR-0010 decision 8, #821: which workflow and which tools image
        # embedded this shard — on the receipt AND in the embedding file's
        # header, which is how the record reaches the load step's summary.
        # Never all-null: segmenter_version is always known, and inside an
        # image the RELEASE fields are too, even with no flags seeded.
        provenance = provenance_from_args(args)
        receipt = await run_embed_shard(pipeline, args.shard, args.tenant, shard_id,
                                        args.out, group_size=group,
                                        chunking=_applied_chunking(
                                            args, pipeline.chunker, target,
                                            pipeline.structure_markers),
                                        provenance=provenance)
    # #754, ADR-0011: what the step DID on this shard (None if off or never
    # applied; a degraded run is recorded with applied_batches: 0).
    receipt.enrichment = merge_enrichment(pipeline.glossary_provenance(),
                                          pipeline.structure_provenance())
    # #828 §7: the markers as applied, as ingest_shard's receipt records them
    # (None when none, so an unmarked receipt is unchanged).
    receipt.chunking = {**(sentence_tolerance_provenance(pipeline.chunker) or {}),
                        **pipeline.structure_markers.applied()} or None
    receipt.write(args.receipt)
    if pipeline.text_render_failures():
        print(f"[{args.shard_id or os.path.basename(args.shard)}] text_render failed on "
              f"{pipeline.text_render_failures()} document(s): left out, not embedded raw",
              file=sys.stderr, flush=True)
    print(f"[{shard_id}] status={receipt.status} docs={receipt.n_docs} "
          f"chunks={receipt.n_chunks} → {args.out}"
          + (f"  ERROR: {receipt.error}" if receipt.error else ""), flush=True)
    # The allow-list is a per-corpus argument and forgetting an entry is
    # otherwise invisible: the chunks simply lack the field, and nobody finds
    # out until a filter under-returns against a store nobody can re-stamp
    # without a full re-ingest. Say which keys this shard threw away.
    dropped = getattr(pipeline.loader, "dropped", None)
    if dropped:
        print(f"[{shard_id}] dropped record metadata — {dropped.summary()}", flush=True)
    return 0 if receipt.status == COMPLETED else 1


def parse_args(argv=None):
    p = argparse.ArgumentParser(description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("shard", help="one JSONL shard file to embed")
    p.add_argument("--out", default="embeddings.jsonl", help="output embedding file path")
    p.add_argument("--receipt", default="receipt.json", help="output receipt path")
    p.add_argument("--shard-id", default=None, help="receipt shard id (default: basename)")
    p.add_argument("--tenant", default="public")
    # Same three modes as ingest_jsonl.py; "flag" only stamps metadata, so the
    # offline plane matches the online API's default instead of silently
    # producing chunks the API path would have tagged.
    p.add_argument("--boilerplate", choices=["off", "flag", "drop"], default="flag",
                   help="chunk-level boilerplate handling (see ingest_jsonl.py)")
    p.add_argument("--boilerplate-config", default="",
                   help="JSON object overriding BoilerplateConfig thresholds")
    # #754 per-document symbol glossary: a separate BM25 field, never embedded.
    # Default RULES since #783 (it was off for the first tools-image release).
    # The CWL passes its `symbol_glossary` input here (default rules), and the
    # API seeds that input from SYMBOL_GLOSSARY_EXTRACTION, so both paths agree.
    p.add_argument("--symbol-glossary", choices=["off", "rules"], default="rules",
                   help="per-document symbol glossary (rules, preferring a cached LLM glossary)")
    # #828: document-structure metadata. Default off; the CWL passes its
    # `structure_metadata` input here (the API seeds it from STRUCTURE_METADATA
    # only for a stamped workflow that declares it — an older image has no flag).
    p.add_argument("--structure-metadata", choices=["off", "on"], default="off",
                   help="stamp section/role/block metadata on chunks of structured "
                        "records (#828; payload only, not collection identity)")
    p.add_argument("--symbol-glossary-config", default="",
                   help="JSON object overriding GlossaryConfig")
    p.add_argument("--symbol-glossary-cache", default="",
                   help="offline LLM glossary cache (scripts/symbol_glossary_llm.py), read-only")
    p.add_argument("--chunk-method", default="fixed_token")
    p.add_argument("--chunk-size", type=int, default=256)
    p.add_argument("--chunk-overlap", type=int, default=32)
    p.add_argument("--chunk-size-unit", choices=CHUNK_SIZE_UNIT_CHOICES,
                   default="chars", help=CHUNK_SIZE_UNIT_HELP)
    p.add_argument("--chunk-token-counter", choices=["hf", "endpoint", "estimate"],
                   default="hf", help="token counter backend (fixed_token forces hf)")
    p.add_argument("--chunk-max-tokens", type=int, default=None,
                   help="per-chunk token budget (model window); default auto-detect")
    p.add_argument("--embedding-api", choices=["sidecar", "openai"], default="openai")
    p.add_argument("--embedding-url", nargs="+", default=["http://localhost:9001"])
    p.add_argument("--embedding-model", default="Salesforce/SFR-Embedding-Mistral")
    p.add_argument("--embedding-api-key", default=None)
    p.add_argument("--embedding-max-concurrency", type=int, default=None,
                   help="TOTAL in-flight embedding requests across all endpoints. "
                        "Default: 8 PER endpoint (8 x len(--embedding-url)). The old "
                        "fixed default of 8 total meant adding endpoints changed "
                        "nothing — measured on the OA pilot: 6 endpoints ran at the "
                        "2-endpoint rate (~55 chunks/s) because 8 in-flight spread "
                        "1.3 deep per endpoint.")
    p.add_argument("--embed-group-size", type=int, default=0,
                   help="documents per embed() call (0 = derive: 128 x number of "
                        "endpoints). This bounds BOTH peak memory and the pool's "
                        "fan-out: a group's chunks split into ceil(chunks/128) "
                        "sub-requests, and only that many endpoints can be busy at "
                        "once. The old fixed 64 ran a 6-GPU fleet on ~1.3 GPUs")
    p.add_argument("--metadata-passthrough", default="",
                   help="comma-separated record-metadata keys to carry onto chunks "
                        "verbatim (enriched fields always win on collision). For a "
                        "JATS/PMC shard: content_type,pmcid,pmid,journal,publisher,"
                        "licence,section_title,sha256,source_url,graphic")
    add_doi_enrichment_args(p)
    ingest_target.add_arguments(p)
    add_provenance_arguments(p)
    return p.parse_args(argv)


def _resolve_target(args):
    """The registry entry to embed for (#828 PR 3), or ``None`` without
    ``--collection-id`` — the behaviour before this PR.

    The same build-spec check ``ingest_shard.py`` passes (method, size, overlap,
    model), then the ``--chunk-size-unit`` rule ``ingest_jsonl.py`` applies —
    each a refusal (exit 2) before anything is embedded. No store is contacted:
    resolution reads the registry, and ``require_store_urls`` is not called,
    because this tool writes to no store."""
    if getattr(args, "create_via_api", ""):
        print("error: --create-via-api is refused by embed_shard.py: an embed step "
              "must not mint a collection. Create it first (POST /v1/collections), "
              "then pass its --collection-id.", file=sys.stderr)
        raise SystemExit(2)
    if not getattr(args, "collection_id", ""):
        if getattr(args, "registry", ""):
            # A registry with nothing to resolve in it is a mis-wired step, not
            # an unresolved run: refuse rather than silently embed unresolved.
            print("error: --registry needs --collection-id: embed_shard.py resolves "
                  "a registry entry only for a named collection id.", file=sys.stderr)
            raise SystemExit(2)
        return None
    target = ingest_target.resolve_or_exit(
        args,
        model=args.embedding_model,
        chunk_method=args.chunk_method,
        chunk_size=args.chunk_size,
        chunk_overlap=args.chunk_overlap,
    )
    ingest_target.refuse_size_unit_mismatch(args, target)
    return target


def main(argv=None) -> int:
    args = parse_args(argv)
    # #828 §6: a missing [markdown] extra with --structure-metadata on is a
    # refusal at configuration (exit 2), never a shard embedded unstructured.
    require_structure_backends_or_exit(args.structure_metadata)
    target = _resolve_target(args)
    # #828 §7: a marker that needs the parser (text_render) refuses a missing
    # [markdown] extra whatever --structure-metadata says, before any embed.
    require_structure_backends_or_exit(
        args.structure_metadata,
        _structure_markers(args, target.spec if target is not None else None))
    return asyncio.run(amain(args, target))


if __name__ == "__main__":
    sys.exit(main())
