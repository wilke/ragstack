"""Write the MODEL_URL_ALLOWLIST differential table from PYTHON's url_allowed.

Usage (from the repository root)::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \\
        go/internal/settings/testdata/gen_allowlist.py \\
        go/internal/settings/testdata/allowlist_diff.json

The table is every (allowlist, url) pair of ALLOWLISTS x URLS with Python's
verdict, compact: {"allowlists": [...], "urls": [...], "py": "TF..."} where
py[i*len(urls)+j] is "T" when url_allowed(urls[j], allowlists[i]), and
"py_skip" the same with the entries Python cannot parse removed (parses()).
TestAllowlistDifferential (urlgate_test.go) holds the Go gate to it: in
portless-any mode Go never allows what Python refuses; in strict mode Go
also refuses every URL whose port no matching entry names.

Pure computation: no network, no settings, no file read. The environment is
cleared before ragstack is imported so no deployed value is read.
"""
from __future__ import annotations

import os
import sys
import tempfile

_KEEP = {"PATH", "PYTHONPATH", "HOME", "LANG", "LC_ALL", "TMPDIR"}
for _k in list(os.environ):
    if _k not in _KEEP:
        del os.environ[_k]
OUT = os.path.abspath(sys.argv[1]) if len(sys.argv) > 1 else ""
os.chdir(tempfile.mkdtemp(prefix="gen-allowlist-"))

import itertools  # noqa: E402
import json  # noqa: E402
import random  # noqa: E402

from urllib.parse import urlsplit  # noqa: E402

from ragstack.config import url_allowed  # noqa: E402

ALLOWLISTS = [
    [],
    ["http://localhost", "http://127.0.0.1"],
    ["http://localhost:8011", "http://127.0.0.1:50053"],
    ["http://localhost:80"],
    ["https://router.example"],
    ["https://router.example:443/v1"],
    ["http://Host.Example"],
    ["http://bad:port", "http://ok"],
    ["http://ok", "http://bad:port"],
    ["http://[::1]"],
    ["http://[::1]:8011"],
    ["http://h:0"],
    ["http://u:p@localhost:8011"],
    ["http://[127.0.0.1]", "http://localhost"],
    ["localhost", "http://ok"],
    ["http://ok/", "ftp://localhost"],
]

SCHEMES = ["http", "https", "HTTP", "ftp", ""]
USERINFO = ["", "u:p@", "@", "u@"]
HOSTS = [
    "localhost", "LOCALHOST", "127.0.0.1", "[::1]", "[::1", "[127.0.0.1]",
    "[localhost]", "evil.com[::1]", "localhost.evil.com", "router.example",
    "ok", "bad", "h", "host.example", "", "lоcalhost", "local%68ost",
    "[0:0::1]", "localhost.",
]
PORTS = ["", ":80", ":443", ":8011", ":6333", ":0", ":", ":99999", ":abc",
         ":080", ":50053"]
SUFFIXES = ["", "/v1", "?x=1", "#f", "/a/_close?x=", "/"]

FIXED = [
    "http://[127.0.0.1]", "http://[localhost]", "http://evil.com[::1]:80",
    "http://localhost:6333/collections", " http://localhost:8011",
    "http://localhost:8011 ", "http://local host:8011", "http://localhost\t:8011",
    "http:///x", "localhost:8011", "http:localhost:8011", "//localhost:8011",
    "http://localhost:8011@evil.com", "http://evil.com#@localhost",
    "http://evil.com\\@localhost", "http://[::1]:8011/v1", "http://[::ffff:127.0.0.1]:1",
    "http://[fe80::1%25eth0]:1", "http://localhost:+80", "http://localhost:-1",
    "http://ok/x", "https://router.example/v1", "https://router.example:443/v1",
    "http://h:0", "http://h", "", "http://user:pw@localhost:9005",
]


def parses(entry: str) -> bool:
    """Whether Python can read the entry at all. url_allowed raises (and so
    refuses EVERY url) on an entry whose urlsplit or port raises once that
    entry is reached; Go skips such an entry instead. ``py_skip`` is Python's
    verdict with those entries removed, the baseline Go is held to."""
    try:
        urlsplit(entry).port
    except ValueError:
        return False
    return True


def main() -> None:
    rnd = random.Random(1103)
    combos = list(itertools.product(SCHEMES, USERINFO, HOSTS, PORTS, SUFFIXES))
    rnd.shuffle(combos)
    urls = list(FIXED)
    # Well-formed URLs on the allowlisted hosts, every port: the pairs where
    # the port rule decides.
    for sch, host, port, suf in itertools.product(
            ["http", "https"], ["localhost", "127.0.0.1", "[::1]", "router.example", "ok", "h"],
            [":80", ":443", ":8011", ":6333", ":0", ""], ["", "/v1"]):
        urls.append(f"{sch}://{host}{port}{suf}")
    seen = set(urls)
    for sch, ui, host, port, suf in combos:
        u = (f"{sch}://" if sch else "") + ui + host + port + suf
        if u in seen:
            continue
        seen.add(u)
        urls.append(u)
        if len(urls) >= 400:
            break
    verdicts, skipped = [], []
    for al in ALLOWLISTS:
        well_formed = [e for e in al if parses(e)]
        for u in urls:
            verdicts.append("T" if url_allowed(u, al) else "F")
            skipped.append("T" if url_allowed(u, well_formed) else "F")
    out = {"allowlists": ALLOWLISTS, "urls": urls, "py": "".join(verdicts),
           "py_skip": "".join(skipped)}
    text = json.dumps(out, ensure_ascii=True, separators=(",", ":")) + "\n"
    if OUT:
        with open(OUT, "w") as f:
            f.write(text)
    else:
        sys.stdout.write(text)


if __name__ == "__main__":
    main()
