"""Who may ingest by server path, and what a path ingest may read
(GHSA-62h2-c8fv-hj87).

The rules, each pinned here against the in-process app:

1. ``POST /v1/ingest`` with a server-side ``source`` takes the ``admin`` role.
   Anyone else is refused 403 before anything else on that branch runs — no job
   row, the same answer whatever the collection or the deployment's INGEST_ROOT.
   A bearer principal's role never comes from ``DEFAULT_ROLE``.
2. ``ingest_backend=gowe`` reads no host path (its ``source`` is a Workspace
   reference fetched with the caller's own token), so it has no role rule.
3. The upload staging tree under INGEST_ROOT is never part of a path ingest,
   for an admin too: named directly, reached by a directory walk, or reached
   through a link.
4. An upload job's staging directory is removed when the job is terminal —
   completed, failed, or never handed off.
5. A ``user`` uploading into their own collection keeps working.
"""
from __future__ import annotations

import os
from pathlib import Path

import pytest

from ragstack.api import security
from ragstack.api.main import app
from ragstack.api.routers import documents
from ragstack.api.security import ROLE_ADMIN, ROLE_USER
from ragstack.config import settings
from ragstack.jobstore import COMPLETED, FAILED
from tests.api.conftest import upload_text
from tests.api.test_ingest_gowe_path import (  # noqa: F401 — the `gowe` fixture
    AUTH,
    SUBJECT,
    gowe,
)

pytestmark = pytest.mark.asyncio

KEYS = {"admin": "k-admin", "user": "k-user", "other": "k-other"}


def _h(who: str) -> dict[str, str]:
    return {"X-API-Key": KEYS[who]}


@pytest.fixture
def keyed(monkeypatch):
    """One admin key and two plain ``user`` keys, each its own tenant."""
    monkeypatch.setattr(security.settings, "api_keys", list(KEYS.values()))
    monkeypatch.setattr(security.settings, "api_key_tenants", {v: k for k, v in KEYS.items()})
    monkeypatch.setattr(security.settings, "api_key_roles", {KEYS["admin"]: ROLE_ADMIN})
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)


@pytest.fixture
def rooted(tmp_path, monkeypatch) -> Path:
    monkeypatch.setattr(settings, "ingest_root", str(tmp_path))
    return tmp_path


def _jobs() -> list:
    return list(app.state.job_store._jobs.values())


def _indexed() -> set[str]:
    return {c.content for c in app.state.text_index._chunks}


def _stage_foreign_upload(root: Path, marker: str = "STAGED-BY-ANOTHER-CALLER") -> Path:
    """A file as another caller's in-flight upload job would have staged it."""
    job_dir = root / "uploads" / "other" / "11111111-2222-3333-4444-555555555555"
    job_dir.mkdir(parents=True)
    staged = job_dir / "private.txt"
    staged.write_text(f"{marker} document text", encoding="utf-8")
    return staged


# --------------------------------------------------------------------------- #
# 1. a server-path source takes the admin role
# --------------------------------------------------------------------------- #


async def test_a_user_role_path_ingest_is_403_and_creates_no_job(client, keyed, rooted):
    doc = rooted / "doc.txt"
    doc.write_text("a document under the ingest root", encoding="utf-8")

    r = await client.post("/v1/ingest", json={"source": str(doc)}, headers=_h("user"))

    assert r.status_code == 403, r.text
    assert r.json()["detail"].startswith("insufficient role for this resource")
    assert _jobs() == []
    assert _indexed() == set()


async def test_the_keyless_default_role_is_refused_the_same_way(client, rooted):
    """Keyless, the caller is ``DEFAULT_ROLE`` — ``user`` unless configured."""
    assert security.normalize_role(security.settings.default_role) == ROLE_USER
    r = await client.post("/v1/ingest", json={"source": str(rooted)})
    assert r.status_code == 403, r.text
    assert _jobs() == []


@pytest.mark.parametrize("case", ["no_root", "unknown_collection", "missing_source"])
async def test_the_refusal_is_the_same_whatever_else_is_true(
    client, keyed, rooted, monkeypatch, case
):
    """Role is checked first on this branch: the answer does not vary with the
    deployment's INGEST_ROOT, the named collection, or whether the path exists."""
    body = {"source": str(rooted / "doc.txt")}
    if case == "no_root":
        monkeypatch.setattr(settings, "ingest_root", "")
    elif case == "unknown_collection":
        body["collection"] = "no-such-collection"

    r = await client.post("/v1/ingest", json=body, headers=_h("user"))
    baseline = await client.post(
        "/v1/ingest", json={"source": "anything.txt"}, headers=_h("user")
    )

    assert r.status_code == baseline.status_code == 403
    assert r.json() == baseline.json()
    assert _jobs() == []


async def test_an_admin_path_ingest_is_accepted_and_runs(client, keyed, rooted):
    doc = rooted / "doc.txt"
    doc.write_text("OPERATOR-CORPUS document text", encoding="utf-8")

    r = await client.post("/v1/ingest", json={"source": str(doc)}, headers=_h("admin"))

    assert r.status_code == 200, r.text
    (job,) = _jobs()
    assert job.status == COMPLETED, job.error
    assert any("OPERATOR-CORPUS" in c for c in _indexed())


async def test_a_bearer_never_inherits_an_admin_default_role(
    client, gowe, rooted, monkeypatch  # noqa: F811
):
    """``DEFAULT_ROLE=admin`` (keyless demo boxes run it) says nothing about an
    authenticated bearer: with no admin grant of their own they are a ``user``,
    and a server-path source is refused."""
    monkeypatch.setattr(settings, "ingest_backend", "local")
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)
    doc = rooted / "doc.txt"
    doc.write_text("a document under the ingest root", encoding="utf-8")

    r = await client.post("/v1/ingest", json={"source": str(doc)}, headers=AUTH)

    assert r.status_code == 403, r.text
    assert _jobs() == []


# --------------------------------------------------------------------------- #
# 2. the gowe backend reads no host path — no role rule there
# --------------------------------------------------------------------------- #


async def test_a_user_workspace_reference_ingest_is_not_role_gated(client, gowe):  # noqa: F811
    r = await client.post(
        "/v1/ingest",
        json={"source": f"ws:///{SUBJECT}/home/papers/x.pdf", "collection": "lib1"},
        headers=AUTH,
    )
    assert r.status_code == 200, r.text
    assert len(gowe["engine"].submissions) == 1


# --------------------------------------------------------------------------- #
# 3. the upload staging tree is never part of a path ingest (admin included)
# --------------------------------------------------------------------------- #


async def test_an_admin_walk_of_the_root_skips_the_staging_tree(client, keyed, rooted):
    _stage_foreign_upload(rooted)
    (rooted / "corpus").mkdir()
    (rooted / "corpus" / "paper.txt").write_text("OPERATOR-CORPUS text", encoding="utf-8")

    r = await client.post("/v1/ingest", json={"source": str(rooted)}, headers=_h("admin"))

    assert r.status_code == 200, r.text
    (job,) = _jobs()
    assert job.status == COMPLETED, job.error
    counts = await app.state.job_store.item_counts(job.job_id)
    assert sum(counts.values()) == 1  # the corpus file, and only it
    indexed = " ".join(_indexed())
    assert "OPERATOR-CORPUS" in indexed
    assert "STAGED-BY-ANOTHER-CALLER" not in indexed


@pytest.mark.parametrize("named", ["tree", "tenant_dir", "job_dir", "file"])
async def test_an_admin_source_inside_the_staging_tree_ingests_nothing(
    client, keyed, rooted, named
):
    staged = _stage_foreign_upload(rooted)
    source = {
        "tree": rooted / "uploads",
        "tenant_dir": staged.parent.parent,
        "job_dir": staged.parent,
        "file": staged,
    }[named]

    r = await client.post("/v1/ingest", json={"source": str(source)}, headers=_h("admin"))

    assert r.status_code == 200, r.text  # accepted like any path; the job refuses it
    (job,) = _jobs()
    assert job.status == FAILED and job.error == "UploadStagingError"
    assert sum((await app.state.job_store.item_counts(job.job_id)).values()) == 0
    assert _indexed() == set()
    assert staged.is_file()  # and a path ingest never removes another job's staging


@pytest.mark.parametrize("link_to", ["tree", "job_dir", "file"])
async def test_a_link_into_the_staging_tree_is_excluded_too(client, keyed, rooted, link_to):
    """Both sides are resolved: a link elsewhere under the root that leads into
    the staging tree is the staging tree — as the source, and on a walk."""
    staged = _stage_foreign_upload(rooted)
    target = {"tree": rooted / "uploads", "job_dir": staged.parent, "file": staged}[link_to]
    (rooted / "corpus").mkdir()
    (rooted / "corpus" / "paper.txt").write_text("OPERATOR-CORPUS text", encoding="utf-8")
    link = rooted / "corpus" / ("alias.txt" if link_to == "file" else "alias")
    os.symlink(target, link)

    # named as the source
    r = await client.post("/v1/ingest", json={"source": str(link)}, headers=_h("admin"))
    assert r.status_code == 200, r.text
    (job,) = _jobs()
    assert job.status == FAILED and job.error == "UploadStagingError"
    assert _indexed() == set()

    # reached by walking the directory that holds the link
    r = await client.post(
        "/v1/ingest", json={"source": str(rooted / "corpus")}, headers=_h("admin")
    )
    assert r.status_code == 200, r.text
    walked = await app.state.job_store.get(r.json()["job_id"])
    assert walked.status == COMPLETED, walked.error
    assert sum((await app.state.job_store.item_counts(walked.job_id)).values()) == 1
    indexed = " ".join(_indexed())
    assert "OPERATOR-CORPUS" in indexed and "STAGED-BY-ANOTHER-CALLER" not in indexed


async def test_the_duplicate_precheck_does_not_read_a_staged_file(
    client, keyed, rooted, monkeypatch
):
    """The request-time read of a JATS source (for its PMC id) is confined the
    way the job is: it never opens a file in the staging tree."""
    job_dir = rooted / "uploads" / "other" / "job-1"
    job_dir.mkdir(parents=True)
    (job_dir / "article.xml").write_text("<article/>", encoding="utf-8")
    opened: list[Path] = []
    monkeypatch.setattr(
        documents, "scan_article_pmcid", lambda path: opened.append(path) or "PMC1"
    )

    assert await documents._confined_article_pmcid(str(job_dir / "article.xml")) == ""
    assert opened == []


# --------------------------------------------------------------------------- #
# 4. staging lives exactly as long as its job
# --------------------------------------------------------------------------- #


async def test_staging_is_removed_when_the_upload_job_completes(
    client, keyed, rooted, staged_at_job_end
):
    r = await upload_text(client, "USER-UPLOAD document text", headers=_h("user"))

    assert r.status_code == 202, r.text
    job_id = r.json()["job_id"]
    assert (await app.state.job_store.get(job_id)).status == COMPLETED
    # it WAS staged per tenant and per job while the job ran ...
    assert list(staged_at_job_end[job_id]) == [f"uploads/user/{job_id}/doc.txt"]
    # ... and nothing of it is left now
    assert not (rooted / "uploads" / "user" / job_id).exists()
    assert [p for p in rooted.rglob("*") if p.is_file()] == []
    assert any("USER-UPLOAD" in c for c in _indexed())


@pytest.mark.parametrize("failure", ["run_raises", "every_item_fails"])
async def test_staging_is_removed_when_the_upload_job_fails(
    client, keyed, rooted, monkeypatch, staged_at_job_end, failure
):
    async def _boom(*args, **kwargs):
        raise RuntimeError("it failed")

    # the run as a whole raising, or each item failing inside a run that returns
    target = (
        (app.state.ingestor, "ingest_manifest") if failure == "run_raises"
        else (app.state.ingestor._pipeline, "ingest")
    )
    monkeypatch.setattr(*target, _boom)

    r = await upload_text(client, "text", headers=_h("user"))

    assert r.status_code == 202, r.text
    job_id = r.json()["job_id"]
    assert (await app.state.job_store.get(job_id)).status == FAILED
    assert len(staged_at_job_end[job_id]) == 1
    assert [p for p in rooted.rglob("*") if p.is_file()] == []


async def test_staging_is_removed_when_the_job_is_never_handed_off(
    client, keyed, rooted, monkeypatch
):
    """An error between staging and the hand-off to the background job ends the
    job (the lifecycle scope fails the row); the staged files go with it."""
    def _boom(request):
        raise RuntimeError("no collection store")

    monkeypatch.setattr(documents, "get_collection_store", _boom)

    with pytest.raises(RuntimeError, match="no collection store"):
        await upload_text(client, "text", headers=_h("user"))

    (job,) = _jobs()
    assert job.status == FAILED
    assert [p for p in rooted.rglob("*") if p.is_file()] == []


async def test_a_rejected_upload_still_leaves_nothing_staged(client, keyed, rooted, monkeypatch):
    monkeypatch.setattr(settings, "max_document_bytes", 8)
    r = await client.post(
        "/v1/ingest/upload",
        files=[("files", ("ok.txt", b"tiny", "text/plain")),
               ("files", ("big.txt", b"x" * 64, "text/plain"))],
        headers=_h("user"),
    )
    assert r.status_code == 413, r.text
    assert [p for p in rooted.rglob("*") if p.is_file()] == []


async def test_removal_failure_is_logged_and_does_not_fail_the_job(
    client, keyed, rooted, monkeypatch, caplog
):
    def _denied(path):
        raise PermissionError("read-only staging")

    monkeypatch.setattr(documents.shutil, "rmtree", _denied)
    with caplog.at_level("WARNING", logger=documents.log.name):
        r = await upload_text(client, "text", headers=_h("user"))

    assert r.status_code == 202, r.text
    assert (await app.state.job_store.get(r.json()["job_id"])).status == COMPLETED
    assert any("could not remove its upload staging dir" in rec.getMessage()
               for rec in caplog.records)


# --------------------------------------------------------------------------- #
# 5. what a user does keeps working
# --------------------------------------------------------------------------- #


async def test_one_users_upload_is_not_reachable_by_another_users_path_ingest(
    client, keyed, rooted, staged_at_job_end
):
    """The two halves together, end to end: one caller uploads; another caller
    names the ingest root; nothing of the first caller's reaches the second."""
    r = await upload_text(client, "USER-UPLOAD document text", headers=_h("user"))
    assert r.status_code == 202, r.text

    r = await client.post("/v1/ingest", json={"source": str(rooted)}, headers=_h("other"))
    assert r.status_code == 403, r.text

    tenants = {c.metadata.get("tenant_id") for c in app.state.text_index._chunks}
    assert tenants == {"user"}
    assert len(_jobs()) == 1  # the upload's; the refused call made none
