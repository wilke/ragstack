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
// Errors are typed (*Error with a Kind, *DimensionError, *InputTooLongError)
// and their messages never contain the key, a header, the embedded text or
// a response body. The client uses net/http only; every timeout comes from
// the caller's context or Config.Timeout.
package embed
