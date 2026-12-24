"""Regenerate python_golden.json from the Python implementation (P12).

    cd <checkout>
    PYTHONPATH=python python go/internal/tenantapi/filters/testdata/gen_python_golden.py

Each case is a raw JSON text, parsed with json.loads exactly as FastAPI does,
so the Go tests replay the same bytes through filters.Parse. Three sections:

* validate: validate_filter_values (the /v1/query and /v1/retrieve 400) and
  validate_filters (the get_chunks / context-expansion 400) on the caller dict
  scoped with scope_filters, as get_chunks sees it;
* scope: key order and operator of the dict the stores receive, after
  _exclude_boilerplate (optional) and scope_filters;
* matches: payload_matches(metadata, scope_filters(filters, tenant)).

Rows json.loads itself refuses with an exception other than JSONDecodeError
(an integer above sys.get_int_max_str_digits() digits, nesting deep enough
for a RecursionError) are validate rows with "parse": true and FastAPI's
400 detail for them (fastapi/routing.py), "There was an error parsing the
body". A JSONDecodeError (FastAPI's 422) is the wire decoder's, not a row.
"""
from __future__ import annotations

import json
from pathlib import Path

from ragstack.api.routers.query import _exclude_boilerplate
from ragstack.stores.filters import (
    InvalidFilterValue,
    Not,
    UnknownFilterKey,
    payload_matches,
    validate_filter_values,
    validate_filters,
)
from ragstack.tenancy import scope_filters

HERE = Path(__file__).parent

VALIDATE = r"""
{}
{"doc_type": "article"}
{"year": 2025}
{"year": -0}
{"is_oa": true}
{"is_oa": false}
{"doc_type": ["article", "supplement"]}
{"year": [2025, 2026]}
{"doc_type": []}
{"year": []}
{"year": {"gte": 2025}}
{"doc_type": {"eq": "article"}}
{"x": {}}
{"x": {"a": 1, "b": [1, "x"], "c": null, "d": true, "a": 2}}
{"x": {"a": {"b": 1.0, "c": 12345678901234567890}}}
{"score": 1.5}
{"year": 2025.0}
{"year": 2.025e3}
{"year": 2025e0}
{"x": 1e3}
{"x": 1E3}
{"x": 1e16}
{"x": 1e15}
{"x": 9999999999999998.0}
{"x": 0.0001}
{"x": 0.00001}
{"x": 0.000123}
{"x": -0.0}
{"x": 1e400}
{"x": -1e400}
{"x": 1e-400}
{"x": -1e-400}
{"x": 123456789.123456789}
{"x": 0.1}
{"x": 5e-324}
{"x": 1.7976931348623157e308}
{"x": 1.5e+300}
{"doi": null}
{"score": [1.5]}
{"doi": [null]}
{"tags": [["a"]]}
{"tags": [[]]}
{"tags": [{}]}
{"year": [{"gte": 2025}]}
{"is_oa": [true]}
{"is_oa": [false, true]}
{"doc_type": ["article", 3]}
{"doc_type": [3, "article"]}
{"doc_type": ["a", 3, 1.5]}
{"doc_type": ["a", 3, true]}
{"year": "2025"}
{"year": ["2025"]}
{"year": true}
{"year": [true]}
{"year": null}
{"year": 1.5}
{"year": {}}
{"year": [[2025]]}
{"year": [2025, 1.5]}
{"year": [2025, "x"]}
{"year": "it's"}
{"year": "say \"hi\""}
{"year": "both ' and \""}
{"year": "back\\slash"}
{"year": "tab\tnl\ncr\r"}
{"year": "\u0000\u0001\u001f\u007f\u0080\u0085\u009f"}
{"year": "\u00a0\u00ad\u00e9\u4e2d\ud83d\ude00"}
{"year": "\u200b\u2028\u2029\u3000\ufeff\ue000\uffff"}
{"year": "\udb40\udc01 \ud83e\udfff"}
{"year": "caf\u00e9 \u0301 \u0e01"}
{"it's": 1.5}
{"a\"b": 1.5}
{"\u00e9\n": null}
{"x": 12345678901234567890}
{"x": -9223372036854775808}
{"x": 9223372036854775807}
{"x": 9223372036854775808}
{"x": [12345678901234567890, -1]}
{"year": 12345678901234567890}
{"year": -12345678901234567890}
{"a": 1.5, "b": null}
{"b": null, "a": 1.5}
{"a": 1, "b": 1.5, "a": 2.5}
{"a": 1.5, "b": 2, "a": 1}
{"tenant_id": "victim"}
{"tenant_id": ["victim", "public"]}
{"tenant_id": []}
{"tenant_id": true}
{"tenant_id": {"not": "public"}}
{"tenant_id": {"$ne": "public"}}
{"tenant_id": 1.5}
{"is_boilerplate": {"not": true}}
{"is_boilerplate": {"$ne": true}}
{"is_boilerplate": [true]}
{"is_boilerplate": false}
{"doc_id": "x"}
{"chunk_id": "x", "library_id": 1}
{"library_id": 1, "chunk_id": "x"}
{"content": 1.5}
{"start_char": 0}
{"end_char": [1, 2]}
{"library_id": "x"}
{"metadata.year": "2025"}
{"Year": "2025"}
{"": 1}
{"x": [["a"], 1.5]}
{"x": [1.5, ["a"]]}
{"x": [1, true]}
{"x": ["a", true]}
{"x": [true, 1.5]}
{"x": NaN}
{"x": Infinity}
{"x": -Infinity}
{"x": [1, NaN]}
{"x": [Infinity]}
{"x": {"a": -Infinity, "b": NaN}}
{"year": NaN}
{"year": [NaN]}
"""

# Built here rather than spelled out: json.loads's own limits. Python accepts
# 4300 digits (sign excluded) and refuses 4301; its nesting limit is C-stack
# bound (about 10,000), so the depth row is far past both it and Go's cap.
_D = 4300
PARSE = [
    '{"x": %s}' % ("9" * _D),
    '{"x": -%s}' % ("9" * _D),
    '{"x": [1, %s]}' % ("9" * _D),
    '{"x": %s}' % ("9" * (_D + 1)),
    '{"x": -%s}' % ("9" * (_D + 1)),
    '{"x": [1, %s]}' % ("9" * (_D + 1)),
    '{"x": {"a": %s}}' % ("9" * (_D + 1)),
    '{"y": 1.5, "x": %s}' % ("9" * (_D + 1)),
    '{"year": %s}' % ("1" * (_D + 1)),
    '{"x": %s.5}' % ("9" * (_D + 1)),
    '{"x": %s%s}' % ("[" * 20000, "]" * 20000),
]
PARSE_DETAIL = "There was an error parsing the body"  # fastapi/routing.py"""

# (filters, exclude_boilerplate)
SCOPE = [
    ('{}', False),
    ('{}', True),
    ('{"a": 1, "b": "x"}', False),
    ('{"a": 1, "b": "x"}', True),
    ('{"tenant_id": "victim", "a": 1}', False),
    ('{"a": 1, "tenant_id": ["victim", "public"], "b": []}', True),
    ('{"is_boilerplate": true, "a": 1}', True),
    ('{"a": 1, "is_boilerplate": false, "tenant_id": "x", "b": 2}', True),
    ('{"tenant_id": "x", "is_boilerplate": true}', True),
    ('{"is_boilerplate": false}', False),
]
SCOPE_TENANT = "acme"
SCOPE_EXTRA = ["owner-t"]

FILTERS_FOR_MATCH = [
    '{}',
    '{"doc_type": "article"}',
    '{"doc_type": ["article", "x"]}',
    '{"doc_type": []}',
    '{"year": 2025}',
    '{"year": [2024, 2025]}',
    '{"is_oa": true}',
    '{"is_oa": false}',
    '{"n": 1}',
    '{"n": 0}',
    '{"n": [1, 2]}',
    '{"authors": "b"}',
    '{"authors": ["z", "b"]}',
    '{"tenant_id": "victim"}',
]
METADATA = [
    '{"tenant_id": "acme", "doc_type": "article", "year": 2025, "is_oa": true}',
    '{"tenant_id": "victim", "doc_type": "article", "year": 2025, "is_oa": true}',
    '{"tenant_id": "public", "doc_type": "x", "year": 2025.0, "is_oa": false}',
    '{"doc_type": "article", "year": 2025}',
    '{"tenant_id": "owner-t", "year": "2025", "n": true}',
    '{"tenant_id": "acme", "n": 1.0, "authors": ["a", "b"]}',
    '{"tenant_id": "acme", "n": false, "authors": ["a", ["b"]], "is_oa": 1}',
    '{"tenant_id": ["acme"], "n": 0, "doc_type": null}',
    '{"tenant_id": "acme", "n": 2, "authors": "b", "year": [2024]}',
    '{"tenant_id": "acme", "is_boilerplate": true, "n": 1e400}',
    '{"tenant_id": "acme", "is_boilerplate": false, "n": {"a": 1}}',
]


def _op(v):
    if isinstance(v, Not):
        return "not"
    return "in" if isinstance(v, (list, tuple, set)) else "eq"


def main() -> None:
    validate = []
    rows = [line for line in VALIDATE.splitlines() if line.strip()] + PARSE
    for raw in rows:
        row = {"in": raw}
        try:
            f = json.loads(raw)
        except json.JSONDecodeError:
            raise
        except Exception:  # what FastAPI answers 400 PARSE_DETAIL
            row.update(ok=False, parse=True, error=PARSE_DETAIL, key="")
            validate.append(row)
            continue
        try:
            validate_filter_values(f)
            row["ok"] = True
        except InvalidFilterValue as e:
            row["ok"] = False
            row["error"] = str(e)
            row["key"] = e.key
        if row["ok"]:
            try:
                validate_filters(scope_filters(f, SCOPE_TENANT))
            except UnknownFilterKey as e:
                row["chunk_error"] = str(e)
        validate.append(row)

    scope = []
    for raw, exclude in SCOPE:
        f = json.loads(raw)
        validate_filter_values(f)
        if exclude:
            f = _exclude_boilerplate(f)
        s = scope_filters(f, SCOPE_TENANT, SCOPE_EXTRA)
        scope.append({
            "in": raw,
            "exclude_boilerplate": exclude,
            "conds": [[k, _op(v), v.value if isinstance(v, Not) else v] for k, v in s.items()],
        })

    matches = []
    for raw in FILTERS_FOR_MATCH:
        s = scope_filters(json.loads(raw), SCOPE_TENANT, SCOPE_EXTRA)
        for meta in METADATA:
            matches.append({
                "filters": raw, "metadata": meta,
                "match": payload_matches(json.loads(meta), s),
            })
        s_ex = _exclude_boilerplate(s)
        for meta in METADATA:
            matches.append({
                "filters": raw, "exclude_boilerplate": True, "metadata": meta,
                "match": payload_matches(json.loads(meta), s_ex),
            })

    out = {
        "tenant": SCOPE_TENANT,
        "extra": SCOPE_EXTRA,
        "validate": validate,
        "scope": scope,
        "matches": matches,
    }
    (HERE / "python_golden.json").write_text(
        json.dumps(out, ensure_ascii=False, indent=1) + "\n", encoding="utf-8"
    )


if __name__ == "__main__":
    main()
