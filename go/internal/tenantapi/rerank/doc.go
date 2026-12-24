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
//     override, each registry URL held to MODEL_URL_ALLOWLIST (URLAllowed,
//     whose portless-entry rule is DefaultPortRule — see allowlist.go).
//
// Request bodies are byte-identical to Python's (testdata/golden.json,
// captured by ../embed/testdata/gen_golden.py). Error messages and logs
// never contain the reranker key, a request header or passage text.
package rerank
