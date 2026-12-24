// Package embed is the query-side embedding client of the Go tenant API
// (plan docs/design/go-api-phase1.md, section 4.3.4, step P15): a port of
// python/ragstack/embedders.py, embed_pool.py and embed_input.py as the API
// uses them for a query.
//
//   - ResolvePolicy picks, for one registry entry (or the settings-derived
//     default collection), the backend (api, model, endpoints) and the input
//     policy (extra body, normalisation, length guard, role prefixes, query
//     extra body, output dimension) with Python's precedence;
//   - New builds the client Python builds: one endpoint is a single client,
//     several are a pool (least loaded, failover, lazy health checks, a
//     concurrency bound);
//   - EmbedQuery sends what Python sends, byte for byte (see pyjson.go for
//     the one key-order exception), decodes the answer, cuts it to the output
//     dimension with Python's arithmetic and checks it against the
//     collection's vector size: a mismatch is a *DimensionError, never a
//     silent pad or cut.
//
// Endpoints a collection's registry entry supplies (embedding_endpoints,
// embedding_sidecar_url) are held to MODEL_URL_ALLOWLIST through
// settings.ModelURLAllowed — the one gate, internal/settings/urlgate.go —
// when the policy is resolved, before any client is built or the key is
// sent; the tenant's own EMBEDDING_ENDPOINTS / EMBEDDING_SIDECAR_URL are
// trusted as settings. DELIBERATE DIFFERENCE FROM PYTHON (step P15): Python
// holds a collection's embedding endpoints to no allowlist, and its
// allowlist rule lets a portless entry ("http://localhost") permit any
// port; Go's rule is STRICT by default (a portless entry matches only port
// 80/443). Before a tenant moves to Go, its operator lists every
// registry-named embedding endpoint as a host:port entry, or sets the
// Go-only MODEL_URL_ALLOWLIST_PORTLESS_ANY=true as a migration aid.
// Endpoint base URLs may carry a path prefix, never a query or fragment.
//
// Embedders built without a Transport share one bounded http.Transport, so
// building one per collection or per request opens no pool of its own.
//
// Errors are typed (*Error with a Kind, *DimensionError, *InputTooLongError)
// and their messages never contain the key, a header, the embedded text or
// a response body. The client uses net/http only; every timeout comes from
// the caller's context or Config.Timeout.
package embed
