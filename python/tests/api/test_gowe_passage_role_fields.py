"""#1061 on the GoWe ingest path: a collection with a passage prefix or an
output dimension is dispatched when, and only when, the registered workflow
names a tools image that applies them (v1.6.27 or later).

The API's scatter workflow already binds ``collection_id``/``registry`` to
``ingest_shard.py --collection-id``, and that tool reads the fields from the
entry it resolves; the gate is the image. The submission itself is unchanged:
no new workflow input, so a collection that sets neither field submits
exactly what it submitted before.

In-memory doubles and a fake engine (``tests/api/test_ingest_gowe_path``); no
store, no network.
"""
from __future__ import annotations

import pytest

from ragstack.api.main import app
from ragstack.embed_input import EmbedInputPolicy
from tests.api.test_chunk_cap_status import (  # noqa: F401 — fixtures
    _cleanup,
    principals,
)
from tests.api.test_ingest_gowe_path import (  # noqa: F401 — the `gowe` fixture
    AUTH,
    SUBJECT,
    _upload,
    gowe,
)
from tests.api.test_structure_markers_api import UNWIRED, _shipped_scatter

CAPABLE = "ragstack-tools-v1.6.27-b1.sif"
#: The newest tools tag WITHOUT the role-field tooling, and the one the tree pins today.
OLDER = ["ragstack-tools-v1.6.26-b1.sif", "ragstack-tools-v1.6.24-b1.sif", "ragstack-worker.sif"]
ENDPOINTS = ["upload", "reference"]
ROLES = [{"passage_prefix": "passage: "}, {"output_dim": 2},
         {"passage_prefix": "passage: ", "output_dim": 2}]


def _set_roles(monkeypatch, **kw) -> None:
    entry = app.state.collections.resolve("lib1")
    monkeypatch.setattr(entry, "input_policy", EmbedInputPolicy(**kw))


async def _ingest(client, endpoint: str):
    if endpoint == "upload":
        return (await _upload(client, "a.pdf")).status_code, 202
    r = await client.post("/v1/ingest", headers=AUTH, json={
        "source": f"ws:///{SUBJECT}/home/papers/x.pdf", "collection": "lib1"})
    return r.status_code, 200


@pytest.mark.parametrize("roles", ROLES, ids=["prefix", "dim", "both"])
@pytest.mark.parametrize("image", OLDER)
@pytest.mark.parametrize("endpoint", ENDPOINTS)
async def test_an_older_image_is_refused_before_any_submission(
    client, gowe, monkeypatch, endpoint, image, roles  # noqa: F811
) -> None:
    """MUTATION: drop the gate call from either endpoint → submitted → fails."""
    monkeypatch.setattr(gowe["backend"], "workflow_cwl", _shipped_scatter(image))
    _set_roles(monkeypatch, **roles)
    status, _ok = await _ingest(client, endpoint)
    assert status == 422
    assert not gowe["engine"].submissions
    assert not gowe["store"].calls.get("next_version"), "a refusal must not burn a version"


@pytest.mark.parametrize("roles", ROLES, ids=["prefix", "dim", "both"])
@pytest.mark.parametrize("endpoint", ENDPOINTS)
async def test_a_capable_image_is_dispatched_with_the_inputs_of_a_plain_collection(
    client, gowe, monkeypatch, endpoint, roles  # noqa: F811
) -> None:
    """The role collection's submission carries the same input KEYS as a
    plain collection's, ``collection_id`` among them (what ingest_shard
    resolves the fields from): nothing new travels on the submission."""
    monkeypatch.setattr(gowe["backend"], "workflow_cwl", _shipped_scatter(CAPABLE))
    status, ok = await _ingest(client, endpoint)
    assert status == ok
    plain = gowe["engine"].submissions[-1]["inputs"]
    _set_roles(monkeypatch, **roles)
    status, ok = await _ingest(client, endpoint)
    assert status == ok, "a capable image must be dispatched"
    role = gowe["engine"].submissions[-1]["inputs"]
    assert role["collection_id"] == "lib1"
    assert set(role) == set(plain)
    differ = {k for k in plain if plain[k] != role[k]}
    assert differ <= {"version", "job_id", "pdfs"}, differ


@pytest.mark.parametrize("endpoint", ENDPOINTS)
async def test_an_unwired_embed_workflow_is_refused(
    client, gowe, monkeypatch, endpoint  # noqa: F811
) -> None:
    monkeypatch.setattr(gowe["backend"], "workflow_cwl",
                        UNWIRED.replace("ragstack-tools-v1.6.23-b1.sif", CAPABLE))
    _set_roles(monkeypatch, output_dim=2)
    status, _ok = await _ingest(client, endpoint)
    assert status == 422
    assert not gowe["engine"].submissions


async def test_the_refusal_names_the_image(client, gowe, monkeypatch) -> None:  # noqa: F811
    image = "ragstack-tools-v1.6.24-b1.sif"
    monkeypatch.setattr(gowe["backend"], "workflow_cwl", _shipped_scatter(image))
    _set_roles(monkeypatch, passage_prefix="passage: ")
    r = await _upload(client, "a.pdf")
    assert r.status_code == 422
    detail = r.json()["detail"]
    assert image in detail and "v1.6.27" in detail and "embedding_passage_prefix" in detail


@pytest.mark.parametrize("endpoint", ENDPOINTS)
async def test_query_fields_only_are_dispatched_on_any_image(
    client, gowe, monkeypatch, endpoint  # noqa: F811
) -> None:
    monkeypatch.setattr(gowe["backend"], "workflow_cwl",
                        _shipped_scatter("ragstack-tools-v1.6.24-b1.sif"))
    _set_roles(monkeypatch, query_prefix="query: ")
    status, ok = await _ingest(client, endpoint)
    assert status == ok and gowe["engine"].submissions
