"""Text the API places in a response about another system.

Two helpers, one rule: what a response says about an endpoint or an upstream
answer is composed here, from the server's own vocabulary; the full text
(raw URL, client-library message, upstream body) belongs in the server log.

* :func:`public_url` — the one form in which a configured endpoint URL is
  shown: ``scheme://host[:port]/path``, never userinfo, query or fragment.
  Used by the admin routes, which may name the host of an endpoint they
  report on.
* :func:`upstream_text` — a string that came from elsewhere (an upstream
  ``/ready`` answer, a reranker's readiness line) made fit for an admin body:
  control and format characters dropped, every configured credential
  replaced (as is, URL-encoded, base64, ``Basic``/``Bearer`` header forms),
  every URL in it reduced to :func:`public_url`, bounded in length.

Both mirror the Go tenant API (``internal/settings/urlredact.go`` and
``internal/tenantapi/httpapi/sanitise.go``) so the two implementations show
the same text.
"""

from __future__ import annotations

import base64
import re
import unicodedata
from collections.abc import Iterable
from functools import lru_cache
from typing import Any
from urllib.parse import parse_qsl, quote, quote_plus, urlsplit, urlunsplit

#: What a credential is replaced by.
REDACTED = "<REDACTED>"

#: What a URL that cannot be parsed into scheme://host is shown as.
URL_PLACEHOLDER = "<unparsable URL>"

#: The most of one upstream string kept in an admin body, in characters.
UPSTREAM_TEXT_MAX_CHARS = 200

#: The shortest userinfo name or query value of a configured URL treated as a
#: credential: shorter ones ("1", "on") are not credentials, and replacing them
#: in a text would only shred it. A secret setting and a URL password count at
#: any length.
MIN_CREDENTIAL_PART = 4

#: Anything in a text that looks like an absolute URL.
_URL_IN_TEXT = re.compile(r"[A-Za-z][A-Za-z0-9+.\-]*://[^\s\"'<>`]*")


def _public_one(raw: str) -> str:
    raw = raw.strip()
    if not raw:
        return raw
    try:
        parts = urlsplit(raw)
    except ValueError:
        return URL_PLACEHOLDER
    if not parts.scheme or not parts.netloc:
        # Not scheme://authority. Shown as is only when nothing in it can be
        # userinfo, a query or a fragment.
        return raw if not any(c in raw for c in "@?#") else URL_PLACEHOLDER
    has_userinfo = "@" in parts.netloc
    if not has_userinfo and "?" not in raw and "#" not in raw:
        return raw
    host = parts.netloc
    if has_userinfo:
        try:
            port = parts.port
        except ValueError:
            return URL_PLACEHOLDER
        host = (parts.hostname or "").lower()
        if ":" in host:
            host = f"[{host}]"
        if port is not None:
            host = f"{host}:{port}"
    return urlunsplit((parts.scheme, host, parts.path, "", ""))


def public_url(raw: str) -> str:
    """``raw`` as a response may show it: ``scheme://host[:port]/path``.

    * ``""`` stays ``""``; a comma-separated list is handled element by element;
    * a URL without userinfo, query or fragment is returned unchanged;
    * otherwise userinfo, query and fragment are removed (the host lower-cased
      and the port normalised when userinfo was present);
    * a value that does not parse, or is not ``scheme://authority`` yet carries
      ``@``, ``?`` or ``#``, is :data:`URL_PLACEHOLDER`.
    """
    if not raw:
        return raw
    if "," in raw:
        return ",".join(_public_one(p) for p in raw.split(","))
    return _public_one(raw)


# --------------------------------------------------------------------------- #
# Credentials
# --------------------------------------------------------------------------- #

#: Settings names that hold a secret value (strings, list elements, map keys).
_SECRET_SUFFIXES = ("_api_key", "_password", "_secret", "_token", "_dsn")
_SECRET_NAMES = frozenset({"api_keys", "api_key_tenants", "api_key_roles"})


def _is_secret_name(name: str) -> bool:
    return name in _SECRET_NAMES or name.endswith(_SECRET_SUFFIXES)


def _url_credentials(raw: str) -> Iterable[tuple[str, int]]:
    """``(value, minimum length)`` of every credential part of a URL value."""
    for one in raw.split(","):
        one = one.strip()
        if "://" not in one:
            continue
        try:
            parts = urlsplit(one)
            username, password = parts.username, parts.password
        except ValueError:
            continue
        if username:
            yield username, MIN_CREDENTIAL_PART
            if password is not None:
                yield password, 1
                yield f"{username}:{password}", 1
        if parts.query:
            yield parts.query, MIN_CREDENTIAL_PART
            for _, value in parse_qsl(parts.query, keep_blank_values=False):
                yield value, MIN_CREDENTIAL_PART


def credential_values(source: Any = None) -> list[str]:
    """Every configured value that must never appear in a response: each set
    secret setting (strings, list elements, map keys) and, of every URL-shaped
    setting value, the password, ``user:password``, the user name and every
    query value. Longest first, without duplicates.

    ``source`` defaults to the process settings; a test passes its own object
    (anything with ``model_dump()`` or a plain mapping).
    """
    if source is None:
        from ragstack.config import settings as source
    values: dict[str, Any] = source if isinstance(source, dict) else source.model_dump()
    seen: set[str] = set()

    def add(v: str, minimum: int) -> None:
        if v and len(v) >= minimum:
            seen.add(v)

    def add_any(v: Any, secret: bool) -> None:
        if isinstance(v, str):
            if secret:
                add(v, 1)
            for cred, minimum in _url_credentials(v):
                add(cred, minimum)
        elif isinstance(v, (list, tuple)):
            for e in v:
                if isinstance(e, str):
                    add_any(e, secret)
        elif isinstance(v, dict):
            for k, e in v.items():
                if secret and isinstance(k, str):
                    add(k, 1)
                if isinstance(e, str):
                    add_any(e, False)

    for name, value in values.items():
        add_any(value, _is_secret_name(name))
    return sorted(seen, key=lambda s: (-len(s), s))


@lru_cache(maxsize=8)
def _needles(credentials: tuple[str, ...]) -> tuple[str, ...]:
    """Every form in which a server could echo a credential back, longest
    first."""
    seen: set[str] = set()
    for c in credentials:
        if not c:
            continue
        for form in (c, quote_plus(c), quote(c, safe=""), quote(c, safe="/")):
            seen.add(form)
            seen.add(form.lower())
        raw = c.encode("utf-8", "surrogatepass")
        for enc in (base64.b64encode(raw), base64.urlsafe_b64encode(raw)):
            text = enc.decode("ascii")
            for b in (text, text.rstrip("=")):
                seen.add(b)
                seen.add(f"Basic {b}")
        seen.add(f"Bearer {c}")
    seen.discard("")
    return tuple(sorted(seen, key=lambda s: (-len(s), s)))


def _printable(text: str) -> str:
    """``text`` without control (Cc) and format (Cf) characters — the C0/C1
    controls, newlines included, and the bidi overrides."""
    return "".join(ch for ch in text if unicodedata.category(ch) not in ("Cc", "Cf", "Cs"))


def strip_urls(text: str, replacement: str = "<url>") -> str:
    """``text`` with every absolute URL in it replaced by ``replacement``."""
    return _URL_IN_TEXT.sub(replacement, text)


def remove_credentials(text: str, credentials: Iterable[str] | None = None) -> str:
    """``text`` with every form of every configured credential replaced by
    :data:`REDACTED`."""
    creds = credential_values() if credentials is None else list(credentials)
    for needle in _needles(tuple(creds)):
        if needle in text:
            text = text.replace(needle, REDACTED)
    return text


def bound(text: str, max_chars: int) -> str:
    """``text`` cut to ``max_chars`` characters, the last one ``…`` when cut."""
    if len(text) <= max_chars:
        return text
    return text[: max(0, max_chars - 1)] + "…"


def upstream_text(
    text: object,
    *,
    max_chars: int = UPSTREAM_TEXT_MAX_CHARS,
    credentials: Iterable[str] | None = None,
) -> str:
    """One string from elsewhere, fit for an admin response:

    1. control and format characters dropped (so none can split a credential);
    2. every form of every configured credential replaced by :data:`REDACTED`;
    3. every absolute URL reduced to its :func:`public_url` form;
    4. surrounding space trimmed and the result bounded to ``max_chars``.
    """
    s = _printable(str(text))
    s = remove_credentials(s, credentials)
    s = _URL_IN_TEXT.sub(lambda m: public_url(m.group(0)), s)
    return bound(s.strip(), max_chars)
