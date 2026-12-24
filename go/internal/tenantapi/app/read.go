package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/lifecycle"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// The read stack (plan step P17): everything POST /v1/retrieve and GET
// /v1/chunks need, built from the settings. Building it opens the collection
// registry (a read) and sends nothing to any store, sidecar or model
// service.
//
// # What refuses to start
//
// A configuration this build cannot serve faithfully is a startup error,
// never a degraded start:
//
//   - GRAPH_BACKEND=neo4j: this build has no graph leg (plan 4.3.9);
//   - GRAPH_BACKEND or TEXT_BACKEND or VECTOR_BACKEND in memory while
//     REQUIRE_DURABLE_BACKENDS is set, as the Python API refuses them;
//   - a collection registry that cannot be opened or read
//     (registry.Open: a missing or foreign-owned SQLite file, an unknown
//     table shape, a Postgres registry);
//   - a settings-derived default collection whose name cannot be derived
//     (see derivedDefault), whose stores or embedder cannot be built, or
//     whose legs a registry row claims only in part (authz.New);
//   - a DEFAULT_COLLECTION_ID that names no collection (authz.New);
//   - store, route, embedding or reranker settings their clients refuse
//     (vector.NewBackend, text.NewPool, embed.New, rerank.NewDefault);
//   - RETRIEVAL_DEMOTE_BOILERPLATE=true: the classifier is not ported
//     (retrieval.New).
//
// A registry ROW whose clients cannot be built (an embedding endpoint the
// tenant does not permit, an index name the text client refuses) does not
// stop the server: rows are written by the Python API while this one runs,
// so one row must not decide whether the tenant restarts. It is logged at
// ERROR here and every read of that collection answers 503. It affects
// nothing else: it stays in GET /v1/collections for the callers who may see
// it, described from its row as the Python API describes it (listings.go,
// describer), with a null count for a store handle that cannot be built;
// every other collection, and every caller who cannot read that one, is
// served as if the row were not there.

// TextBackend is the part of *text.Pool the read stack uses.
type TextBackend interface {
	Store(entryID, index string) (text.Store, error)
}

type readStack struct {
	registry *registry.Store
	tracker  *lifecycle.Tracker
	vec      vector.Backend
	txt      *text.Pool
	stores   *stores

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// close stops the background loops (the tracker flushes what is pending,
// when writes are enabled) and releases the clients.
func (rs *readStack) close() {
	if rs == nil {
		return
	}
	if rs.cancel != nil {
		rs.cancel()
		rs.wg.Wait()
	}
	if rs.vec != nil {
		rs.vec.Close()
	}
	if rs.txt != nil {
		rs.txt.Close()
	}
	if rs.registry != nil {
		_ = rs.registry.Close()
	}
}

// checkBackends refuses the backend settings this build cannot serve.
func checkBackends(s *settings.Settings) error {
	switch s.GraphBackend {
	case "disabled":
	case "neo4j":
		return errors.New("GRAPH_BACKEND=neo4j: this build of the Go API has no graph leg; " +
			"set GRAPH_BACKEND=disabled for this process, or serve the tenant from the Python API")
	default:
		if s.RequireDurableBackends {
			return fmt.Errorf("graph_backend=%q is not durable but require_durable_backends is set; "+
				"use 'disabled' (this build has no graph leg)", s.GraphBackend)
		}
	}
	if s.TextBackend != text.BackendElasticsearch && s.RequireDurableBackends {
		return fmt.Errorf("text_backend=%q is not durable but require_durable_backends is set; "+
			"use 'elasticsearch'. The in-memory text index is for tests only — set "+
			"REQUIRE_DURABLE_BACKENDS=false to opt out explicitly", s.TextBackend)
	}
	return nil
}

// derivedDefault names the settings-derived collection's two legs
// (api/deps.py derived_default_stores, 1337-1347).
//
// One input is not in the settings as this process sees them: Python's
// unrecorded_chunk_method() (config.py:725-757) is CHUNK_METHOD when the
// operator set it and "fixed" when it was left to its default. The typed
// settings cannot tell an explicit CHUNK_METHOD=fixed_token (the default
// value) from an absent one, and the two give different collection names
// when COLLECTION_NAME_INCLUDE_CHUNK is on. That one combination is refused:
// serving the other name would read a different collection than Python
// does.
func derivedDefault(s *settings.Settings, policy embed.Policy) (authz.Derived, error) {
	in := registry.DerivedInput{
		Explicit:     s.QdrantCollectionExplicit,
		Base:         s.QdrantCollection,
		Model:        s.EmbeddingModel,
		Dim:          s.EmbeddingModelDim,
		IncludeChunk: s.CollectionNameIncludeChunk,
	}
	if in.Explicit == "" && in.IncludeChunk {
		def, _ := settings.Lookup("CHUNK_METHOD")
		if s.ChunkMethod == def.Default {
			return authz.Derived{}, fmt.Errorf("COLLECTION_NAME_INCLUDE_CHUNK=true with CHUNK_METHOD=%s: "+
				"the default collection's name depends on whether CHUNK_METHOD was set explicitly, which "+
				"this process cannot tell; set QDRANT_COLLECTION_EXPLICIT to the collection the Python API serves",
				s.ChunkMethod)
		}
		size, overlap := s.ChunkSize, s.ChunkOverlap
		in.ChunkMethod, in.ChunkSize, in.ChunkOverlap = s.ChunkMethod, &size, &overlap
	}
	roles := registry.RoleFields{QueryExtraBody: policy.QueryExtraBody}
	if policy.QueryPrefix != "" {
		roles.QueryPrefix = &policy.QueryPrefix
	}
	if policy.PassagePrefix != "" {
		roles.PassagePrefix = &policy.PassagePrefix
	}
	if policy.OutputDim != 0 {
		roles.OutputDim = &policy.OutputDim
	}
	ident, err := registry.RoleIdentity(roles)
	if err != nil {
		return authz.Derived{}, fmt.Errorf("default collection: role identity: %w", err)
	}
	in.RoleIdentity = ident
	name, err := registry.DerivedCollectionName(in)
	if err != nil {
		return authz.Derived{}, fmt.Errorf("default collection: %w", err)
	}
	esDefault, _ := settings.Lookup("ELASTICSEARCH_INDEX")
	return authz.Derived{
		Collection: name,
		TextIndex:  registry.DerivedTextIndex(s.QdrantCollectionExplicit, s.ElasticsearchIndex, esDefault.Default),
	}, nil
}

// stores is httpapi.CollectionStores: the clients of one collection, built
// from its registry entry (or, for the settings-derived collection, from
// the settings). Handles are built per call (they hold no connection of
// their own); embedders are shared per distinct policy, since a pooled
// embedder keeps health and load state.
//
// What is cached, and how it stays fresh. The vector and text handles are
// built on every call from the Collection the authorizer just decided on,
// i.e. from the registry as of this request: nothing of them is kept, so a
// purged and recreated id gets handles on its new stores at once. The one
// thing kept per id is the embedder, with its fingerprint: the complete
// embed.Policy it was built from (api, model, endpoints, dimensions, bodies,
// prefixes: everything of the row and the settings that embed.New reads).
// A row whose embedding settings changed, and an id that was purged and
// created again with other settings, therefore get a new embedder on their
// next request, and a change of any other column (state, label, last
// access) keeps the embedder and its health and load state. Embedders of
// ids the registry no longer holds are dropped when the registry content
// changes.
type stores struct {
	st     *settings.Settings
	vec    vector.Backend
	txt    TextBackend
	embCfg embed.Config
	newEmb func(embed.Policy) (retrieval.QueryEmbedder, error)
	// current is the registry snapshot of the request being served (no
	// check of its own: the authorizer made it). nil = never prune.
	current func() *registry.Snapshot

	mu      sync.Mutex
	embByID map[string]cachedEmbedder
	pruned  *registry.Snapshot // the snapshot embByID was last pruned against
}

type cachedEmbedder struct {
	key     string // the fingerprint: the policy the embedder was built from
	e       retrieval.QueryEmbedder
	derived bool // the settings-derived collection: no registry row to outlive
}

// For implements httpapi.CollectionStores. c.ID, c.Physical and c.TextIndex
// are the registry's (an authz.Collection is only ever made from a registry
// entry or the settings), never request data.
func (s *stores) For(ctx context.Context, c authz.Collection) (httpapi.CollectionHandles, error) {
	pp, err := s.Policy(ctx, c)
	if err != nil {
		return httpapi.CollectionHandles{}, err
	}
	policy := *pp
	vc, err := s.vec.Collection(c.ID, c.Physical)
	if err != nil {
		return httpapi.CollectionHandles{}, fmt.Errorf("collection %q: vector store: %w", c.ID, err)
	}
	ts, err := s.txt.Store(c.ID, c.TextIndex)
	if err != nil {
		return httpapi.CollectionHandles{}, fmt.Errorf("collection %q: text index: %w", c.ID, err)
	}
	emb, err := s.embedder(c.ID, policy, c.Entry == nil)
	if err != nil {
		return httpapi.CollectionHandles{}, fmt.Errorf("collection %q: embedder: %w", c.ID, err)
	}
	return httpapi.CollectionHandles{Vector: vc, Text: ts, Embedder: emb, Policy: &policy}, nil
}

// Policy implements httpapi.CollectionStores: the collection's embedding
// input policy, from its registry entry (or the settings); nothing is built.
func (s *stores) Policy(_ context.Context, c authz.Collection) (*embed.Policy, error) {
	policy, err := embed.ResolvePolicy(s.st, c.Entry)
	if err != nil {
		return nil, fmt.Errorf("collection %q: embedding policy: %w", c.ID, err)
	}
	return &policy, nil
}

func (s *stores) embedder(id string, p embed.Policy, derived bool) (retrieval.QueryEmbedder, error) {
	// The key is the whole policy; it stays in this map and is never logged.
	kb, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	key := string(kb)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	if c, ok := s.embByID[id]; ok && c.key == key {
		return c.e, nil
	}
	e, err := s.newEmb(p)
	if err != nil {
		return nil, err
	}
	s.embByID[id] = cachedEmbedder{key: key, e: e, derived: derived}
	return e, nil
}

// prune drops the embedders of ids the registry no longer holds, once per
// registry content. Called with mu held.
func (s *stores) prune() {
	if s.current == nil {
		return
	}
	snap := s.current()
	if snap == nil || snap == s.pruned {
		return
	}
	s.pruned = snap
	for id, c := range s.embByID {
		if _, ok := snap.Get(id); !ok && !c.derived {
			delete(s.embByID, id)
		}
	}
}

// cached reports the number of embedders kept (tests).
func (s *stores) cached() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.embByID)
}

// rerankers is httpapi.Rerankers: the server's reranker (the configured one,
// replaced by the model registry's persisted assignment) and the
// per-request override. The model registry file is written by the Python
// API's admin routes; when it changes, the server's reranker is rebuilt
// from it, as a Python restart would.
type rerankers struct {
	st     *settings.Settings
	models *rerank.ModelFile
	env    rerank.Env
	log    *slog.Logger

	mu  sync.Mutex
	cur *rerank.Models
	def rerank.Reranker
}

func newRerankers(st *settings.Settings, log *slog.Logger) (*rerankers, error) {
	r := &rerankers{st: st, models: rerank.NewModelFile(st.ModelsRegistryFile, log),
		env: rerank.Env{Logger: log}, log: log}
	m := r.models.Current()
	def, err := rerank.NewDefault(st, m, r.env)
	if err != nil {
		return nil, fmt.Errorf("reranker settings: %w", err)
	}
	r.cur, r.def = m, def
	return r, nil
}

func (r *rerankers) ForRequest(id string) (rerank.Reranker, bool, error) {
	m := r.models.Current()
	r.mu.Lock()
	if m != r.cur {
		def, err := rerank.NewDefault(r.st, m, r.env)
		if err != nil {
			r.log.Warn("model registry changed and the server reranker could not be rebuilt; keeping the previous one",
				slog.String(obs.LoggerKey, logger), slog.String("error", err.Error()))
		} else {
			r.def = def
		}
		r.cur = m
	}
	def := r.def
	r.mu.Unlock()
	return rerank.ForRequest(m, r.st, id, def, r.env)
}

// buildRead wires the read stack. On error everything it opened is closed.
func buildRead(c Config, log *slog.Logger, acl aclstore.Store) (rs *readStack, handlers map[string]http.Handler, err error) {
	s := c.Settings
	rs = &readStack{}
	defer func() {
		if err != nil {
			rs.close()
			rs = nil
		}
	}()
	if err = checkBackends(s); err != nil {
		return nil, nil, err
	}

	// Collection registry: one read now, then the reload loop.
	rcfg := registry.ConfigFromSettings(s)
	rcfg.Logger = log
	if rs.registry, err = registry.Open(context.Background(), rcfg); err != nil {
		return nil, nil, fmt.Errorf("collection registry: %w", err)
	}

	// Stores and embedders.
	if rs.vec = c.Vector; rs.vec == nil {
		if rs.vec, err = vector.NewBackend(s); err != nil {
			return nil, nil, err
		}
	}
	var txt TextBackend = c.Text
	if txt == nil {
		var to text.Options
		if to, err = text.OptionsFrom(s); err != nil {
			return nil, nil, fmt.Errorf("text index settings: %w", err)
		}
		if rs.txt, err = text.NewPool(to); err != nil {
			return nil, nil, fmt.Errorf("text index settings: %w", err)
		}
		txt = rs.txt
	}
	st := &stores{st: s, vec: rs.vec, txt: txt, embCfg: embed.ConfigFromSettings(s),
		newEmb: c.Embedders, embByID: map[string]cachedEmbedder{}, current: rs.registry.LastGood}
	rs.stores = st
	st.embCfg.Logger = log
	if st.newEmb == nil {
		st.newEmb = func(p embed.Policy) (retrieval.QueryEmbedder, error) { return embed.New(p, st.embCfg) }
	}

	// The settings-derived default collection and authorization.
	defPolicy, err := embed.ResolvePolicy(s, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("embedding settings: %w", err)
	}
	derived, err := derivedDefault(s, defPolicy)
	if err != nil {
		return nil, nil, err
	}
	acfg := authz.ConfigFromSettings(s)
	acfg.Derived, acfg.Logger = &derived, log
	az, err := authz.New(acfg, acl, rs.registry)
	if err != nil {
		return nil, nil, fmt.Errorf("authorization settings: %w", err)
	}
	cols, err := az.Collections()
	if err != nil {
		return nil, nil, fmt.Errorf("collection registry: %w", err)
	}
	for _, col := range cols {
		if _, herr := st.For(context.Background(), col); herr != nil {
			if col.Entry == nil {
				err = fmt.Errorf("default collection: %w", herr)
				return nil, nil, err
			}
			log.Error("a registered collection cannot be served by this process; reads of it answer 503",
				slog.String(obs.LoggerKey, logger), slog.String("coll", col.ID), slog.String("error", herr.Error()))
		}
	}

	// Lifecycle: the gate reads the registry; the tracker counts touches and
	// writes them only when GO_REGISTRY_TOUCH_ENABLED says so (default: no
	// registry file is ever written).
	writer, why := lifecycle.WriterFromSettings(s, log)
	if writer == nil {
		log.Info("collection last-access touches are not written", slog.String(obs.LoggerKey, logger), slog.String("reason", why))
	}
	rs.tracker = lifecycle.NewTracker(lifecycle.TrackerConfig{Writer: writer,
		Interval: Seconds(s.CollectionAccessFlushSeconds), Logger: log})
	// The gate does NOT cache (CacheTTL 0), whatever
	// COLLECTION_STATE_CACHE_SECONDS says. Python's gate caches because each
	// of its lookups is a database read; Go's lookup is the registry
	// snapshot behind a change-token check (registry.Store.Lookup), which is
	// already the cheapest correct answer, so a cache keyed on that token
	// would save nothing, and a cache keyed on time serves a collection the
	// Python API marked dormant, restoring or lost (or refuses one it just
	// restored) for up to the TTL.
	gate := lifecycle.NewGate(lifecycle.GateConfig{
		Lookup:     rs.registry.Lookup,
		CacheTTL:   0,
		RetryAfter: s.CollectionRestoreRetryAfter,
	})

	// Reranking and retrieval.
	var rr httpapi.Rerankers = c.Rerankers
	if rr == nil {
		if rr, err = newRerankers(s, log); err != nil {
			return nil, nil, err
		}
	}
	rcf := retrieval.ConfigFromSettings(s)
	rcf.Logger = log
	retr, err := retrieval.New(rcf)
	if err != nil {
		return nil, nil, fmt.Errorf("retrieval settings: %w", err)
	}

	// One dependency verdict cache per process: the read and query routes
	// record the server reranker's outcome into it, deep health serves it.
	deps := httpapi.NewDependencyHealth(s, c.Clock)
	ro := httpapi.ReadOptions{
		Authz: az, Gate: gate, Stores: st, Rerankers: rr, Retriever: retr,
		Touch: rs.tracker.Touch, MaxTopK: s.MaxTopK, MaxChunkIDs: s.MaxChunkIds, Logger: log,
		Dependencies: deps,
	}

	// Generation (step P18): the rewriters of both read routes, and the
	// query, prompt-templates and models routes.
	gen, err := buildGeneration(c, log)
	if err != nil {
		return nil, nil, err
	}
	ro.Expander = gen

	hs, err := httpapi.ReadHandlers(ro)
	if err != nil {
		return nil, nil, err
	}

	// Generation routes (step P18).
	qs, err := httpapi.QueryHandlers(ro, gen.options())
	if err != nil {
		return nil, nil, err
	}
	for k, h := range qs {
		hs[k] = h
	}

	// --- P19: the listing routes (listings.go) ---
	lh, err := buildListings(c, log, listingDeps{authz: az, gate: gate, vec: rs.vec, txt: txt, touch: rs.tracker.Touch})
	if err != nil {
		return nil, nil, err
	}
	for k, h := range lh {
		hs[k] = h
	}
	// --- end P19 ---
	// Admin and statistics routes (step P20).
	adm, err := adminHandlers(adminDeps{st: s, log: log, az: az, vec: rs.vec, txt: txt, rerankers: rr, llm: gen.gens, derived: derived, deps: deps})
	if err != nil {
		return nil, nil, err
	}
	for k, h := range adm {
		hs[k] = h
	}

	ctx, cancel := context.WithCancel(context.Background())
	rs.cancel = cancel
	rs.wg.Add(2)
	go func() { defer rs.wg.Done(); rs.registry.Run(ctx) }()
	go func() { defer rs.wg.Done(); rs.tracker.Run(ctx) }()
	handlers = hs
	return rs, handlers, nil
}
