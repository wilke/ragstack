package authn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
)

// The decision table is generated FROM THE PYTHON CODE by
// testdata/gen_decisions.py: every row is one call of
// ragstack.api.security._authenticate. This test rebuilds each row's
// situation for the Go Service and requires the same status, detail and
// principal — except for the rows named in exceptions below, where Go
// deliberately refuses a request Python admits or crashes on. There is no
// row, named or not, where Go admits what Python refuses, or admits it as
// somebody else: the loop checks that independently of the exception list.

type decisionFile struct {
	Now     int64 `json:"now"`
	Configs map[string]struct {
		APIKeys          []string          `json:"api_keys"`
		APIKeyTenants    map[string]string `json:"api_key_tenants"`
		APIKeyRoles      map[string]string `json:"api_key_roles"`
		DefaultRole      string            `json:"default_role"`
		IdentityProvider string            `json:"identity_provider"`
		AdminSubjects    []string          `json:"admin_subjects"`
		KeyServer        string            `json:"key_server"`
	} `json:"configs"`
	Stores      map[string]json.RawMessage `json:"stores"`
	Credentials map[string]struct {
		Key  string    `json:"key"`
		Auth *tokenRef `json:"auth"`
	} `json:"credentials"`
	ConfigOrder     []string   `json:"config_order"`
	StoreOrder      []string   `json:"store_order"`
	CredentialOrder []string   `json:"credential_order"`
	Expectations    []expected `json:"expectations"`
	Table           [][][]int  `json:"table"`
}

type tokenRef struct {
	Vector string `json:"vector"`
	Sign   string `json:"sign"`
	Pre    string `json:"pre"`
	Post   string `json:"post"`
}

type expected struct {
	Status   int         `json:"status"`
	Detail   string      `json:"detail"`
	Tenant   string      `json:"tenant"`
	Role     string      `json:"role"`
	Issuer   string      `json:"issuer"`
	Subject  string      `json:"subject"`
	TokenID  string      `json:"token_id"`
	TokenExp json.Number `json:"token_exp"`
	HasToken bool        `json:"has_token"`
}

// latin1 turns a generator header value (one code point per header byte)
// into the bytes on the wire.
func latin1(t testing.TB, s string) string {
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xff {
			t.Fatalf("header value has a code point above U+00FF: %q", s)
		}
		b = append(b, byte(r))
	}
	return string(b)
}

// exception is a deliberate difference from Python. When applies, Go must
// answer status/detail instead of Python's result.
type exception struct {
	name    string
	why     string
	applies func(config, store, cred string, py expected) bool
	status  int
	detail  string
}

var exceptions = []exception{
	{
		name: "keyless-store-error-fails-closed",
		why: "No API_KEYS configured and the ACL store cannot answer the disabled check on the " +
			"\"default\" tenant. Python fails open (security.py:310-320) because a key was verified; " +
			"here no credential was verified, so Go answers 503. Stricter.",
		applies: func(config, store, _ string, py expected) bool {
			return store == "error" && strings.Contains(config, "keyless") && py.Status == 200 && !py.HasToken
		},
		status: http.StatusServiceUnavailable, detail: StoreUnavailable,
	},
	{
		name: "expiry-overflow-is-a-refusal",
		why: "expiry=inf or 1e400 makes Python's int(float(raw)) raise OverflowError, which " +
			"identity/bvbrc.py:_expiry does not catch: an unhandled 500. Go answers the 401 every " +
			"other malformed expiry gets. Neither admits.",
		applies: func(_, _, _ string, py expected) bool {
			return py.Status == 500 && py.Detail == "unhandled OverflowError"
		},
		status: http.StatusUnauthorized, detail: InvalidBearer,
	},
	{
		name: "expiry-grammar-is-narrower",
		why: "A validly signed token whose expiry is spelled with digit-group underscores, or is " +
			"beyond ±1e15 seconds, is accepted by Python's float()/int(); Go refuses to parse it, " +
			"before any key fetch (so also where Python answers 503 with the key server down). " +
			"BV-BRC issues plain integers. Stricter.",
		applies: func(_, _, cred string, py expected) bool {
			return (cred == "auth_signed_expiry_underscores" || cred == "auth_signed_expiry_huge") &&
				(py.HasToken || py.Status == http.StatusServiceUnavailable)
		},
		status: http.StatusUnauthorized, detail: InvalidBearer,
	},
}

func TestDecisionTableMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/decisions.json")
	if err != nil {
		t.Fatal(err)
	}
	var df decisionFile
	if err := json.Unmarshal(raw, &df); err != nil {
		t.Fatal(err)
	}
	vec := loadVectors(t)
	if df.Now != vec.Now {
		t.Fatalf("decisions.json was generated for now=%d, the vectors say %d", df.Now, vec.Now)
	}
	key := signingKey(t)
	ks := newKeyServer(t)
	clock := newClock(df.Now)

	header := func(ref *tokenRef) string {
		if ref == nil {
			return ""
		}
		body := ""
		switch {
		case ref.Vector != "":
			body = vec.token(t, ref.Vector)
		case ref.Sign != "":
			body = signToken(t, key, ref.Sign) // UTF-8 on the wire, as the generator's
		}
		return latin1(t, ref.Pre) + body + latin1(t, ref.Post)
	}

	rows, used := 0, map[string]int{}
	for ci, cname := range df.ConfigOrder {
		cfg := df.Configs[cname]
		for si, sname := range df.StoreOrder {
			var store aclstore.Reader
			if string(df.Stores[sname]) == `"error"` {
				f := newFakeStore()
				f.fail(errDown)
				store = f
			} else {
				var users []aclstore.User
				if err := json.Unmarshal(df.Stores[sname], &users); err != nil {
					t.Fatal(err)
				}
				for i := range users {
					if users[i].Kind == "" {
						users[i].Kind = aclstore.KindHuman // UserRecord's default
					}
				}
				store = aclstore.NewMemory(aclstore.MemoryData{Users: users})
			}
			for ki, kname := range df.CredentialOrder {
				rows++
				cred := df.Credentials[kname]
				py := df.Expectations[df.Table[ci][si][ki]]
				// A fresh Service per row, as the generator resets every cache.
				s, err := New(Config{
					APIKeys:          settings.NewHidden(cfg.APIKeys),
					APIKeyTenants:    settings.NewHidden(cfg.APIKeyTenants),
					APIKeyRoles:      settings.NewHidden(cfg.APIKeyRoles),
					DefaultRole:      cfg.DefaultRole,
					AdminSubjects:    cfg.AdminSubjects,
					IdentityProvider: cfg.IdentityProvider,
					IssuerAllowlist:  vec.Allowlist,
					IdentityCacheTTL: 300 * time.Second,
					KeyCacheTTL:      24 * time.Hour,
					DisabledCacheTTL: 30 * time.Second,
					RoleCacheTTL:     30 * time.Second,
					Store:            store,
					Now:              clock.now,
					Mono:             clock.mono,
					Fetch: func(ctx context.Context, u string) ([]byte, error) {
						if cfg.KeyServer == "down" {
							return nil, errors.New("connection refused")
						}
						return ks.fetch(ctx, u)
					},
				})
				if err != nil {
					t.Fatalf("%s: %v", cname, err)
				}
				where := fmt.Sprintf("%s / %s / %s", cname, sname, kname)
				want, wantStatus, wantDetail := py, py.Status, py.Detail
				for _, ex := range exceptions {
					if ex.applies(cname, sname, kname, py) {
						used[ex.name]++
						wantStatus, wantDetail = ex.status, ex.detail
						if wantStatus == http.StatusOK {
							t.Fatalf("exception %s admits: an exception may only refuse", ex.name)
						}
						break
					}
				}
				p, err := s.Authenticate(request(context.Background(), latin1(t, cred.Key), header(cred.Auth)))
				gotStatus, gotDetail := http.StatusOK, ""
				if err != nil {
					var ae *Error
					if !errors.As(err, &ae) {
						t.Fatalf("%s: error is not an *Error: %v", where, err)
					}
					gotStatus, gotDetail = ae.Status, ae.Detail
				}
				// Never looser than Python, whatever the exception list says.
				if gotStatus == http.StatusOK && py.Status != http.StatusOK {
					t.Fatalf("%s: Go ADMITS what Python refuses with %d %q", where, py.Status, py.Detail)
				}
				if gotStatus != wantStatus || gotDetail != wantDetail {
					t.Errorf("%s: Go %d %q, want %d %q (Python %d %q)", where, gotStatus, gotDetail, wantStatus, wantDetail, py.Status, py.Detail)
					continue
				}
				if gotStatus != http.StatusOK {
					continue
				}
				exp := fmt.Sprint(p.TokenExp)
				if p.Tenant != want.Tenant || p.Role != want.Role || p.Issuer != want.Issuer || p.Subject != want.Subject ||
					p.TokenID != want.TokenID || exp != want.TokenExp.String() || !p.Token.IsEmpty() != want.HasToken {
					t.Errorf("%s: principal {%s %s %s %s %s %s token=%v}, Python %+v", where,
						p.Tenant, p.Role, p.Issuer, p.Subject, p.TokenID, exp, !p.Token.IsEmpty(), want)
				}
				// The Go-only fields follow from the path taken.
				wantCred := CredentialNone
				switch {
				case want.HasToken:
					wantCred = CredentialBearer
				case len(cfg.APIKeys) > 0:
					wantCred = CredentialAPIKey
				}
				if p.Credential != wantCred || (p.KeyFingerprint != "") != (wantCred == CredentialAPIKey) {
					t.Errorf("%s: credential %q fingerprint %q", where, p.Credential, p.KeyFingerprint)
				}
				if want.HasToken && p.Token.Reveal() != header(&tokenRef{Vector: cred.Auth.Vector, Sign: cred.Auth.Sign}) {
					t.Errorf("%s: the principal's token is not the presented credential", where)
				}
			}
		}
	}
	if want := len(df.ConfigOrder) * len(df.StoreOrder) * len(df.CredentialOrder); rows != want || rows < 4000 {
		t.Fatalf("%d rows replayed, table has %d", rows, want)
	}
	for _, ex := range exceptions {
		if used[ex.name] == 0 {
			t.Errorf("exception %s matched no row: remove it or fix the generator", ex.name)
		}
		t.Logf("exception %-34s %4d rows: %s", ex.name, used[ex.name], ex.why)
	}
	t.Logf("%d rows replayed against Python's decisions", rows)
}
