"""The dormant → restoring → active path over HTTP (#358, phase 2 of #353).

A registry collection whose state is ``dormant`` answers every read/ingest
with **503 + Retry-After** and submits ONE restore — as the caller, with the
caller's bearer token — however many requests race for it; ``restoring`` is
503 too; ``lost`` is 409. The fakes stand in for the two external systems and
nothing else: the Workspace (lists the owner's version folders) and the GoWe
engine, which here actually RUNS the loader's verification over the local
version directories on submission, so a tampered manifest fails the way a real
worker would fail it and the API's classification of that failure is what is
under test.
"""
from __future__ import annotations

import asyncio
import json
import time
from pathlib import Path

import pytest
import pytest_asyncio

from ragstack.acl_store import GRANTEE_USER, PERM_OWNER
from ragstack.api import security
from ragstack.api.collections import CollectionEntry
from ragstack.api.lifecycle import LifecycleGate, reset_lifecycle_gate, set_lifecycle_gate
from ragstack.api.main import app
from ragstack.collection_store import (
    ACTIVE,
    DORMANT,
    LOST,
    RESTORING,
    AccessTracker,
    CollectionSpec,
    InMemoryCollectionStore,
)
from ragstack.identity import (
    Identity,
    IdentityInvalid,
    reset_identity_provider,
    set_identity_provider,
)
from ragstack.ingestion.gowe_client import GoWeError
from ragstack.ingestion.load_embeddings import ReplayRefused, verify_replay
from ragstack.restore import DEFAULT_CWL, CollectionRestorer, classify_failure
from ragstack.retrieval.retriever import HybridRetriever
from ragstack.stores import InMemoryTextIndex, InMemoryVectorStore
from ragstack.workspace import WorkspaceNotFound, collection_folder, ws_uri
from tests.api.conftest import SHARED_ID, upload_text
from tests.archive_support import chunk_version, tamper_manifest, tombstone_version
from tests.gowe_record_support import engine_record

pytestmark = pytest.mark.asyncio

OWNER = "bvbrc:alice@patricbrc.org"
ALICE_TOKEN = "alice-token"
BOB_TOKEN = "bob-token"
CAROL_TOKEN = "carol-oidc-token"  # a verified bearer from ANOTHER issuer
CID = "lib"
SPEC_HASH = "cafe0001"


# --------------------------------------------------------------------------- #
# fakes
# --------------------------------------------------------------------------- #


class FakeProvider:
    """Three bearer identities: alice (the owner), bob (a stranger) and carol
    (a verified identity from a non-BV-BRC issuer — no Workspace)."""

    async def authenticate(self, credential: str) -> Identity:
        who = {ALICE_TOKEN: ("alice@patricbrc.org", "bvbrc"),
               BOB_TOKEN: ("bob@patricbrc.org", "bvbrc"),
               CAROL_TOKEN: ("carol", "google")}.get(credential)
        if who is None:
            raise IdentityInvalid("no")
        return Identity(subject=who[0], issuer=who[1], token_id=credential,
                        expires_at=int(time.time()) + 3600)


class FakeWorkspace:
    """``list_versions`` over a dict of folder -> [(n, local_dir)]."""

    def __init__(self) -> None:
        self.folders: dict[str, list[tuple[int, Path]]] = {}
        self.calls: list[tuple[str, str]] = []

    async def list_versions(self, token: str, folder: str) -> list[tuple[int, str]]:
        self.calls.append((token, folder))
        if folder not in self.folders:
            raise WorkspaceNotFound(f"{folder}/versions does not exist")
        return [(n, ws_uri(f"{folder}/versions/{n}")) for n, _ in sorted(self.folders[folder])]


class FakeEngine:
    """The GoWe side. ``submit`` resolves the ``ws://`` Directory inputs back
    to local dirs and runs the loader's verification — the part of the
    restore workflow that decides lost-vs-restored — recording COMPLETED or a
    FAILED record in the deployed engine's shape (``exit_code: -1``, the
    loader's exit 3 only in the worker prefix, stderr cut as GoWe #338 cuts
    it). ``hold`` keeps every submission non-terminal until :meth:`release`."""

    def __init__(self, workspace: FakeWorkspace) -> None:
        self.workspace = workspace
        self.submissions: list[dict] = []
        self.tokens: list[str] = []
        self.records: dict[str, dict] = {}
        self.hold = False
        self._released = asyncio.Event()
        # What the loader writes to stderr BEFORE the marker line (store
        # client warnings from building the pipeline); real runs have plenty.
        self.stderr_prefix = ""
        # ...and AFTER it (interpreter-shutdown warnings, store client close).
        self.stderr_suffix = ""
        # How many times `wait` gives up (its own timeout) before returning.
        self.wait_timeouts = 0
        # ...and whether the engine forgets the submission at that moment.
        self.forget_on_timeout = False

    def _local(self, location: str) -> Path:
        for folder, versions in self.workspace.folders.items():
            for n, path in versions:
                if location == ws_uri(f"{folder}/versions/{n}"):
                    return path
        raise AssertionError(f"unstageable input {location}")

    def submit(self, token: str, inputs: dict, labels: dict | None) -> dict:
        sub_id = f"sub_{len(self.submissions) + 1}"
        self.tokens.append(token)
        self.submissions.append({"id": sub_id, "inputs": inputs, "labels": labels})
        dirs = [self._local(d["location"]) for d in inputs["versions"]]
        try:
            verify_replay(dirs, spec_hash=inputs["spec_hash"], collection_id=inputs["collection_id"])
            record = {"id": sub_id, "state": "COMPLETED", "outputs": {}}
        except ReplayRefused as e:
            # The real terminal record (GoWe 0.26.1): context.exit_code is -1,
            # the loader's exit 3 survives only in the worker prefix, and a
            # long stderr keeps its first line and its end — the marker line
            # sits between whatever came before and after it, so it may or
            # may not survive the cut.
            record = engine_record(
                3, self.stderr_prefix + str(e) + "\n" + self.stderr_suffix,
                step="replay", sub_id=sub_id)
        self.records[sub_id] = record
        return {"id": sub_id, "state": "PENDING"}

    def release(self) -> None:
        self.hold = False
        self._released.set()

    async def terminal(self, sub_id: str) -> dict:
        if self.hold:
            await self._released.wait()
        return self.records[sub_id]


class FakeGoWeClient:
    """The tokenless shared ``GoWeClient`` shape: every call takes the caller's
    token per call (``token=``) — what #375's ingest path and this restorer
    both drive."""

    def __init__(self, engine: FakeEngine) -> None:
        self.engine = engine

    async def register_workflow(self, name: str, cwl: str, labels=None, *, token=None) -> str:
        assert "restore-collection" in cwl or "cwlVersion" in cwl
        assert token, "registration must be made as the user"
        return "wf_restore"

    async def submit(self, workflow_id: str, inputs: dict, *, labels=None, token=None,
                     output_destination=None, **_kw) -> dict:
        assert workflow_id == "wf_restore"
        assert output_destination is None  # a restore has nothing to post-stage
        if not token:
            raise GoWeError("POST /api/v1/submissions -> 401: token required")
        return self.engine.submit(token, inputs, labels)

    async def get_submission(self, sub_id: str, *, token=None) -> dict:
        assert token
        if sub_id not in self.engine.records:
            raise GoWeError(f"GET /api/v1/submissions/{sub_id} -> 404")
        if self.engine.hold:
            return {"id": sub_id, "state": "RUNNING"}
        return self.engine.records[sub_id]

    async def wait(self, sub_id: str, *, poll_interval: float = 0, timeout: float = 0,
                   token=None, require_delivery: bool = False, **_kw) -> dict:
        assert token and require_delivery is False
        if self.engine.wait_timeouts > 0:
            self.engine.wait_timeouts -= 1
            if self.engine.forget_on_timeout:
                self.engine.records.pop(sub_id, None)
            raise GoWeError(f"submission {sub_id} not terminal after {timeout}s (state=RUNNING)")
        return await self.engine.terminal(sub_id)


class _FakeEmbedder:
    async def embed(self, texts):
        return [[0.1, 0.2, 0.3, 0.4] for _ in texts]


# --------------------------------------------------------------------------- #
# fixtures
# --------------------------------------------------------------------------- #


@pytest.fixture
def identity(monkeypatch):
    monkeypatch.setattr(security.settings, "identity_provider", "bvbrc")
    set_identity_provider(FakeProvider())
    yield
    reset_identity_provider()


@pytest_asyncio.fixture
async def world(client, _acl_store, tmp_path, monkeypatch):
    """A registry with collection ``lib`` owned by alice, its Workspace archive
    (two chunk versions + a tombstone) and the lifecycle gate over fakes."""
    monkeypatch.setattr(security.settings, "tenant_collections", {})
    store = InMemoryCollectionStore()
    spec = CollectionSpec(
        id=CID, label="lib", owner=OWNER, collection="ragstack_lib_lib",
        embedding_api="openai", embedding_model="test-model", embedding_model_dim=4,
        chunk_method="fixed",
    )
    await store.put(spec)
    # The API test fixture's registry knows only `default`; add `lib` over
    # fresh in-memory stores so an ACTIVE read actually serves.
    vstore, tindex = InMemoryVectorStore(), InMemoryTextIndex()
    app.state.collections.add(CollectionEntry(
        id=CID, label="lib", collection="ragstack_lib_lib", model="test-model", dim=4,
        chunk_method="fixed", chunk_size=None, chunk_overlap=None, chunk_params={},
        is_shared_surface=False, retriever=HybridRetriever(vstore, tindex, _FakeEmbedder()),
        vector_store=vstore, text_index=tindex, embedder=_FakeEmbedder(), owner=OWNER,
    ))
    # Save/restore the prior attribute: `get_collection_store` falls back to
    # the JSON store only when the attribute is ABSENT, so a leaked in-memory
    # store poisons every later create test (DUPLICATE -> 409).
    prior_store = getattr(app.state, "collection_store", None)
    app.state.collection_store = store
    await _acl_store.grant(CID, GRANTEE_USER, OWNER, PERM_OWNER, granted_by=OWNER)

    spec_hash = (await store.get(CID)).spec_hash
    root = tmp_path / "archive"
    root.mkdir()
    v1, _ = chunk_version(root, 1, 6, spec_hash=spec_hash, collection_id=CID)
    v2, _ = chunk_version(root, 2, 6, start=6, spec_hash=spec_hash, collection_id=CID)
    v3 = tombstone_version(root, 3, ["doc-0"], spec_hash=spec_hash, collection_id=CID)
    workspace = FakeWorkspace()
    folder = collection_folder("alice@patricbrc.org", CID)
    workspace.folders[folder] = [(1, v1), (2, v2), (3, v3)]
    engine = FakeEngine(workspace)

    tracker = AccessTracker(store, flush_seconds=3600)
    gate = LifecycleGate(store, tracker=tracker, cache_seconds=5.0, retry_after=30,
                         restore_timeout=3600)
    gate.restorer = CollectionRestorer(
        store, workspace=workspace, gowe=FakeGoWeClient(engine),
        cwl_path=DEFAULT_CWL,
        store_urls=lambda rec: {"qdrant_url": "http://q", "es_url": "http://e"},
        worker_group="ragstack", poll_interval=0, timeout=60, on_change=gate.invalidate,
    )
    set_lifecycle_gate(gate)
    try:
        yield {"store": store, "gate": gate, "engine": engine, "workspace": workspace,
               "versions": [v1, v2, v3], "spec_hash": spec_hash, "tracker": tracker}
    finally:
        engine.release()
        await gate.drain()
        reset_lifecycle_gate()
        app.state.collections.remove(CID)
        if prior_store is None:
            del app.state.collection_store
        else:
            app.state.collection_store = prior_store


def _auth(token: str | None) -> dict[str, str]:
    return {"Authorization": f"Bearer {token}"} if token else {}


async def _retrieve(client, token=ALICE_TOKEN):
    return await client.post("/v1/retrieve", json={"query": "x", "collection": CID},
                             headers=_auth(token))


# --------------------------------------------------------------------------- #
# on-access restore
# --------------------------------------------------------------------------- #


async def test_active_collection_serves_and_records_the_access(client, identity, world):
    resp = await _retrieve(client)
    assert resp.status_code == 200, resp.text
    assert world["tracker"].pending == 1  # touched, not written
    assert (await world["store"].get(CID)).last_accessed_at == ""
    assert await world["tracker"].flush() == 1
    assert (await world["store"].get(CID)).last_accessed_at != ""


async def test_dormant_query_is_503_with_retry_after_and_submits_once_across_20_requests(
    client, identity, world,
):
    store, gate, engine = world["store"], world["gate"], world["engine"]
    await store.set_state(CID, DORMANT, reason="evicted")
    gate.invalidate(CID)
    engine.hold = True  # keep the submission running so the state stays `restoring`

    responses = await asyncio.gather(*(_retrieve(client) for _ in range(20)))
    assert {r.status_code for r in responses} == {503}
    assert {r.headers.get("Retry-After") for r in responses} == {"30"}
    details = {r.json()["detail"] for r in responses}
    assert all(f"collection {CID!r} is restoring" in d for d in details), details

    # Exactly one submission, made AS THE CALLER, over every version in order,
    # with the registry identity the loader verifies against.
    await asyncio.sleep(0)  # let the winner's background submission run
    while gate._pending and len(engine.submissions) == 0:
        await asyncio.sleep(0.01)
    assert len(engine.submissions) == 1
    sub = engine.submissions[0]
    assert engine.tokens == [ALICE_TOKEN]
    assert [d["location"] for d in sub["inputs"]["versions"]] == [
        ws_uri(f"{collection_folder('alice@patricbrc.org', CID)}/versions/{n}") for n in (1, 2, 3)
    ]
    assert sub["inputs"]["collection_id"] == CID
    assert sub["inputs"]["spec_hash"] == world["spec_hash"]
    assert sub["inputs"]["qdrant_url"] == "http://q"
    assert sub["labels"] == {"worker_group": "ragstack"}
    # The token never travels in the inputs (only in the Authorization header).
    assert ALICE_TOKEN not in json.dumps(sub["inputs"])
    assert (await store.get(CID)).state == RESTORING

    # Still restoring: 503 again, and no second submission.
    resp = await _retrieve(client)
    assert resp.status_code == 503 and resp.headers["Retry-After"] == "30"
    assert len(engine.submissions) == 1

    # The engine completes → the watcher flips the row → the next read serves.
    engine.release()
    await gate.drain()
    assert (await store.get(CID)).state == ACTIVE
    assert (await _retrieve(client)).status_code == 200


async def test_ingest_into_a_dormant_collection_is_503_too(client, identity, world, tmp_path):
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    world["engine"].hold = True
    # by upload: alice is a `user` (a server-path source takes the admin role)
    resp = await upload_text(client, "hello", collection=CID, headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 503, resp.text
    assert resp.headers["Retry-After"] == "30"


def _record_build_spec(monkeypatch, tmp_path, *, model: str) -> None:
    """Turn the build-spec check on and record a manifest for ``lib``'s
    physical collection that names ``model`` as its embedder (the entry's own
    is ``test-model``)."""
    from ragstack.api import deps
    from ragstack.provenance import make_ingest_manifest, write_manifest

    d = str(tmp_path / "manifests")
    monkeypatch.setattr(deps.settings, "collection_manifest_dir", d)
    monkeypatch.setattr(deps.settings, "collection_spec_guard", True)
    entry = app.state.collections.resolve(CID)
    write_manifest(
        d,
        make_ingest_manifest(
            collection=entry.collection, model=model, dim=entry.dim,
            chunk_method=entry.chunk_method, chunk_size=entry.chunk_size,
            chunk_overlap=entry.chunk_overlap, chunk_params=entry.chunk_params,
        ),
    )


async def test_ingest_into_a_dormant_collection_with_a_matching_build_spec_restores(
    client, identity, world, tmp_path, monkeypatch,
):
    """Access decision, build-spec check, lifecycle step: with the check on and
    the recorded spec matching, an authorized write reaches the lifecycle step,
    which submits one restore and answers 503."""
    store, gate, engine = world["store"], world["gate"], world["engine"]
    _record_build_spec(monkeypatch, tmp_path, model="test-model")
    await store.set_state(CID, DORMANT, reason="evicted")
    gate.invalidate(CID)
    engine.hold = True

    resp = await upload_text(client, "hello", collection=CID, headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 503, resp.text
    assert resp.headers["Retry-After"] == "30"
    assert f"collection {CID!r} is restoring" in resp.json()["detail"]
    while gate._pending and len(engine.submissions) == 0:
        await asyncio.sleep(0.01)
    assert len(engine.submissions) == 1
    assert engine.tokens == [ALICE_TOKEN]
    assert (await store.get(CID)).state == RESTORING


async def test_drifted_build_spec_answers_before_the_lifecycle_step(
    client, identity, world, tmp_path, monkeypatch,
):
    """An authorized ingest into a dormant collection whose recorded build spec
    contradicts the entry is refused with the build-spec 409: the access
    decision, then the build-spec check, then the lifecycle step. No restore
    is submitted for a write that is refused anyway."""
    store, gate, engine = world["store"], world["gate"], world["engine"]
    _record_build_spec(monkeypatch, tmp_path, model="other-model")
    await store.set_state(CID, DORMANT, reason="evicted")
    gate.invalidate(CID)
    engine.hold = True  # a submission, if one were made, would stay visible

    resp = await upload_text(client, "hello", collection=CID, headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 409, resp.text
    assert "embedding_model" in resp.text
    assert "Retry-After" not in resp.headers
    assert not gate._pending
    assert engine.submissions == []
    assert (await store.get(CID)).state == DORMANT

    # A caller who may not write there gets the unknown-collection answer,
    # whatever the collection's state and recorded spec.
    stranger = await upload_text(client, "hello", collection=CID, headers=_auth(BOB_TOKEN))
    assert stranger.status_code == 404, stranger.text
    assert stranger.json() == {"detail": f"unknown collection {CID!r}; see GET /v1/collections"}
    assert not gate._pending
    assert engine.submissions == []
    assert (await store.get(CID)).state == DORMANT


async def test_keyless_caller_cannot_trigger_a_restore(client, world):
    """No identity provider: the caller has no user token. 503 says so, the
    row stays dormant and nothing is submitted."""
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    resp = await client.post("/v1/retrieve", json={"query": "x", "collection": CID})
    assert resp.status_code == 503
    assert resp.headers["Retry-After"] == "30"
    assert "user (bearer) token is required" in resp.json()["detail"]
    assert world["engine"].submissions == []
    assert (await world["store"].get(CID)).state == DORMANT


async def test_non_bvbrc_bearer_cannot_trigger_a_restore(
    client, identity, world, _acl_store, monkeypatch,
):
    """A verified identity from another issuer has no BV-BRC Workspace and no
    token the engine accepts (security.gowe_caller): 503 saying so, nothing
    submitted, the row stays dormant."""
    from ragstack.acl_store import PERM_READ

    await _acl_store.grant(CID, GRANTEE_USER, "google:carol", PERM_READ, granted_by=OWNER)
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    resp = await _retrieve(client, token=CAROL_TOKEN)
    assert resp.status_code == 503 and resp.headers["Retry-After"] == "30"
    assert "BV-BRC user (bearer) token is required" in resp.json()["detail"]
    assert world["engine"].submissions == []
    assert (await world["store"].get(CID)).state == DORMANT
    # ...and the explicit endpoint refuses the same caller with 400 even as an
    # admin (the owner gate passes; there is still no Workspace identity).
    monkeypatch.setattr(security.settings, "admin_subjects", ["google:carol"])
    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(CAROL_TOKEN))
    assert resp.status_code == 400 and world["engine"].submissions == []


async def test_lost_collection_is_409_with_the_reason(client, identity, world):
    await world["store"].set_state(CID, LOST, reason="sha256 mismatch in versions/2")
    world["gate"].invalidate(CID)
    resp = await _retrieve(client)
    assert resp.status_code == 409
    assert "sha256 mismatch in versions/2" in resp.json()["detail"]
    assert "/restore" in resp.json()["detail"]
    assert world["engine"].submissions == []


async def test_tampered_manifest_makes_the_collection_lost(client, identity, world):
    """The fake engine runs the loader's verification: a manifest whose
    spec_hash was edited fails as SpecMismatch, the watcher classifies the
    FAILED record and the row becomes `lost` with the reason."""
    store, gate = world["store"], world["gate"]
    tamper_manifest(world["versions"][1], spec_hash="deadbeef")
    await store.set_state(CID, DORMANT)
    gate.invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    await gate.drain()
    rec = await store.get(CID)
    assert rec.state == LOST
    assert "SpecMismatch" in rec.state_reason and "deadbeef" in rec.state_reason
    resp = await _retrieve(client)
    assert resp.status_code == 409
    assert "SpecMismatch" in resp.json()["detail"]


async def test_marker_beyond_the_engines_stderr_window_still_classifies_as_lost(
    client, identity, world,
):
    """Past 1000 bytes the engine keeps only the first line and the end of
    stderr; a marker line with enough output on both sides falls in the cut
    middle. The exit code (3, read from the worker prefix on the engine's
    ``exit_code: -1`` record) is what decides `lost`."""
    store, gate, engine = world["store"], world["gate"], world["engine"]
    warning = ("UserWarning: Failed to obtain server version. Unable to check "
               "client-server compatibility.\n")
    engine.stderr_prefix = warning * 15  # > 1000 bytes before the marker
    engine.stderr_suffix = warning * 15  # ...and after it
    tamper_manifest(world["versions"][0], spec_hash="deadbeef")
    await store.set_state(CID, DORMANT)
    gate.invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    await gate.drain()
    record = engine.records["sub_1"]
    assert record["error"]["context"]["exit_code"] == -1  # the deployed shape
    assert "SpecMismatch" not in record["error"]["context"]["stderr"]  # the case that bit
    rec = await store.get(CID)
    assert rec.state == LOST, rec.state_reason
    assert "exit 3" in rec.state_reason and "submission=sub_1" in rec.state_reason
    assert (await _retrieve(client)).status_code == 409


async def test_classify_failure_is_exit_code_first():
    ctx = {"stderr": "warnings only, no marker in the window", "exit_code": 3}
    state, reason = classify_failure({"id": "s", "state": "FAILED",
                                      "error": {"code": "TASK_FAILED", "message": "m", "context": ctx}})
    assert state == LOST and "exit 3" in reason
    # Marker in the window is the secondary signal (exit code unknown).
    state, reason = classify_failure({"id": "s", "state": "FAILED", "error": {
        "code": "TASK_FAILED", "message": "m",
        "context": {"stderr": "junk\nArchiveCorrupt: vectors.f32: sha256 x != y\nmore"}}})
    assert state == LOST and reason.endswith("ArchiveCorrupt: vectors.f32: sha256 x != y")
    # Any other exit code without a marker: dormant, retried (2 = registry
    # disagreement, 1 = mid-stream) — the exit code is recorded.
    for code in (1, 2, 137):
        state, reason = classify_failure({"id": "s", "state": "FAILED", "error": {
            "code": "TASK_FAILED", "message": "worker OOM",
            "context": {"stderr": "", "exit_code": code}}})
        assert state == DORMANT and f"(exit {code})" in reason and "worker OOM" in reason
    # A record with no error at all (CANCELLED) is dormant too.
    assert classify_failure({"id": "s", "state": "CANCELLED"})[0] == DORMANT


def _engine_record(code: int, tool_stderr: str) -> dict:
    """A FAILED restore submission as the deployed GoWe (0.26.1) records it
    (``tests.gowe_record_support``): ``context.exit_code`` is ALWAYS -1; the
    real code survives only in the worker prefix, and a long stderr keeps its
    first line and its end (#1027, the shape ``tool_exit_code`` reads)."""
    return engine_record(code, tool_stderr, step="restore", sub_id="sub_r")


async def test_classify_failure_reads_the_engine_exit_code_not_context_minus_1():
    """#1027: the loader's refusal (exit 3) on the real engine record is
    ``lost`` — even when the marker fell in the middle the engine cuts out,
    which is exactly when the exit code is the only signal."""
    noise = "client warning: store connect\n" * 60
    rec = _engine_record(3, noise + "ArchiveCorrupt: vectors.f32: sha256 x != y\n" + noise)
    assert "ArchiveCorrupt" not in rec["error"]["context"]["stderr"]
    state, reason = classify_failure(rec)
    assert state == LOST and "exit 3" in reason, reason
    # Marker inside the kept text: it is quoted in the reason.
    state, reason = classify_failure(_engine_record(3, "SpecMismatch: spec_hash a != b\n"))
    assert state == LOST and reason.endswith("SpecMismatch: spec_hash a != b"), reason
    # Any other real code stays retryable, with the REAL code recorded — even
    # when a refusal-looking line made it into the window.
    for code in (1, 2, 137):
        state, reason = classify_failure(_engine_record(code, "ArchiveCorrupt: looks like one\n"))
        assert state == DORMANT and f"(exit {code})" in reason and "exit -1)" not in reason, reason


async def test_classify_failure_keeps_the_marker_at_the_end_of_a_long_stderr():
    """GoWe #338 keeps the END of a long stderr, where the loader's marker is
    (it is the last line ``--replay`` prints before exiting 3): exit 3 with
    the marker at the end → ``lost``, the marker quoted."""
    noise = "UserWarning: Failed to obtain server version.\n" * 60
    rec = _engine_record(3, noise + "ArchiveCorrupt: vectors.f32: sha256 x != y\n")
    stderr = rec["error"]["context"]["stderr"]
    assert "...(truncated)..." in stderr and len(stderr) < 1100
    assert stderr.startswith("execute: apptainer command failed (exit 3): ")
    state, reason = classify_failure(rec)
    assert state == LOST and reason.endswith("ArchiveCorrupt: vectors.f32: sha256 x != y"), reason


def _minus_1_record(stderr: str, **extra) -> dict:
    """``exit_code: -1`` with NO worker prefix: a stage-in failure, a
    scheduler error, a cancellation or a tool that printed nothing."""
    return {"id": "sub_m", "state": "FAILED", **extra, "error": {
        "code": "TASK_FAILED", "message": "step 'restore' task failed with exit code -1",
        "context": {"step_id": "restore", "exit_code": -1, "stderr": stderr}}}


@pytest.mark.parametrize("record", [
    _minus_1_record(""),
    _minus_1_record("execute: stage-in: download ws://u/home/v/1: not found"),
    # marker text in a stderr with no tool code (a stage-in error names user
    # file paths) is not the loader's refusal...
    _minus_1_record("execute: stage-in: download ws://u/home/ArchiveCorrupt: x.pdf: not found"),
    # ...nor marker text anywhere else in the record (the inputs)
    _minus_1_record("", inputs={"versions": [{"location": "ws://u/home/SpecMismatch: v/1"}]}),
], ids=["empty", "stage-in", "marker-in-stderr", "marker-in-inputs"])
async def test_classify_failure_minus_1_without_a_tool_code_is_dormant(record):
    """#1027 review: ``exit_code: -1`` with no recoverable tool code is
    retryable, as before #1027 — the state and message recorded, the marker
    fallback NOT consulted (it is only for records without an exit code)."""
    state, reason = classify_failure(record)
    assert state == DORMANT, reason
    assert reason.startswith("restore submission sub_m ended FAILED (exit -1)"), reason
    assert "task failed with exit code -1" in reason


async def test_classify_failure_marker_decides_only_without_an_exit_code():
    """The two ends of the rule: -1 + prefix ``(exit 3)`` → ``lost``; a record
    with no ``exit_code`` at all falls back to the marker → ``lost``."""
    rec = _minus_1_record("execute: apptainer command failed (exit 3): warnings only\n")
    state, reason = classify_failure(rec)
    assert state == LOST and "exit 3" in reason, reason
    state, reason = classify_failure({"id": "s", "state": "FAILED", "error": {
        "code": "TASK_FAILED", "message": "m",
        "context": {"stderr": "junk\nSpecMismatch: spec_hash a != b\n"}}})
    assert state == LOST and reason.endswith("SpecMismatch: spec_hash a != b"), reason


async def test_wait_timeout_does_not_demote_while_the_engine_still_runs(
    client, identity, world,
):
    """`client.wait` giving up (its own timeout) is not the engine stopping:
    the watcher confirms with get_submission, keeps `restoring`, waits again —
    and the gate's watchdog leaves a row this process is still watching
    alone, however old it looks. Otherwise the next access would submit a
    SECOND restore over the same versions while the first still runs."""
    store, gate, engine = world["store"], world["gate"], world["engine"]
    engine.hold = True           # the engine keeps running…
    engine.wait_timeouts = 1     # …while the first wait() gives up
    await store.set_state(CID, DORMANT)
    gate.invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    while len(engine.submissions) == 0:
        await asyncio.sleep(0.01)
    await asyncio.sleep(0.05)  # the watcher has hit the timeout and re-checked by now
    assert (await store.get(CID)).state == RESTORING
    assert "submission=sub_1" in (await store.get(CID)).state_reason
    assert gate.restorer.watching(CID)
    # Make the row LOOK orphaned: the watchdog must still not reset it.
    gate.restore_timeout = 1.0
    rec = await store.get(CID)
    store._records[CID] = rec.model_copy(update={"state_changed_at": "2020-01-01T00:00:00+00:00"})
    gate.invalidate(CID)
    resp = await _retrieve(client)
    assert resp.status_code == 503 and resp.headers["Retry-After"] == "30"
    assert len(engine.submissions) == 1
    assert (await store.get(CID)).state == RESTORING
    engine.release()
    await gate.drain()
    assert (await store.get(CID)).state == ACTIVE
    assert len(engine.submissions) == 1


async def test_unreadable_submission_after_a_wait_failure_demotes(client, identity, world):
    store, gate, engine = world["store"], world["gate"], world["engine"]
    engine.wait_timeouts = 1
    engine.forget_on_timeout = True  # the engine forgot it: get_submission 404s
    await store.set_state(CID, DORMANT)
    gate.invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    await gate.drain()
    rec = await store.get(CID)
    assert rec.state == DORMANT and "no longer reports" in rec.state_reason


async def test_missing_archive_folder_makes_the_collection_lost(client, identity, world):
    world["workspace"].folders.clear()
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    await world["gate"].drain()
    rec = await world["store"].get(CID)
    assert rec.state == LOST and "archive folder missing" in rec.state_reason
    assert world["engine"].submissions == []


async def test_engine_failure_returns_the_row_to_dormant_with_the_error(client, identity, world):
    engine = world["engine"]
    engine.records["sub_1"] = {"id": "sub_1", "state": "FAILED", "error": "worker OOM"}
    original = engine.submit

    def failing_submit(token, inputs, labels):
        original(token, inputs, labels)
        engine.records["sub_1"] = {"id": "sub_1", "state": "FAILED", "error": "worker OOM"}
        return {"id": "sub_1", "state": "PENDING"}

    engine.submit = failing_submit  # type: ignore[method-assign]
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    await world["gate"].drain()
    rec = await world["store"].get(CID)
    assert rec.state == DORMANT and "worker OOM" in rec.state_reason
    # ...and the NEXT access tries again.
    assert (await _retrieve(client)).status_code == 503
    await world["gate"].drain()
    assert len(engine.submissions) == 2


async def test_stale_restoring_row_is_unstuck_and_restored(client, identity, world):
    """An API process that died mid-restore leaves `restoring` behind; a row
    older than the restore timeout is reset and restored on the next access."""
    store, gate = world["store"], world["gate"]
    gate.restore_timeout = 1.0
    await store.set_state(CID, RESTORING, reason="orphaned by a dead process")
    rec = await store.get(CID)
    store._records[CID] = rec.model_copy(update={"state_changed_at": "2020-01-01T00:00:00+00:00"})
    gate.invalidate(CID)
    assert (await _retrieve(client)).status_code == 503
    await gate.drain()
    assert len(world["engine"].submissions) == 1
    assert (await store.get(CID)).state == ACTIVE


async def test_owner_actions_are_not_lifecycle_gated(client, identity, world):
    """Managing a dormant collection (shares, here) must not require restoring it."""
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    resp = await client.get(f"/v1/collections/{CID}/shares", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 200, resp.text
    assert world["engine"].submissions == []


async def test_listing_reports_the_lifecycle_fields(client, identity, world):
    await world["store"].set_state(CID, DORMANT, reason="evicted")
    await world["store"].append_version(CID, 1)
    await world["store"].append_version(CID, 2)
    resp = await client.get("/v1/collections", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 200
    by_id = {c["id"]: c for c in resp.json()["collections"]}
    assert by_id[CID]["state"] == DORMANT
    assert by_id[CID]["archive_pending"] is False
    assert by_id[CID]["versions"] == [1, 2]
    # The settings-derived default is not registry-tracked: fields are null.
    assert by_id[SHARED_ID]["state"] is None and by_id[SHARED_ID]["versions"] is None


# --------------------------------------------------------------------------- #
# POST /v1/collections/{id}/restore
# --------------------------------------------------------------------------- #


async def test_explicit_restore_is_owner_only_and_idempotent(client, identity, world):
    store, engine = world["store"], world["engine"]
    await store.set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    engine.hold = True

    # A stranger: cannot read it -> 404 (no existence oracle).
    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(BOB_TOKEN))
    assert resp.status_code == 404
    assert engine.submissions == []

    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 202, resp.text
    body = resp.json()
    assert body == {"collection_id": CID, "state": RESTORING, "submission_id": "sub_1",
                    "message": body["message"]}
    assert len(engine.submissions) == 1 and engine.tokens == [ALICE_TOKEN]

    # Again while in flight: 202, no second submission.
    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 202
    assert resp.json()["state"] == RESTORING and resp.json()["submission_id"] is None
    assert len(engine.submissions) == 1

    engine.release()
    await world["gate"].drain()
    # Active: 202, nothing to do.
    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 202 and resp.json()["state"] == ACTIVE
    assert len(engine.submissions) == 1


async def test_explicit_restore_may_retry_from_lost(client, identity, world):
    await world["store"].set_state(CID, LOST, reason="user deleted a version")
    world["gate"].invalidate(CID)
    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 202 and resp.json()["state"] == RESTORING
    await world["gate"].drain()
    assert (await world["store"].get(CID)).state == ACTIVE


async def test_explicit_restore_needs_a_user_token(client, world, monkeypatch):
    # Keyless admin (owner check passes) but no bearer credential: refused
    # before anything is listed or submitted.
    monkeypatch.setattr(security.settings, "default_role", "admin")
    await world["store"].set_state(CID, DORMANT)
    resp = await client.post(f"/v1/collections/{CID}/restore")
    assert resp.status_code == 400
    assert "bearer" in resp.json()["detail"]
    assert world["engine"].submissions == []


async def test_explicit_restore_reports_a_submission_failure_as_502(client, identity, world):
    world["workspace"].folders.clear()
    await world["store"].set_state(CID, DORMANT)
    world["gate"].invalidate(CID)
    resp = await client.post(f"/v1/collections/{CID}/restore", headers=_auth(ALICE_TOKEN))
    assert resp.status_code == 502
    assert "archive folder missing" in resp.json()["detail"]
    assert (await world["store"].get(CID)).state == LOST
