"""Generate the Go authenticator's decision table from the PYTHON code.

Every row is one call of ``ragstack.api.security._authenticate`` (the body of
the ``resolve_principal`` dependency) under one configuration, one user-store
state and one pair of credential headers. Nothing in security.py or in the
identity layer is reimplemented here: the settings object is the real one with
its attributes set, the bearer provider is the real ``BvbrcSignedToken`` behind
the real ``CachingIdentityProvider`` (its HTTP client replaced by an
``httpx.MockTransport`` that serves the committed test public key, or fails),
and the user store is a fake with ``get`` / ``upsert_seen`` holding real
``UserRecord`` rows, or raising.

The Go test (decisions_test.go) rebuilds each row's situation and requires
the same status, detail and principal, except for the rows it names as
deliberate fail-closed differences.

Header values are given as Python hands them to security.py: a ``str`` with
one character per header byte (Starlette decodes latin-1), ``None`` for an
absent or empty header (FastAPI's APIKeyHeader). Bearer tokens are never
written into the output: a row names a vector of
contracts/fixtures/identity/bvbrc/vectors.json, or a payload that both sides
sign with the committed TEST-ONLY key (PKCS#1 v1.5 signatures are
deterministic). The API keys are placeholders that exist only here.

Usage (from the repository root, with NO tenant environment and from a
directory without a .env file)::

    cd "$(mktemp -d)" && env -i PATH="$PATH" PYTHONPATH=<repo>/python \
        /rag/envs/ragstack/bin/python \
        <repo>/go/internal/tenantapi/authn/testdata/gen_decisions.py \
        <repo>/contracts/fixtures/identity/bvbrc \
        <repo>/go/internal/tenantapi/authn/testdata/decisions.json
"""
from __future__ import annotations

import asyncio
import json
import os
import sys
import time as real_time
import types
from typing import Any

import httpx
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding
from fastapi import HTTPException

from ragstack.api import security
from ragstack.config import settings
from ragstack.identity import bvbrc as bvbrc_mod
from ragstack.identity import cache as cache_mod
from ragstack.identity import factory
from ragstack.identity.bvbrc import BvbrcSignedToken
from ragstack.identity.cache import CachingIdentityProvider
from ragstack import user_store
from ragstack.user_store import UserRecord

FIXTURES, OUT = sys.argv[1], sys.argv[2]
VECTORS = json.load(open(os.path.join(FIXTURES, "vectors.json")))
PUBLIC_KEY = open(os.path.join(FIXTURES, "public_key.json"), "rb").read()
SIGNING_KEY = serialization.load_pem_private_key(
    open(os.path.join(FIXTURES, "test-signing-key.pem"), "rb").read(), password=None
)
NOW = VECTORS["now"]
SUBJECT_URL = VECTORS["signing_subject_url"]
ALICE = "bvbrc:alice@patricbrc.org"

# Placeholder keys. A and B are mapped, C is configured but unmapped, D has a
# tenant and no role, M appears in the maps only (not in API_KEYS).
KEYS = {
    "A": "test-key-alpha-000001",
    "B": "test-key-bravo-000002",
    "C": "test-key-charlie-0003",
    "D": "test-key-delta-000004",
    "M": "test-key-maponly-0005",
}
A, B, C, D, M = (KEYS[k] for k in "ABCDM")

_KEYED = {
    "api_keys": [A, B, C, D, A],
    "api_key_tenants": {A: "svc-a", B: "svc-b", D: "svc-d", M: "svc-m"},
    "api_key_roles": {A: "admin", B: "researcher", M: "admin"},
}
_NOKEYS: dict[str, Any] = {"api_keys": [], "api_key_tenants": {}, "api_key_roles": {}}

CONFIGS: dict[str, dict[str, Any]] = {
    "keyless_user": {**_NOKEYS, "default_role": "user", "identity_provider": "none", "admin_subjects": []},
    "keyless_admin": {**_NOKEYS, "default_role": "admin", "identity_provider": "none", "admin_subjects": [ALICE]},
    "keyless_researcher": {**_NOKEYS, "default_role": "researcher", "identity_provider": "none", "admin_subjects": []},
    "keyed": {**_KEYED, "default_role": "user", "identity_provider": "none", "admin_subjects": [ALICE]},
    "keyed_default_admin": {**_KEYED, "default_role": "admin", "identity_provider": "none", "admin_subjects": []},
    "bvbrc_keyed": {**_KEYED, "default_role": "user", "identity_provider": "bvbrc", "admin_subjects": [ALICE]},
    "bvbrc_keyed_default_admin": {
        **_KEYED, "default_role": "admin", "identity_provider": " BVBRC ",
        "admin_subjects": ["bvbrc:bob@patricbrc.org", "oidc:alice@patricbrc.org"],
    },
    "bvbrc_keyless": {**_NOKEYS, "default_role": "researcher", "identity_provider": "bvbrc", "admin_subjects": []},
    "bvbrc_keyed_keyserver_down": {
        **_KEYED, "default_role": "user", "identity_provider": "bvbrc", "admin_subjects": [ALICE],
        "key_server": "down",
    },
}


def _svc(subject: str, disabled: bool) -> dict[str, Any]:
    return {"subject": subject, "kind": "service", "disabled": disabled}


STORES: dict[str, Any] = {
    "empty": [],
    "accounts_enabled": [_svc("svc-a", False), _svc("svc-b", False), {"subject": "default", "kind": "human"}],
    "svc_a_disabled": [_svc("svc-a", True)],
    "svc_a_human_disabled": [{"subject": "svc-a", "kind": "human", "disabled": True}],
    "default_and_svc_d_disabled": [_svc("default", True), _svc("svc-d", True), _svc("svc-m", True)],
    "alice_admin": [{"subject": ALICE, "issuer": "bvbrc", "role": "admin"}],
    "alice_Admin_wrong_case": [{"subject": ALICE, "issuer": "bvbrc", "role": "Admin"}],
    "alice_user_svc_b_disabled": [{"subject": ALICE, "issuer": "bvbrc", "role": "user"}, _svc("svc-b", True)],
    "alice_admin_row_is_disabled_service": [
        {"subject": ALICE, "issuer": "bvbrc", "role": "admin", "kind": "service", "disabled": True}
    ],
    "error": "error",
}


def _payload(un: str = "alice@patricbrc.org", expiry: str = "4102444800") -> str:
    return (
        f"un={un}|tokenid=11111111-2222-3333-4444-555555555555|expiry={expiry}|"
        f"client_id={un}|token_type=Bearer|realm=patricbrc.org|SigningSubject={SUBJECT_URL}"
    )


# A token is {"vector": name} or {"sign": payload}; "pre"/"post" wrap it.
def _tok(vector: str | None = None, sign: str | None = None, pre: str = "", post: str = "") -> dict[str, Any]:
    t: dict[str, Any] = {"pre": pre, "post": post}
    if vector is not None:
        t["vector"] = vector
    if sign is not None:
        t["sign"] = sign
    return t


def _literal(text: str) -> dict[str, Any]:
    return {"pre": text, "post": ""}


CREDS: dict[str, dict[str, Any]] = {"none": {}}
for name, key in KEYS.items():
    CREDS[f"key_{name}"] = {"key": key}
CREDS.update(
    {
        "key_unknown": {"key": "test-key-unknown-9999"},
        "key_A_truncated": {"key": A[:-1]},
        "key_A_extended": {"key": A + "x"},
        "key_A_uppercased": {"key": A.upper()},
        "key_non_ascii": {"key": "k\xe9y"},
        "key_A_non_ascii_suffix": {"key": A + "\xe9"},
        "auth_raw": {"auth": _tok("valid")},
        "auth_bearer": {"auth": _tok("valid", pre="Bearer ")},
        "auth_bearer_case_spaces": {"auth": _tok("valid", pre="bEaReR   ")},
        "auth_bearer_no_space": {"auth": _tok("valid", pre="Bearer")},
        "auth_bearer_tab": {"auth": _tok("valid", pre="Bearer\t")},
        "auth_nbsp_suffix": {"auth": _tok("valid", post="\xa0")},
        "auth_word_bearer_only": {"auth": _literal("Bearer")},
        "auth_basic": {"auth": _literal("Basic dGVzdDp0ZXN0")},
        "auth_signed_expiry_inf": {"auth": _tok(sign=_payload(expiry="inf"))},
        "auth_signed_expiry_1e400": {"auth": _tok(sign=_payload(expiry="1e400"))},
        "auth_signed_expiry_nan": {"auth": _tok(sign=_payload(expiry="nan"))},
        "auth_signed_expiry_hex": {"auth": _tok(sign=_payload(expiry="0x1p40"))},
        "auth_signed_expiry_underscores": {"auth": _tok(sign=_payload(expiry="4_102_444_800"))},
        "auth_signed_expiry_fraction": {"auth": _tok(sign=_payload(expiry="4102444800.75"))},
        "auth_signed_expiry_huge": {"auth": _tok(sign=_payload(expiry="1e300"))},
        "auth_signed_non_ascii_un": {"auth": _tok(sign=_payload(un="renée@patricbrc.org"))},
        "auth_signed_colon_un": {"auth": _tok(sign=_payload(un="a:b@patricbrc.org"))},
        "both_A_valid": {"key": A, "auth": _tok("valid", pre="Bearer ")},
        "both_unknown_valid": {"key": "test-key-unknown-9999", "auth": _tok("valid")},
        "both_non_ascii_key_valid": {"key": "k\xe9y", "auth": _tok("valid")},
        "both_A_expired": {"key": A, "auth": _tok("expired")},
        "both_A_garbage": {"key": A, "auth": _literal("garbage")},
        "both_A_word_bearer_only": {"key": A, "auth": _literal("Bearer")},
    }
)
for vec in VECTORS["vectors"]:
    if "allowlist" in vec or "now" in vec:
        continue  # per-vector overrides: replayed by the identity package
    CREDS[f"vector_{vec['name']}"] = {"auth": _tok(vec["name"])}


def _sign(payload: str) -> str:
    sig = SIGNING_KEY.sign(payload.encode("utf-8"), padding.PKCS1v15(), hashes.SHA1())
    return f"{payload}|sig={sig.hex()}"


def _header(tok: dict[str, Any] | None) -> str | None:
    """The Authorization value as security.py receives it."""
    if tok is None:
        return None
    body = ""
    if "vector" in tok:
        body = next(v["token"] for v in VECTORS["vectors"] if v["name"] == tok["vector"])
    elif "sign" in tok:
        body = _sign(tok["sign"])
    # the wire carries UTF-8; Starlette decodes each byte as latin-1
    wire = body.encode("utf-8").decode("latin-1")
    value = tok["pre"] + wire + tok["post"]
    return value or None


class FakeStore:
    def __init__(self, state: Any) -> None:
        self.fail = state == "error"
        self.rows = {} if self.fail else {r["subject"]: UserRecord(**r) for r in state}

    async def get(self, subject: str) -> UserRecord | None:
        if self.fail:
            raise RuntimeError("user store is down")
        return self.rows.get(subject)

    async def upsert_seen(self, subject: str, issuer: str, email: str = "", display_name: str = "") -> None:
        if self.fail:
            raise RuntimeError("user store is down")


def _key_server(down: bool) -> httpx.AsyncClient:
    def handler(request: httpx.Request) -> httpx.Response:
        if down:
            raise httpx.ConnectError("key server is down", request=request)
        return httpx.Response(200, content=PUBLIC_KEY, headers={"content-type": "application/json"})

    return httpx.AsyncClient(transport=httpx.MockTransport(handler))


async def _one(cfg: dict[str, Any], store: Any, cred: dict[str, Any]) -> dict[str, Any]:
    for field in ("api_keys", "api_key_tenants", "api_key_roles", "default_role", "identity_provider", "admin_subjects"):
        setattr(settings, field, cfg[field])
    security.reset_disabled_cache()
    security.reset_role_cache()
    security._upsert_last.clear()
    user_store.set_user_store(FakeStore(store))
    if cfg["identity_provider"].strip().lower() == "bvbrc":
        inner = BvbrcSignedToken(
            allowlist=tuple(settings.identity_issuer_allowlist),
            http_client=_key_server(cfg.get("key_server") == "down"),
            key_ttl=float(settings.identity_key_cache_ttl_seconds),
        )
        factory.set_identity_provider(
            CachingIdentityProvider(inner, ttl=float(settings.identity_cache_ttl_seconds))
        )
    else:
        factory.reset_identity_provider()
    try:
        p = await security._authenticate(cred.get("key") or None, _header(cred.get("auth")))
    except HTTPException as exc:
        return {"status": exc.status_code, "detail": exc.detail}
    except Exception as exc:  # noqa: BLE001 — an unhandled error is a 500 at the API
        return {"status": 500, "detail": f"unhandled {type(exc).__name__}"}
    finally:
        await security.drain_profile_upserts()
    return {
        "status": 200,
        "tenant": p.tenant,
        "role": p.role,
        "issuer": p.issuer,
        "subject": p.subject,
        "token_id": p.token_id or "",
        "token_exp": p.token_exp or 0,
        "has_token": bool(p.token),
    }


async def main() -> None:
    # Pin the wall clock the verifier and the identity cache read to the
    # fixture's `now`; monotonic time stays real.
    shim = types.SimpleNamespace(time=lambda: float(NOW), monotonic=real_time.monotonic)
    bvbrc_mod.time = shim  # type: ignore[assignment]
    cache_mod.time = shim  # type: ignore[assignment]
    assert list(settings.identity_issuer_allowlist) == VECTORS["allowlist"], "allowlist default drifted"

    expectations: list[dict[str, Any]] = []
    index: dict[str, int] = {}
    # table[config][store] = one expectation index per credential, in the
    # order of the three *_order lists.
    table: list[list[list[int]]] = []
    for cfg in CONFIGS.values():
        per_config: list[list[int]] = []
        for store in STORES.values():
            per_store: list[int] = []
            for cred in CREDS.values():
                got = await _one(cfg, store, cred)
                key = json.dumps(got, sort_keys=True)
                if key not in index:
                    index[key] = len(expectations)
                    expectations.append(got)
                per_store.append(index[key])
            per_config.append(per_store)
        table.append(per_config)
    head = {
        "generated_by": "go/internal/tenantapi/authn/testdata/gen_decisions.py",
        "now": NOW,
        "signing_subject_url": SUBJECT_URL,
        "configs": CONFIGS,
        "stores": STORES,
        "credentials": CREDS,
        "config_order": list(CONFIGS),
        "store_order": list(STORES),
        "credential_order": list(CREDS),
        "expectations": expectations,
    }
    text = json.dumps(head, indent=1, ensure_ascii=True)[:-2] + ',\n "table": [\n'
    text += ",\n".join(
        "  [\n" + ",\n".join("   " + json.dumps(per_store, separators=(",", ":")) for per_store in per_config) + "\n  ]"
        for per_config in table
    )
    text += "\n ]\n}\n"
    json.loads(text)
    with open(OUT, "w", encoding="utf-8") as fh:
        fh.write(text)
    rows = [[0, 0, 0, i] for per_config in table for per_store in per_config for i in per_store]
    by_status: dict[int, int] = {}
    for r in rows:
        s = expectations[r[3]]["status"]
        by_status[s] = by_status.get(s, 0) + 1
    print(f"{len(rows)} rows, {len(expectations)} distinct outcomes, by status {dict(sorted(by_status.items()))}")


asyncio.run(main())
