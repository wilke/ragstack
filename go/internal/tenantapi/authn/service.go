package authn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/identity"
)

// Limits and windows that are constants in api/security.py.
const (
	ttlCap            = 300 * time.Second // _DISABLED_CACHE_TTL_MAX, _ROLE_CACHE_TTL_MAX, identity cache cap
	adminSubjectMax   = 128               // _ADMIN_SUBJECT_MAX
	upsertDebounce    = 300 * time.Second // _UPSERT_DEBOUNCE_SECONDS
	upsertPruneAt     = 10_000            // _UPSERT_LAST_PRUNE_AT
	profileClaimMax   = 256               // _PROFILE_CLAIM_MAX
	upsertWriteBudget = 5 * time.Second
)

// Identity providers (identity/factory.py).
const (
	ProviderNone  = "none"
	ProviderBVBRC = "bvbrc"
	providerOIDC  = "oidc"
)

// Config is everything a Service is built from. ConfigFromSettings fills the
// settings part; the caller adds Store (and Writer, Logger).
type Config struct {
	APIKeys       settings.Hidden[[]string]          // API_KEYS
	APIKeyTenants settings.Hidden[map[string]string] // API_KEY_TENANTS
	APIKeyRoles   settings.Hidden[map[string]string] // API_KEY_ROLES
	// The digest form of the same three (plan 5.4 stage B): a key may be
	// configured in either form or both; see NewKeyTableWithDigests.
	APIKeyDigests       settings.Hidden[[]string]          // API_KEY_DIGESTS
	APIKeyDigestTenants settings.Hidden[map[string]string] // API_KEY_DIGEST_TENANTS
	APIKeyDigestRoles   settings.Hidden[map[string]string] // API_KEY_DIGEST_ROLES
	DefaultRole         string                             // DEFAULT_ROLE
	AdminSubjects       []string                           // ADMIN_SUBJECTS

	IdentityProvider string        // IDENTITY_PROVIDER, as configured
	IssuerAllowlist  []string      // IDENTITY_ISSUER_ALLOWLIST
	IdentityCacheTTL time.Duration // IDENTITY_CACHE_TTL_SECONDS
	KeyCacheTTL      time.Duration // IDENTITY_KEY_CACHE_TTL_SECONDS
	HTTPTimeout      time.Duration // IDENTITY_HTTP_TIMEOUT_SECONDS
	DisabledCacheTTL time.Duration // SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS
	RoleCacheTTL     time.Duration // ADMIN_ROLE_CACHE_TTL_SECONDS

	// Store answers the disabled and stored-role lookups. Required.
	Store aclstore.Reader
	// Writer receives the debounced last-seen write of the bearer path. nil
	// skips it; one that answers aclstore.ErrWritesNotEnabled (every store
	// in this build) is asked once and then left alone.
	Writer aclstore.Writer
	Logger *slog.Logger

	// Test seams. Now is the wall clock (token expiry, identity cache); Mono
	// the elapsed-time source of the verdict caches, the debounce and the
	// signing-key cache; Fetch replaces the key-server client; Provider
	// replaces the whole bearer verifier.
	Now      func() time.Time
	Mono     func() time.Duration
	Fetch    identity.FetchFunc
	Provider identity.Authenticator
}

// ConfigFromSettings maps the tenant settings onto a Config.
func ConfigFromSettings(s *settings.Settings) Config {
	secs := func(n int) time.Duration { return time.Duration(n) * time.Second }
	return Config{
		APIKeys:             s.APIKeys,
		APIKeyTenants:       s.APIKeyTenants,
		APIKeyRoles:         s.APIKeyRoles,
		APIKeyDigests:       s.APIKeyDigests,
		APIKeyDigestTenants: s.APIKeyDigestTenants,
		APIKeyDigestRoles:   s.APIKeyDigestRoles,
		DefaultRole:         s.DefaultRole,
		AdminSubjects:       s.AdminSubjects,
		IdentityProvider:    s.IdentityProvider,
		IssuerAllowlist:     s.IdentityIssuerAllowlist,
		IdentityCacheTTL:    secs(s.IdentityCacheTTLSeconds),
		KeyCacheTTL:         secs(s.IdentityKeyCacheTTLSeconds),
		HTTPTimeout:         time.Duration(s.IdentityHTTPTimeoutSeconds * float64(time.Second)),
		DisabledCacheTTL:    secs(s.ServiceAccountDisabledCacheTTLSeconds),
		RoleCacheTTL:        secs(s.AdminRoleCacheTTLSeconds),
	}
}

// Service is the Authenticator of the Go tenant API. Safe for concurrent use.
type Service struct {
	keys        *KeyTable
	defaultRole string // normalized
	admins      map[string]bool
	provider    identity.Authenticator // nil: the identity layer is off
	store       aclstore.Reader
	writer      aclstore.Writer
	log         *slog.Logger
	mono        func() time.Duration

	disabledTTL time.Duration
	roleTTL     time.Duration
	disabled    *verdictCache
	roles       *verdictCache
	seen        *debounce

	// Once-per-outage (disabled, role, provider) and once-per-process
	// (upsert) flags.
	disabledWarned atomic.Bool
	roleWarned     atomic.Bool
	providerWarned atomic.Bool
	upsertWarned   atomic.Bool
	upsertOff      atomic.Bool
	pending        sync.WaitGroup
}

// New validates the configuration the way Python's startup does
// (validate_role_settings, validate_admin_subjects_settings,
// validate_admin_role_cache_settings, validate_service_account_settings,
// validate_identity_settings) and builds the Service. An error here must
// stop the process: every one of them is a configuration under which the
// Python API refuses to start too, or (marked Go-only below) one this build
// cannot serve safely. No error text contains a key.
func New(cfg Config) (*Service, error) {
	if cfg.Store == nil {
		return nil, errors.New("authn: no ACL store")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	mono := cfg.Mono
	if mono == nil {
		start := time.Now()
		mono = func() time.Duration { return time.Since(start) }
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	tenants, roles := cfg.APIKeyTenants.Reveal(), cfg.APIKeyRoles.Reveal()
	digests := DigestKeys{
		List:    cfg.APIKeyDigests.Reveal(),
		Tenants: cfg.APIKeyDigestTenants.Reveal(),
		Roles:   cfg.APIKeyDigestRoles.Reveal(),
	}

	// validate_identity_settings
	provider := strings.ToLower(pyStrip(cfg.IdentityProvider))
	switch provider {
	case ProviderNone, ProviderBVBRC:
	case providerOIDC:
		// Go-only (plan 2.3, Q2): Python serves it.
		return nil, errors.New("IDENTITY_PROVIDER=oidc is not supported in this build of the Go API; " +
			"run the tenant on the Python API")
	default:
		return nil, fmt.Errorf("identity_provider=%q is not one of [bvbrc none oidc]", cfg.IdentityProvider)
	}
	if provider != ProviderNone {
		if cfg.IdentityCacheTTL > ttlCap {
			return nil, errors.New("identity_cache_ttl_seconds must be <= 300: the cache TTL is the " +
				"revocation lag, and BV-BRC tokens cannot be revoked at all")
		}
		if len(cfg.IssuerAllowlist) == 0 {
			return nil, errors.New("identity_provider=bvbrc requires a non-empty IDENTITY_ISSUER_ALLOWLIST; " +
				"an unpinned SigningSubject lets anyone forge any username")
		}
		for _, u := range cfg.IssuerAllowlist {
			if err := checkIssuerURL(u); err != nil { // Go-only
				return nil, err
			}
		}
	}

	// validate_role_settings
	checkRole := func(role, where string) error {
		if role == "engineer" || role == "manager" {
			return fmt.Errorf("%s uses role %q, which was removed: the role vocabulary is now "+
				"admin | user (see docs/adr/0003-access-control.md)", where, role)
		}
		if r := NormalizeRole(role); r != RoleAdmin && r != RoleUser {
			return fmt.Errorf("%s=%q is not a valid role; valid roles are [admin user]", where, role)
		}
		return nil
	}
	if err := checkRole(cfg.DefaultRole, "default_role"); err != nil {
		return nil, err
	}
	alias := cfg.DefaultRole == roleResearcher
	for _, role := range sortedValues(roles) {
		if err := checkRole(role, "api_key_roles"); err != nil {
			return nil, err
		}
		alias = alias || role == roleResearcher
	}
	// The digest form's roles and tenants are held to the same rules.
	digestAlias := false
	for _, role := range sortedValues(digests.Roles) {
		if err := checkRole(role, "api_key_digest_roles"); err != nil {
			return nil, err
		}
		digestAlias = digestAlias || role == roleResearcher
	}
	// Python compares the RAW setting here (security.py validate_role_settings).
	bearerOn := cfg.IdentityProvider != "" && cfg.IdentityProvider != ProviderNone
	for _, m := range []struct {
		where   string
		tenants map[string]string
	}{{"api_key_tenants", tenants}, {"api_key_digest_tenants", digests.Tenants}} {
		for _, tenant := range sortedValues(m.tenants) {
			if tenant == "" || tenant != pyStrip(tenant) {
				return nil, fmt.Errorf("%s maps a key to tenant %q, which is blank or has "+
					"leading/trailing whitespace; the tenant string is the authorization subject and every "+
					"admin surface names it stripped, so this one could never be shared with, added to a "+
					"group, or revoked", m.where, tenant)
			}
			if bearerOn && strings.Contains(tenant, ":") {
				return nil, fmt.Errorf("%s maps a key to tenant %q, whose ':' collides with a "+
					"bearer subject 'issuer:sub' while an identity provider is enabled; use a colon-free "+
					"tenant name", m.where, tenant)
			}
		}
	}

	// validate_admin_subjects_settings
	admins := make(map[string]bool, len(cfg.AdminSubjects))
	for _, entry := range cfg.AdminSubjects {
		if err := checkAdminSubject(entry); err != nil {
			return nil, err
		}
		admins[entry] = true
	}

	// validate_admin_role_cache_settings, validate_service_account_settings
	if cfg.RoleCacheTTL > ttlCap {
		return nil, fmt.Errorf("admin_role_cache_ttl_seconds=%d exceeds the 300s cap: this TTL is how long "+
			"a REVOKED admin keeps superuser rights on the bearer path (per process)", int(cfg.RoleCacheTTL/time.Second))
	}
	if cfg.DisabledCacheTTL > ttlCap {
		return nil, fmt.Errorf("service_account_disabled_cache_ttl_seconds=%d exceeds the 300s cap: this "+
			"TTL is the revocation lag for disabled service accounts", int(cfg.DisabledCacheTTL/time.Second))
	}

	keys, err := NewKeyTableWithDigests(cfg.APIKeys.Reveal(), tenants, roles, cfg.DefaultRole, digests)
	if err != nil {
		return nil, err
	}

	s := &Service{
		keys:        keys,
		defaultRole: NormalizeRole(cfg.DefaultRole),
		admins:      admins,
		store:       cfg.Store,
		writer:      cfg.Writer,
		log:         log,
		mono:        mono,
		disabledTTL: max(0, cfg.DisabledCacheTTL),
		roleTTL:     max(0, cfg.RoleCacheTTL),
		disabled:    newVerdictCache(verdictCacheMax),
		roles:       newVerdictCache(verdictCacheMax),
		seen:        newDebounce(upsertDebounce, upsertPruneAt),
	}
	if provider == ProviderBVBRC {
		inner := cfg.Provider
		if inner == nil {
			keyTTL := cfg.KeyCacheTTL
			if keyTTL <= 0 {
				keyTTL = -1 // Python: key_ttl <= 0 never reuses a key
			}
			v, err := identity.New(identity.Options{
				Policy:    identity.PolicyTenant,
				Allowlist: cfg.IssuerAllowlist,
				KeyTTL:    keyTTL,
				Timeout:   cfg.HTTPTimeout,
				Now:       now,
				Mono:      mono,
				Fetch:     cfg.Fetch,
				Logger:    log,
			})
			if err != nil {
				return nil, err
			}
			inner = v
		}
		s.provider = identity.NewCache(inner, cfg.IdentityCacheTTL, identity.DefaultCacheMax, now)
	}

	if alias {
		log.Warn("role 'researcher' is a deprecated alias for 'user' (ADR-0003); update DEFAULT_ROLE / API_KEY_ROLES")
	}
	if digestAlias {
		log.Warn("role 'researcher' is a deprecated alias for 'user' (ADR-0003); update API_KEY_DIGEST_ROLES")
	}
	s.warnAdminSubjects(cfg, provider)
	configured := []any{
		slog.Int("api_keys", keys.Len()),
		slog.Any("api_key_fingerprints", keys.Fingerprints()),
		slog.String("identity_provider", provider),
	}
	if n := keys.FromDigests(); n > 0 {
		// Only when the digest form is in use: a tenant without it logs the
		// line it always did.
		configured = append(configured, slog.Int("api_keys_from_digests", n))
	}
	log.Info("authentication configured", configured...)
	return s, nil
}

func checkAdminSubject(entry string) error {
	if entry == "" || entry != pyStrip(entry) {
		return fmt.Errorf("admin_subjects contains %q, which is blank or has leading/trailing whitespace; "+
			"the bearer auth path matches this value verbatim while every admin surface names subjects "+
			"stripped, so it could never be revoked, listed or displayed", entry)
	}
	if n := utf8.RuneCountInString(entry); n > adminSubjectMax {
		return fmt.Errorf("admin_subjects contains an entry of %d characters; the cap is %d (a subject "+
			"is a users primary key, not a document)", n, adminSubjectMax)
	}
	for _, c := range entry {
		if c < 0x20 || c == 0x7f {
			return fmt.Errorf("admin_subjects contains %q, which has control characters; the value is "+
				"echoed into logs and terminals", entry)
		}
	}
	issuer, sub, _ := strings.Cut(entry, ":")
	if issuer == "" || sub == "" {
		return fmt.Errorf("admin_subjects contains %q, which is not a bearer subject: entries must be "+
			"'issuer:subject' with BOTH halves non-empty (e.g. 'bvbrc:alice'). A colon-free value names "+
			"an API-key TENANT; use API_KEY_ROLES for an API-key principal's role", entry)
	}
	return nil
}

// warnAdminSubjects is the two warnings and the count line at the end of
// validate_admin_subjects_settings. The count only, never the values.
func (s *Service) warnAdminSubjects(cfg Config, provider string) {
	n := len(cfg.AdminSubjects)
	if n == 0 {
		return
	}
	if provider == ProviderNone {
		s.log.Warn("ADMIN_SUBJECTS names subject(s) but no identity provider is enabled: no caller can "+
			"present a bearer credential, so the allowlist is inert and this deployment has NO bearer admin",
			slog.Int("subjects", n))
	} else {
		unknown := map[string]bool{}
		for _, e := range cfg.AdminSubjects {
			if !strings.HasPrefix(e, identity.Issuer+":") {
				issuer, _, _ := strings.Cut(e, ":")
				unknown[issuer] = true
			}
		}
		if len(unknown) > 0 {
			s.log.Warn("ADMIN_SUBJECTS uses issuer prefix(es) no token this deployment accepts produces; "+
				"those entries can never match",
				slog.Any("prefixes", sortedKeys(unknown)), slog.String("accepted", identity.Issuer))
		}
	}
	s.log.Info("ADMIN_SUBJECTS: bearer subject(s) allowlisted as admin", slog.Int("subjects", n))
}

// checkIssuerURL refuses a signing-subject URL the key fetch must not use.
// Go-only: Python fetches whatever the allowlist says. The key served there
// decides who every bearer caller is, so it must be an absolute http(s) URL
// without credentials, and plain http only to a loopback address.
func checkIssuerURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("IDENTITY_ISSUER_ALLOWLIST entry %q is not an absolute http(s) URL without userinfo", redactURL(u, raw))
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("IDENTITY_ISSUER_ALLOWLIST entry %q uses plain http to a non-loopback host: "+
				"whoever sits on that path chooses the signing key", raw)
		}
	}
	return nil
}

func redactURL(u *url.URL, raw string) string {
	if u != nil && u.User != nil {
		return u.Redacted()
	}
	if i := strings.LastIndex(raw, "@"); i >= 0 {
		return "<REDACTED>" + raw[i:]
	}
	return raw
}

// ---------------------------------------------------------------------------
// The request path.

// Authenticate implements Authenticator: security.py _authenticate.
func (s *Service) Authenticate(r *http.Request) (Principal, error) {
	apiKey := r.Header.Get("X-API-Key") // "" is absent: APIKeyHeader's `if not api_key`
	if s.provider == nil {
		// Identity layer off: Authorization is not an authentication input,
		// so it is neither honoured nor a conflict.
		return s.fromKey(r.Context(), apiKey)
	}
	credential := bearerCredential(r.Header.Get("Authorization"))
	if credential != "" && apiKey != "" {
		return Principal{}, refuse(http.StatusBadRequest, BothCredentials)
	}
	if credential == "" {
		return s.fromKey(r.Context(), apiKey)
	}
	return s.fromBearer(r.Context(), credential)
}

// fromKey is _principal_from_key_checked.
func (s *Service) fromKey(ctx context.Context, apiKey string) (Principal, error) {
	var p Principal
	keyed := s.keys.Configured() > 0
	if !keyed {
		p = Principal{Tenant: DefaultTenant, Role: s.defaultRole}
	} else {
		if apiKey == "" || !isASCII(apiKey) {
			return Principal{}, refuse(http.StatusUnauthorized, MissingKey)
		}
		rec, ok := s.keys.Lookup(apiKey)
		if !ok {
			return Principal{}, refuse(http.StatusUnauthorized, MissingKey)
		}
		p = Principal{Tenant: rec.Tenant, Role: rec.Role, Credential: CredentialAPIKey, KeyFingerprint: rec.Fingerprint}
	}
	disabled, err := s.serviceAccountDisabled(ctx, p.Tenant, keyed)
	if err != nil {
		return Principal{}, err
	}
	if disabled {
		return Principal{}, refuse(http.StatusUnauthorized, AccountDisabled)
	}
	return p, nil
}

// serviceAccountDisabled is _service_account_disabled, with the failure
// policy of the package comment: fail open only for a verified key
// (keyVerified) and only when the database could not be reached.
func (s *Service) serviceAccountDisabled(ctx context.Context, subject string, keyVerified bool) (bool, error) {
	now := s.mono()
	cached, hit, gen := s.disabled.get(subject, now)
	if s.disabledTTL > 0 && hit {
		return cached, nil
	}
	disabled, err := s.store.ServiceAccountDisabled(ctx, subject)
	if err != nil {
		if ctx.Err() != nil {
			// The caller went away mid-read. Not a verdict; never cached.
			return false, refuse(http.StatusServiceUnavailable, StoreUnavailable)
		}
		if !keyVerified || !unreachable(err) {
			s.warnOutage(&s.disabledWarned, "service-account disabled check failed; refusing the request "+
				"(fail closed): no verified key vouches for this caller, or the ACL database answered "+
				"something this reader will not interpret", err)
			return false, refuse(http.StatusServiceUnavailable, StoreUnavailable)
		}
		s.warnOutage(&s.disabledWarned, "service-account disabled check failed; failing open — API-key auth "+
			"proceeds on the verified key alone, so a disabled account is NOT revoked while this persists", err)
		disabled = false
	} else if s.disabledWarned.CompareAndSwap(true, false) {
		s.log.Warn("service-account disabled check recovered; revocation is being enforced again")
	}
	if s.disabledTTL > 0 {
		s.disabled.put(subject, disabled, now, s.disabledTTL, gen)
	}
	return disabled, nil
}

// unreachable reports whether err is the ACL database not answering at all,
// as opposed to answering with a shape, a value or a state the reader
// refuses (which Python would have read through).
func unreachable(err error) bool {
	var (
		schema    *aclstore.SchemaError
		decode    *aclstore.DecodeError
		integrity *aclstore.IntegrityError
	)
	return errors.Is(err, aclstore.ErrUnavailable) &&
		!errors.As(err, &schema) && !errors.As(err, &decode) && !errors.As(err, &integrity)
}

// warnOutage logs at WARNING the first time and at DEBUG until the lookup
// next succeeds. The error is a store error: a path and a cause, no secret.
func (s *Service) warnOutage(flag *atomic.Bool, msg string, err error) {
	level := slog.LevelDebug
	if flag.CompareAndSwap(false, true) {
		level = slog.LevelWarn
	}
	s.log.Log(context.Background(), level, msg, slog.String("err", err.Error()))
}

// fromBearer is _principal_from_bearer. credential is the header's bytes.
func (s *Service) fromBearer(ctx context.Context, credential string) (Principal, error) {
	// Starlette hands Python the header decoded as latin-1 and Python signs
	// off on its UTF-8 encoding; verify the same bytes, so a token carrying
	// a byte >= 0x80 fails here exactly as it fails there.
	id, err := s.provider.Authenticate(ctx, latin1ToUTF8(credential))
	switch {
	case err == nil:
		if s.providerWarned.CompareAndSwap(true, false) {
			s.log.Warn("identity provider recovered; bearer credentials are being verified again")
		}
	case errors.Is(err, identity.ErrInvalid):
		// Not logged: the reason would be the caller's to choose, per request.
		return Principal{}, refuse(http.StatusUnauthorized, InvalidBearer)
	default:
		// ErrUnavailable, and anything unforeseen: we could not decide, and
		// "we don't know" is never "come in". The text names the pinned
		// key-server URL and a transport error, never the credential.
		if ctx.Err() == nil {
			s.warnOutage(&s.providerWarned, "identity provider unavailable; bearer credentials cannot be "+
				"verified and are answered 503 while this persists", err)
		}
		return Principal{}, refuse(http.StatusServiceUnavailable, ProviderUnavailable)
	}
	if id.Issuer == "" || id.Subject == "" {
		return Principal{}, refuse(http.StatusUnauthorized, InvalidBearer)
	}
	subject := id.Issuer + ":" + id.Subject
	s.scheduleSeen(id, subject)
	p := Principal{
		Tenant:     subject,
		Role:       s.bearerRole(ctx, subject),
		Issuer:     id.Issuer,
		Subject:    id.Subject,
		Token:      settings.NewHidden(credential),
		TokenID:    id.TokenID,
		Credential: CredentialBearer,
	}
	if id.ExpiresAt != nil {
		p.TokenExp = id.ExpiresAt.Unix()
	}
	return p, nil
}

// bearerRole is _bearer_role: RoleAdmin is assigned in exactly two places,
// both an explicit server-side source naming this subject. DEFAULT_ROLE is
// not consulted and must never be.
func (s *Service) bearerRole(ctx context.Context, subject string) string {
	if s.admins[subject] {
		return RoleAdmin // break-glass: no store read
	}
	if s.storedRoleIsAdmin(ctx, subject) {
		return RoleAdmin
	}
	return RoleUser
}

// storedRoleIsAdmin is _stored_role_is_admin: FAIL CLOSED. A store error is
// "not admin"; the request continues as a user.
func (s *Service) storedRoleIsAdmin(ctx context.Context, subject string) bool {
	now := s.mono()
	cached, hit, gen := s.roles.get(subject, now)
	if s.roleTTL > 0 && hit {
		return cached
	}
	admin, err := s.store.StoredRoleIsAdmin(ctx, subject)
	if err != nil {
		admin = false
		if ctx.Err() != nil {
			return false // the caller went away; not a verdict worth keeping
		}
		s.warnOutage(&s.roleWarned, "stored admin-role lookup failed; failing closed — bearer callers "+
			"resolve to the 'user' role and every users.role admin grant is withheld while this persists "+
			"(ADMIN_SUBJECTS still applies)", err)
	} else if s.roleWarned.CompareAndSwap(true, false) {
		s.log.Warn("stored admin-role lookup recovered; users.role grants are being honoured again")
	}
	if s.roleTTL > 0 {
		s.roles.put(subject, admin, now, s.roleTTL, gen)
	}
	return admin
}

// scheduleSeen is _schedule_profile_upsert: the debounced, fire-and-forget
// last-seen write. It can never fail or slow the request. In this build the
// ACL store's writes are not enabled (aclstore.ErrWritesNotEnabled, plan
// 4.4 / Q15): the first attempt learns that, says so once, and no further
// attempt is made for the life of the process.
func (s *Service) scheduleSeen(id identity.Identity, subject string) {
	if s.writer == nil || s.upsertOff.Load() || !s.seen.should(subject, s.mono()) {
		return
	}
	display := cleanStoredText(id.DisplayName)
	issuer := id.Issuer
	s.pending.Add(1)
	go func() {
		defer s.pending.Done()
		ctx, cancel := context.WithTimeout(context.Background(), upsertWriteBudget)
		defer cancel()
		// email "": the BV-BRC token carries no verified-email claim.
		err := s.writer.UpsertSeen(ctx, subject, issuer, "", display)
		switch {
		case err == nil:
		case errors.Is(err, aclstore.ErrWritesNotEnabled):
			if s.upsertOff.CompareAndSwap(false, true) {
				s.log.Info("user profile upsert is not enabled in this build; last-seen stays with the Python API")
			}
		default:
			level := slog.LevelDebug
			if s.upsertWarned.CompareAndSwap(false, true) {
				level = slog.LevelWarn
			}
			s.log.Log(context.Background(), level, "user profile upsert failed", slog.String("err", err.Error()))
		}
	}()
}

// Drain waits for in-flight last-seen writes (drain_profile_upserts). Call
// it at shutdown, before the store closes.
func (s *Service) Drain() { s.pending.Wait() }

// ResetDisabledCache is reset_disabled_cache: drop the memoized disabled
// lookups and void the ones in flight.
func (s *Service) ResetDisabledCache() { s.disabled.reset() }

// ResetRoleCache is reset_role_cache.
func (s *Service) ResetRoleCache() { s.roles.reset() }

// ResetIdentityCache drops every cached verified credential.
func (s *Service) ResetIdentityCache() {
	if c, ok := s.provider.(*identity.Cache); ok {
		c.Clear()
	}
}

// ---------------------------------------------------------------------------
// Text helpers with Python's exact rules.

// bearerCredential is _bearer_credential over the header's raw bytes, each
// byte one latin-1 character as Starlette decodes it: strip, drop an
// optional case-insensitive "Bearer ", strip. "" means no credential.
func bearerCredential(h string) string {
	h = stripLatin1(h)
	if len(h) >= 7 && strings.EqualFold(h[:6], "bearer") && h[6] == ' ' {
		h = stripLatin1(h[7:])
	}
	return h
}

// latin1Space is str.isspace() for a latin-1 character.
func latin1Space(b byte) bool {
	return (b >= 0x09 && b <= 0x0d) || (b >= 0x1c && b <= 0x20) || b == 0x85 || b == 0xa0
}

func stripLatin1(s string) string {
	for len(s) > 0 && latin1Space(s[0]) {
		s = s[1:]
	}
	for len(s) > 0 && latin1Space(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	return s
}

// latin1ToUTF8 is bytes.decode("latin-1") followed by str.encode("utf-8").
func latin1ToUTF8(s string) string {
	if isASCII(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		b.WriteRune(rune(s[i]))
	}
	return b.String()
}

// pyStrip is str.strip(): Unicode White_Space plus U+001C..U+001F.
func pyStrip(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f) })
}

// cleanStoredText is clean_stored_text: drop control characters, then keep
// the first 256 characters.
func cleanStoredText(v string) string {
	var b strings.Builder
	n := 0
	for _, r := range v {
		if r <= 0x1f || r == 0x7f {
			continue
		}
		if n == profileClaimMax {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func sortedValues(m map[string]string) []string {
	set := map[string]bool{}
	for _, v := range m {
		set[v] = true
	}
	return sortedKeys(set)
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
