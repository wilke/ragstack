"""Auth, CORS, and production-settings security tests."""
import logging

import pytest

from ragstack.api import deps, security


@pytest.mark.asyncio
async def test_v1_open_when_no_keys_configured(client):
    # Default: no api_keys -> the data API is open (dev/tests).
    assert (await client.get("/v1/documents")).status_code == 200


@pytest.mark.asyncio
async def test_v1_requires_key_when_configured(client, monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", ["s3cret"])

    # Missing key -> 401.
    assert (await client.get("/v1/documents")).status_code == 401
    # Wrong key -> 401.
    bad = await client.get("/v1/documents", headers={"X-API-Key": "nope"})
    assert bad.status_code == 401
    # Valid key -> 200.
    ok = await client.get("/v1/documents", headers={"X-API-Key": "s3cret"})
    assert ok.status_code == 200


@pytest.mark.asyncio
async def test_health_stays_open_with_keys_configured(client, monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", ["s3cret"])
    assert (await client.get("/health")).status_code == 200


@pytest.mark.asyncio
async def test_cors_wildcard_does_not_allow_credentials(client):
    # The app is built with the default allowed_origins=["*"], which must not be
    # combined with credentialed CORS.
    resp = await client.get("/health", headers={"Origin": "http://evil.test"})
    assert resp.headers.get("access-control-allow-credentials") != "true"


def test_production_requires_api_keys_and_ingest_root(monkeypatch):
    monkeypatch.setattr(deps.settings, "require_durable_backends", True)
    monkeypatch.setattr(deps.settings, "api_keys", [])
    monkeypatch.setattr(deps.settings, "ingest_root", "")
    with pytest.raises(RuntimeError) as exc:
        deps._validate_production_settings()
    assert "api_keys" in str(exc.value)
    assert "ingest_root" in str(exc.value)


def test_production_settings_pass_when_set(monkeypatch, tmp_path):
    monkeypatch.setattr(deps.settings, "require_durable_backends", True)
    monkeypatch.setattr(deps.settings, "api_keys", ["k"])
    monkeypatch.setattr(deps.settings, "ingest_root", str(tmp_path))
    # The ACL database (users + shares) must be durable in production too (#243).
    monkeypatch.setattr(deps.settings, "user_store_backend", "sqlite")
    # Absolute: a relative sqlite path is refused under
    # require_durable_backends (two servers in one CWD would share it).
    monkeypatch.setattr(deps.settings, "user_store_path", "/tmp/rs-test-users.db")
    # The collection registry must be durable too: it backs the atomic
    # MAX_COLLECTIONS reservation, which silently degrades to a per-process
    # count without somewhere to write (#286).
    monkeypatch.setattr(deps.settings, "collection_store_backend", "sqlite")
    monkeypatch.setattr(deps.settings, "collection_store_path", "/tmp/rs-test-colls.db")
    deps._validate_production_settings()  # must not raise


def test_production_requires_durable_acl_store(monkeypatch, tmp_path):
    # Everything else set, but an in-memory ACL store would lose every owner row
    # and share on restart — refuse to boot (#243).
    monkeypatch.setattr(deps.settings, "require_durable_backends", True)
    monkeypatch.setattr(deps.settings, "api_keys", ["k"])
    monkeypatch.setattr(deps.settings, "ingest_root", str(tmp_path))
    monkeypatch.setattr(deps.settings, "user_store_backend", "memory")
    with pytest.raises(RuntimeError, match="user_store_backend"):
        deps._validate_production_settings()


def test_dev_skips_production_validation(monkeypatch):
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "api_keys", [])
    monkeypatch.setattr(deps.settings, "ingest_root", "")
    deps._validate_production_settings()  # must not raise


# --- DOI enrichment: ON by default, warned about — never refused — at boot (#634)


def _doi_warnings(caplog) -> list[str]:
    return [
        r.getMessage()
        for r in caplog.records
        if r.levelno == logging.WARNING and "DOI" in r.getMessage()
    ]


def test_doi_enrichment_ships_on():
    """The minimum metadata contract: the shipped default is ON. (The test
    harness pins the live ``settings`` off — see tests/conftest.py — so this is
    asserted on the model, not on the environment.)"""
    from ragstack.config import Settings

    assert Settings.model_fields["doi_enrichment_enabled"].default is True


def test_the_harness_never_builds_a_doi_enricher():
    """Proof that the default flip cannot make the in-process suite call
    Crossref: under the harness the enricher is never built."""
    assert deps.settings.doi_enrichment_enabled is False
    assert deps._build_doi_enricher(None) is None  # type: ignore[arg-type]


@pytest.mark.parametrize("durable", [False, True])
def test_boot_warns_when_doi_enrichment_is_off(monkeypatch, caplog, tmp_path, durable):
    monkeypatch.setattr(deps.settings, "require_durable_backends", durable)
    monkeypatch.setattr(deps.settings, "api_keys", ["k"])
    monkeypatch.setattr(deps.settings, "ingest_root", str(tmp_path))
    monkeypatch.setattr(deps.settings, "user_store_backend", "sqlite")
    monkeypatch.setattr(deps.settings, "user_store_path", "/tmp/rs-test-users.db")
    monkeypatch.setattr(deps.settings, "collection_store_backend", "sqlite")
    monkeypatch.setattr(deps.settings, "collection_store_path", "/tmp/rs-test-colls.db")
    monkeypatch.setattr(deps.settings, "doi_enrichment_enabled", False)
    with caplog.at_level(logging.WARNING):
        deps._validate_production_settings()  # a warning, never a refusal
    msgs = _doi_warnings(caplog)
    assert len(msgs) == 1, msgs
    assert "DOI_ENRICHMENT_ENABLED=false" in msgs[0]
    assert "air-gapped" in msgs[0]


def test_boot_warns_when_doi_enrichment_has_no_mailto(monkeypatch, caplog):
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "doi_enrichment_enabled", True)
    monkeypatch.setattr(deps.settings, "doi_enrichment_mailto", "")
    with caplog.at_level(logging.WARNING):
        deps._validate_production_settings()
    msgs = _doi_warnings(caplog)
    assert len(msgs) == 1, msgs
    assert "DOI_ENRICHMENT_MAILTO" in msgs[0]


def test_boot_is_quiet_about_doi_enrichment_when_fully_configured(monkeypatch, caplog):
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "doi_enrichment_enabled", True)
    monkeypatch.setattr(deps.settings, "doi_enrichment_mailto", "ops@example.org")
    with caplog.at_level(logging.WARNING):
        deps._validate_production_settings()
    assert _doi_warnings(caplog) == []


# --- ingest_root: request-time gate + boot-time shape check ------------------ #


@pytest.mark.usefixtures("path_ingest_admin")
@pytest.mark.asyncio
async def test_ingest_disabled_without_ingest_root(client, monkeypatch):
    """The real exposure: with no ingest_root, POST /v1/ingest must not run.

    This is the keyless shape that actually runs on the fleet (DEFAULT_ROLE=admin,
    no API_KEYS), where an accepted job recursively reads the server filesystem
    and makes it retrievable. The gate has to be on the request; a boot-time
    policy keyed off api_keys lets exactly this configuration sail through.
    """
    monkeypatch.setattr(deps.settings, "ingest_root", "")
    monkeypatch.setattr(security.settings, "api_keys", [])  # keyless, wide open

    resp = await client.post("/v1/ingest", json={"source": "/etc"})

    assert resp.status_code == 503
    assert "INGEST_ROOT" in resp.json()["detail"]


@pytest.mark.asyncio
async def test_ingest_disabled_for_authenticated_caller_too(client, monkeypatch):
    # Same gate with auth on: a valid admin key does not buy an unconfined read.
    monkeypatch.setattr(deps.settings, "ingest_root", "")
    monkeypatch.setattr(security.settings, "api_keys", ["s3cret"])
    monkeypatch.setattr(security.settings, "api_key_roles", {"s3cret": "admin"})

    resp = await client.post(
        "/v1/ingest", json={"source": "/etc"}, headers={"X-API-Key": "s3cret"}
    )
    assert resp.status_code == 503


@pytest.mark.usefixtures("path_ingest_admin")
@pytest.mark.asyncio
async def test_ingest_accepted_when_ingest_root_set(client, monkeypatch, tmp_path):
    # The gate is exactly the empty root — a configured one still ingests.
    doc = tmp_path / "doc.txt"
    doc.write_text("hello " * 40, encoding="utf-8")
    monkeypatch.setattr(deps.settings, "ingest_root", str(tmp_path))

    resp = await client.post("/v1/ingest", json={"source": str(doc)})
    assert resp.status_code == 200
    assert resp.json()["status"] == "accepted"


def test_unset_ingest_root_warns_but_boots(monkeypatch, caplog):
    # No hard fail: an unset root disables ingest (503) instead of bricking a
    # deployment that never ingests — but it must be visible at boot.
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "api_keys", ["k"])
    monkeypatch.setattr(deps.settings, "ingest_root", "")
    with caplog.at_level(logging.WARNING):
        deps._validate_production_settings()  # must not raise
    assert any("ingest_root is unset" in r.message for r in caplog.records)


def test_filesystem_root_as_ingest_root_rejected(monkeypatch):
    # "/" satisfies non-emptiness while confining nothing — refuse it, so a boot
    # complaint about ingest_root can't be "fixed" by disabling the guard.
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "ingest_root", "/")
    with pytest.raises(RuntimeError, match="confines nothing"):
        deps._validate_production_settings()


def test_traversal_to_filesystem_root_rejected(monkeypatch):
    # ...including a root that only *resolves* to "/".
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "ingest_root", "/srv/..")
    with pytest.raises(RuntimeError, match="confines nothing"):
        deps._validate_production_settings()


def test_missing_ingest_root_directory_rejected(monkeypatch, tmp_path):
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "ingest_root", str(tmp_path / "nope"))
    with pytest.raises(RuntimeError, match="not an existing directory"):
        deps._validate_production_settings()


def test_file_as_ingest_root_rejected(monkeypatch, tmp_path):
    f = tmp_path / "corpus.txt"
    f.write_text("x", encoding="utf-8")
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "ingest_root", str(f))
    with pytest.raises(RuntimeError, match="not an existing directory"):
        deps._validate_production_settings()


def test_durable_still_requires_an_ingest_root(monkeypatch):
    # Unchanged pre-existing policy: the production marker demands one be set.
    # (Distinct from the request-time gate above — this one refuses to boot.)
    monkeypatch.setattr(deps.settings, "require_durable_backends", True)
    monkeypatch.setattr(deps.settings, "api_keys", ["k"])
    monkeypatch.setattr(deps.settings, "ingest_root", "")
    with pytest.raises(RuntimeError, match="require_durable_backends is set"):
        deps._validate_production_settings()


def test_production_requires_a_durable_collection_registry(monkeypatch, tmp_path):
    """The collection registry backs the atomic MAX_COLLECTIONS reservation
    (#286). A json store with nowhere to write cannot hold one, so the cap
    silently degrades to a per-process count of the in-memory registry — blind to
    sibling workers and to the concurrent creates it exists to bound. That
    degradation is invisible except in a per-create log line, so it must not be
    reachable in production. This is also the SHIPPED DEFAULT
    (collection_store_backend='json', collections_file='')."""
    monkeypatch.setattr(deps.settings, "require_durable_backends", True)
    monkeypatch.setattr(deps.settings, "api_keys", ["k"])
    monkeypatch.setattr(deps.settings, "ingest_root", str(tmp_path))
    monkeypatch.setattr(deps.settings, "user_store_backend", "sqlite")
    monkeypatch.setattr(deps.settings, "user_store_path", "/tmp/rs-test-users.db")
    monkeypatch.setattr(deps.settings, "collection_store_backend", "json")
    monkeypatch.setattr(deps.settings, "collections_file", "")
    monkeypatch.setattr(deps.settings, "collections_json", "")
    with pytest.raises(RuntimeError, match="COLLECTIONS_FILE"):
        deps._validate_production_settings()

    # A configured file is enough — the json backend is durable once it has one.
    monkeypatch.setattr(deps.settings, "collections_file", str(tmp_path / "c.json"))
    deps._validate_production_settings()  # must not raise
