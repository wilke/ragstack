#!/usr/bin/env python
"""Ingest a JSON file of documents+chunks into Qdrant.

Reads a JSON file describing one or more documents, each with a list of
pre-extracted chunks. Sends chunk text to an embedding endpoint in batches,
upserts the resulting (vector, payload) points into Qdrant, and creates
the collection if missing.

Two embedding backends are supported via ``--embedding-api``:

- ``sidecar`` (default) — the RAGStack embedding sidecar at
  ``<url>/embed`` with ``{"texts": [...]}``.
- ``openai`` — any OpenAI-compatible endpoint at ``<url>/v1/embeddings``,
  including vLLM's pooling runner. Requires ``--embedding-model``.

Input format (JSON array, or a single object):

    [
      {
        "doc_id": "policy_2024_q1",          // required
        "source": "policies/2024_q1.pdf",    // optional, copied into payload
        "metadata": {                        // optional, merged into every
          "title": "Q1 Policy",              //   chunk's payload (this is
          "author": "Legal",                 //   the "same for every chunk"
          "tags": ["policy", "2024"]         //   doc-level metadata)
        },
        "chunks": [
          {
            "text": "...",                   // required
            "chunk_index": 0,                // optional
            "page": 1,                       // optional, any extra fields
            "start_char": 0,                 //   land in the chunk payload
            "end_char": 500                  //   alongside doc metadata
          },
          ...
        ]
      }
    ]

Per-chunk fields override doc-level fields if names collide. Chunk IDs
default to "<doc_id>:<chunk_index>"; pass an explicit ``id`` to override.

Usage:

    cd python
    pip install -e ".[vector]"
    python scripts/ingest_chunks.py path/to/chunks.json

    # stamp a tenant_id so the corpus is visible to that tenant (data isolation):
    python scripts/ingest_chunks.py path/to/chunks.json --tenant acme

    # against vLLM serving SFR-Embedding-Mistral on :9998:
    python scripts/ingest_chunks.py path/to/chunks.json \\
        --embedding-api openai \\
        --embedding-url http://localhost:9998 \\
        --embedding-model Salesforce/SFR-Embedding-Mistral

    # fan out the bulk ingest across several replicas (load-balanced + failover):
    python scripts/ingest_chunks.py path/to/chunks.json \\
        --embedding-api openai \\
        --embedding-url http://gpu0:9998 http://gpu1:9998 http://gpu2:9998 \\
        --embedding-model Salesforce/SFR-Embedding-Mistral
"""
from __future__ import annotations

import argparse
import asyncio
import json
import os
import sys
from pathlib import Path
from typing import Any

import httpx

from ragstack.embed_pool import make_pooled_embedder
from ragstack.embedders import embed_as, make_embedder
from ragstack.metadata_schema import (
    KNOWN_INT_FIELDS,
    coerce_declared,
    validate_chunks,
)
from ragstack.models import Chunk
from ragstack.ops import ingest_target
from ragstack.stores.qdrant import QdrantVectorStore


def _typed(md: dict[str, Any]) -> dict[str, Any]:
    """Apply the declared metadata types to a caller-supplied dict.

    This script copies the input JSON's metadata onto a chunk payload verbatim,
    which makes it the one tool in the repo that can write an UNFILTERABLE
    document by hand. It has already done so: the ``lucid`` tenant's live
    collection carries ``year`` as a string, ``chunk_index`` as a string and
    ``", "``-joined authors — the fingerprint of this function, not of the
    JATS/enrich path. A correct ``{"year": 2021}`` filter matches 129,248 chunks
    there on the Elasticsearch leg and **0** on the Qdrant leg.

    A declared-int field that cannot be coerced is DROPPED, not stamped: an
    absent field is honestly unmatched, where a wrong-typed one is silently
    unreachable. Nothing else is touched — this script's whole purpose is to
    carry arbitrary corpus metadata, and the type table names only the fields
    the filter grammar itself constrains."""
    out: dict[str, Any] = {}
    for k, v in md.items():
        coerced = coerce_declared(k, v)
        if coerced is not None or k not in KNOWN_INT_FIELDS:
            out[k] = coerced
    return out


def flatten(docs: list[dict[str, Any]]) -> list[Chunk]:
    """Expand the doc-level JSON into a flat list of Chunks, copying
    doc-level metadata + source onto every chunk's payload.

    Metadata passes through :func:`_typed`, so a declared-int field can never
    reach a store as a string."""
    out: list[Chunk] = []
    for d in docs:
        doc_id = d["doc_id"]
        source = d.get("source", "")
        doc_md = dict(d.get("metadata", {}))
        if source:
            doc_md.setdefault("source", source)
        for i, raw in enumerate(d.get("chunks", [])):
            if "text" not in raw:
                raise ValueError(f"chunk in doc {doc_id!r} missing 'text'")
            text = raw["text"]
            idx = raw.get("chunk_index", i)
            chunk_id = raw.get("id") or f"{doc_id}:{idx}"
            md = _typed({**doc_md, **{k: v for k, v in raw.items() if k != "text"}})
            out.append(
                Chunk(
                    id=chunk_id,
                    doc_id=doc_id,
                    content=text,
                    start_char=int(raw.get("start_char", 0)),
                    end_char=int(raw.get("end_char", 0)),
                    metadata=md,
                )
            )
    return out


async def run(args: argparse.Namespace, target: ingest_target.IngestTarget) -> None:
    raw = json.loads(args.input.read_text())
    docs = raw if isinstance(raw, list) else [raw]
    chunks = flatten(docs)
    for c in chunks:
        c.metadata["tenant_id"] = args.tenant
    # THE INGEST BOUNDARY (#603), and this tool needs it most: its metadata is
    # whatever the caller's JSON said, and the module docstring above already
    # records that it is the one tool in the repo that has written an
    # UNFILTERABLE document by hand — a live collection carries `year` and
    # `chunk_index` as strings because nothing here said what they are. Checked
    # after the tenant stamp (which the schema requires) and before the first
    # embedding call, so a bad file costs a parse rather than a GPU pass and a
    # permanent Elasticsearch mapping.
    validate_chunks(chunks, where="ingest_chunks")
    if not chunks:
        print("no chunks to ingest", file=sys.stderr)
        return
    print(
        f"loaded {len(chunks)} chunks from {len(docs)} doc(s)", file=sys.stderr
    )

    async with httpx.AsyncClient() as http:
        urls = args.embedding_url
        common = {
            "api": args.embedding_api,
            "http": http,
            "model": args.embedding_model,
            "api_key": os.getenv("OPENAI_API_KEY"),
        }
        if len(urls) > 1:
            embedder = make_pooled_embedder(
                base_urls=urls,
                max_concurrency=args.embedding_max_concurrency,
                **common,
            )
            print(
                f"embedding fan-out across {len(urls)} endpoints", file=sys.stderr
            )
        else:
            embedder = make_embedder(base_url=urls[0], **common)

        # Embed first batch so we can size the collection to the model's dim.
        head, tail = chunks[: args.batch_size], chunks[args.batch_size:]
        # #1061: the entry's passage prefix / output dimension (the embedder
        # is unchanged for an entry that sets neither).
        embedder = target.role_embedder(embedder)
        head_vecs = await embed_as(embedder, [c.content for c in head], role="passage")
        dim = len(head_vecs[0])

        # The registry entry decided the physical name and the build spec; the
        # observed embedding dim is the one thing only this run knows, so check
        # it against the entry before creating anything (#263). The STORED
        # size: the output dimension when the entry sets one, else the model's.
        target.check_vector_dim(dim)

        store = QdrantVectorStore(
            url=target.qdrant_url, collection=target.collection, vector_size=dim,
            vector_datatype=target.qdrant_vector_datatype,
            vector_datatype_explicit=target.qdrant_vector_datatype_explicit,
        )
        await store.ensure_collection()
        print(
            f"collection {target.collection_id!r} → store {target.collection!r} ready "
            f"(vector_size={dim}, api={args.embedding_api})",
            file=sys.stderr,
        )

        for c, v in zip(head, head_vecs, strict=True):
            c.embedding = v
        await store.upsert(head)
        done = len(head)
        print(f"  upserted {done}/{len(chunks)}", file=sys.stderr)

        for i in range(0, len(tail), args.batch_size):
            batch = tail[i : i + args.batch_size]
            vecs = await embed_as(embedder, [c.content for c in batch], role="passage")
            for c, v in zip(batch, vecs, strict=True):
                c.embedding = v
            await store.upsert(batch)
            done += len(batch)
            print(f"  upserted {done}/{len(chunks)}", file=sys.stderr)

    # Record verified provenance for this store, from the REGISTRY ENTRY rather
    # than from the command line — a manifest that merely echoed the flags could
    # not contradict a later ingest, which is the whole job of ADR-0002's guard.
    manifest_dir = args.manifest_dir or os.getenv("COLLECTION_MANIFEST_DIR", "")
    if manifest_dir:
        spec_hash = target.write_manifest(
            manifest_dir,
            embedding_api=args.embedding_api,
            embedding_endpoints=list(args.embedding_url),
            corpus=str(args.input),
            chunk_count=len(chunks),
        )
        print(
            f"wrote provenance manifest ({spec_hash}) to {manifest_dir}",
            file=sys.stderr,
        )

    print("done", file=sys.stderr)


def main(argv: list[str] | None = None, *, settings: Any | None = None) -> None:
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    p.add_argument("input", type=Path, help="JSON file with documents+chunks")
    p.add_argument("--qdrant-url", default="",
                   help="Qdrant instance to WRITE to. NO default (#454): the "
                        "conventional localhost:6333 is the PRODUCTION instance on "
                        "the deployment host, and this is a write path. Required "
                        "unless the collection is routed (QDRANT_COLLECTION_ROUTES, "
                        "which always wins) or QDRANT_URL is explicitly configured")
    p.add_argument("--collection", default="",
                   help="DEPRECATED — the PHYSICAL store name. Accepted only when "
                        "a registry entry already claims it; prefer --collection-id")
    ingest_target.add_arguments(p)
    p.add_argument(
        "--tenant",
        default="default",
        help=(
            "tenant_id to stamp on every ingested chunk (data isolation); "
            "use 'public' for a world-readable corpus"
        ),
    )
    p.add_argument(
        "--embedding-api",
        choices=["sidecar", "openai"],
        default="sidecar",
        help="embedding backend protocol (default: sidecar)",
    )
    p.add_argument(
        "--embedding-url",
        nargs="+",
        default=["http://localhost:50053"],
        help=(
            "base URL(s) of the embedding service (default: %(default)s); "
            "pass multiple to load-balance across them with failover"
        ),
    )
    p.add_argument(
        "--embedding-model",
        default=None,
        help="model name (required for --embedding-api openai)",
    )
    p.add_argument(
        "--embedding-max-concurrency",
        type=int,
        default=8,
        help="max in-flight embedding requests when fanning out across URLs",
    )
    p.add_argument("--batch-size", type=int, default=64)
    # Provenance: record how this corpus was chunked. The script ingests
    # pre-chunked JSON, so the chunk strategy is whatever produced the JSON —
    # pass it here to stamp a verified manifest (same module the API uses).
    p.add_argument(
        "--chunk-method",
        default="",
        help="chunk strategy label for the provenance manifest (e.g. fixed_token, sentence, semantic)",
    )
    p.add_argument("--chunk-size", type=int, default=None, help="chunk size for the manifest")
    p.add_argument("--chunk-overlap", type=int, default=None, help="chunk overlap for the manifest")
    p.add_argument(
        "--manifest-dir",
        default="",
        help="write a provenance manifest here (defaults to $COLLECTION_MANIFEST_DIR; skipped if neither is set)",
    )
    args = p.parse_args(argv)
    # Resolve (and if asked, create) the registry entry BEFORE reading, embedding
    # or connecting to anything — a refusal discovered after a 500k-row embed is
    # a refusal that costs GPU hours.
    target = ingest_target.resolve_or_exit(
        args,
        settings=settings,
        model=args.embedding_model,
        chunk_method=args.chunk_method or None,
        chunk_size=args.chunk_size,
        chunk_overlap=args.chunk_overlap,
    )
    # Then decide WHERE, with no guessing (#454): a route, the flag, or an
    # explicitly configured QDRANT_URL — never the code default, which is
    # localhost and therefore production on the deployment host. This tool
    # writes Qdrant only, so the text leg is not asked for.
    try:
        ingest_target.require_store_urls(
            target, qdrant_url=args.qdrant_url, settings=settings, text=False,
        )
    except ingest_target.TargetError as e:
        print(f"error: {e}", file=sys.stderr, flush=True)
        raise SystemExit(2) from None
    refuse_marked_entry(target)
    asyncio.run(run(args, target))


def refuse_marked_entry(target: ingest_target.IngestTarget) -> None:
    """Exit 2 when the entry records any document-structure marker (#828 §7).
    This tool loads PRE-CHUNKED JSON: it cannot render, cut or prefix, so a
    marked collection loaded through it would hold chunks its spec does not
    describe. Read with ``unapplied=()``: any recorded marker refuses."""
    import sys

    from ragstack.ingestion.chunker_config import structure_from_params

    try:
        markers = structure_from_params(target.spec.chunk_method, target.spec.chunk_params,
                                        unapplied=()).applied()
    except ValueError as e:
        print(f"error: collection {target.collection_id!r} {e}", file=sys.stderr)
        raise SystemExit(2) from None
    if markers:
        print(f"error: refusing to load pre-chunked JSON into collection "
              f"{target.collection_id!r}: its registry entry records document-structure "
              f"markers ({', '.join(f'{k}={v!r}' for k, v in markers.items())}), which "
              f"this tool cannot apply. Ingest the source documents with ingest_shard.py "
              f"or ingest_jsonl.py instead (#828).", file=sys.stderr)
        raise SystemExit(2)


if __name__ == "__main__":
    main()
