package authn

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestInterim(t *testing.T) {
	cases := []struct {
		name   string
		a      Interim
		hdr    map[string]string
		status int // 0 = admitted
		role   string
	}{
		{"keyless", Interim{DefaultRole: "researcher"}, nil, 0, "user"},
		{"keyless with a key", Interim{DefaultRole: "user"}, map[string]string{"X-API-Key": "x"}, 0, "user"},
		{"keyed, no key", Interim{KeysConfigured: true}, nil, 401, ""},
		{"keyed, non-ascii key", Interim{KeysConfigured: true}, map[string]string{"X-API-Key": "k\xe9"}, 401, ""},
		{"keyed, a key", Interim{KeysConfigured: true}, map[string]string{"X-API-Key": "k"}, 503, ""},
		{"keyed, bearer ignored without provider", Interim{KeysConfigured: true}, map[string]string{"Authorization": "Bearer t"}, 401, ""},
		{"provider, bearer", Interim{IdentityProvider: "bvbrc"}, map[string]string{"Authorization": "Bearer t"}, 503, ""},
		{"provider, both", Interim{IdentityProvider: "bvbrc"}, map[string]string{"Authorization": "t", "X-API-Key": "k"}, 400, ""},
		{"provider none spelled", Interim{IdentityProvider: "none", KeysConfigured: true}, map[string]string{"Authorization": "t", "X-API-Key": "k"}, 503, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/v1/version", nil)
		for k, v := range c.hdr {
			r.Header.Set(k, v)
		}
		p, err := c.a.Authenticate(r)
		if c.status == 0 {
			if err != nil || p.Tenant != DefaultTenant || p.Role != c.role {
				t.Errorf("%s: %+v %v", c.name, p, err)
			}
			continue
		}
		var ae *Error
		if !errors.As(err, &ae) || ae.Status != c.status {
			t.Errorf("%s: got %v, want %d", c.name, err, c.status)
		}
		if c.status == http.StatusUnauthorized && ae.Detail != MissingKey {
			t.Errorf("%s: detail %q", c.name, ae.Detail)
		}
	}
}
