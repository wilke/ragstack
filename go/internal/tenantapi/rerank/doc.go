// Package rerank is the reranking client of the Go tenant API (plan
// docs/design/go-api-phase1.md, section 4.3.8, step P15): a port of the
// rerankers in python/ragstack/scoring/scorers.py and of how
// api/deps.py and api/routers/query.py build, choose and apply them.
//
//   - Sidecar: the crossencoder sidecar, POST {base}/rerank;
//   - VLLM: vLLM's rerank API through the model router, POST
//     {base}/v1/rerank with the model, truncate_prompt_tokens -1 and
//     X-Model-Router-Fallback: off;
//   - Chain + Breaker: the configured default with RERANKER_PROVIDER=vllm,
//     falling back to the sidecar, with Python's consecutive-failure breaker
//     (threshold 3, cooldown 60 s, one half-open trial);
//   - ScoreStrict: rerank_required, waiting through 429/503 within
//     RERANKER_STRICT_MAX_WAIT, else *UnavailableError (503);
//   - Apply: _maybe_rerank's decision — the new order, the fused order with
//     a degraded entry, or the strict error;
//   - NewDefault / ForRequest / FromEntry: the configured default, the
//     model registry's persisted assignment and the per-request `reranker`
//     override, each registry URL held to MODEL_URL_ALLOWLIST through
//     settings.ModelURLAllowed, the one gate (internal/settings/urlgate.go).
//
// DELIBERATE DIFFERENCE FROM PYTHON (step P15): the allowlist port rule is
// STRICT. An entry without a port ("http://localhost") matches only the
// scheme's default port (80/443), never "any port on that host" as in
// config.url_allowed, and URLs with userinfo, fragments, bracketed non-IPv6
// hosts or other oddities are refused. Before a tenant moves to Go its
// operator lists every registry reranker as a host:port entry
// (MODEL_URL_ALLOWLIST='["http://127.0.0.1:8011"]'), or sets the Go-only
// MODEL_URL_ALLOWLIST_PORTLESS_ANY=true as a migration aid. The tenant's
// own RERANKER_BASE_URL keeps Python's port rule (it is checked once, at
// start-up, as in Python).
//
// Every client built without an explicit Transport shares one bounded
// http.Transport per connect timeout (clients.go), so per-request overrides
// reuse connections instead of opening a pool each.
//
// Request bodies are byte-identical to Python's (testdata/golden.json,
// captured by ../embed/testdata/gen_golden.py). Error messages and logs
// never contain the reranker key, a request header or passage text.
package rerank
