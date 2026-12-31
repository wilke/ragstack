"""``observability.redact``: the public form of an endpoint URL and the
sanitised form of text taken from an upstream answer."""
from __future__ import annotations

import base64

import pytest

from ragstack.observability.redact import (
    REDACTED,
    UPSTREAM_TEXT_MAX_CHARS,
    URL_PLACEHOLDER,
    credential_values,
    public_url,
    upstream_text,
)


@pytest.mark.parametrize(
    ("raw", "shown"),
    [
        ("", ""),
        ("http://host:9005", "http://host:9005"),
        ("http://host:9005/v1/", "http://host:9005/v1/"),
        ("http://user:pw@Host.Example:09005/v1", "http://host.example:9005/v1"),
        ("http://host:9005/v1?api_key=FAKEKEY123", "http://host:9005/v1"),
        ("http://host:9005/v1#frag", "http://host:9005/v1"),
        ("bolt://neo4j:fake-pw@graph:7687", "bolt://graph:7687"),
        ("http://a:1@h1:1,http://h2:2?k=v", "http://h1:1,http://h2:2"),
        ("http://[::1]:6333?x=y", "http://[::1]:6333"),
        ("user:pw@host", URL_PLACEHOLDER),
        ("localhost:6333", "localhost:6333"),
    ],
)
def test_endpoint_urls_are_shown_without_userinfo_or_query(raw, shown):
    assert public_url(raw) == shown


def test_credential_values_cover_secret_settings_and_url_parts():
    values = credential_values(
        {
            "openai_api_key": "sk-fake-1",
            "api_keys": ["fake-key-a"],
            "api_key_roles": {"fake-key-b": "admin"},
            "postgres_dsn": "postgresql://svc:fake-dsn-pw@db/x",
            "qdrant_url": "http://qdrant:6333/?api_key=FAKEQUERYKEY",
            "llm_model": "not-a-secret",
            "top_k": 10,
        }
    )
    for v in ("sk-fake-1", "fake-key-a", "fake-key-b", "fake-dsn-pw", "svc:fake-dsn-pw", "FAKEQUERYKEY"):
        assert v in values
    assert "not-a-secret" not in values and "admin" not in values
    assert values == sorted(values, key=lambda s: (-len(s), s))


def test_probe_detail_is_bounded_and_printable():
    text = "fail\x00\x1b[2J‮" + "z" * 1000 + "\nnext"
    out = upstream_text(text, credentials=[])
    assert len(out) <= UPSTREAM_TEXT_MAX_CHARS
    assert out.isprintable()
    assert "‮" not in out and "\x1b" not in out


@pytest.mark.parametrize(
    "form",
    [
        "fake-credential-77",
        "fake%2Bcredential",
        base64.b64encode(b"fake-credential-77").decode(),
        "Bearer fake-credential-77",
    ],
)
def test_upstream_text_replaces_every_form_of_a_credential(form):
    creds = ["fake-credential-77", "fake+credential"]
    out = upstream_text(f"upstream echoed {form} back", credentials=creds)
    assert "credential" not in out.replace(REDACTED, "")
    assert REDACTED in out


def test_upstream_text_reduces_urls_to_their_public_form():
    out = upstream_text("see http://u:pw@h:1/p?token=abc for details", credentials=[])
    assert out == "see http://h:1/p for details"
