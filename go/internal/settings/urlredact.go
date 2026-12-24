package settings

import (
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// URLPlaceholder is what RedactURL shows for a value it cannot parse as an
// absolute URL: such a value is never shown, since what part of it is a
// credential cannot be told.
const URLPlaceholder = "<unparsable URL>"

// RedactURL is the one form in which a configured URL is shown: in GET
// /v1/config, in the admin probe details and in every textual view of
// Settings (the start-up DEBUG dump included).
//
// The value is parsed with net/url. Userinfo is taken only from the
// authority (everything before the last "@" of the part between "//" and
// the first "/", "?" or "#"), so an "@" in the path, query or fragment is
// never mistaken for one. The result:
//
//   - "" stays "";
//   - a comma-separated list is redacted element by element;
//   - a value that does not parse, has no scheme, or is opaque
//     ("user:pw@host") is URLPlaceholder;
//   - a URL without userinfo, query or fragment is returned unchanged;
//   - otherwise scheme://host[:port]/path: userinfo, query and fragment
//     removed; when userinfo was present the host is lower-cased and a
//     numeric port is written without leading zeros (the hostname and port
//     a URL parser reports).
func RedactURL(raw string) string {
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, ",") {
		parts := strings.Split(raw, ",")
		for i, p := range parts {
			parts[i] = redactOneURL(p)
		}
		return strings.Join(parts, ",")
	}
	return redactOneURL(raw)
}

func redactOneURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Opaque != "" {
		return URLPlaceholder
	}
	if u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == "" && !strings.Contains(raw, "#") {
		return raw
	}
	host := u.Host
	if u.User != nil {
		host = strings.ToLower(u.Hostname())
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err == nil {
				p = strconv.Itoa(n)
			}
			host += ":" + p
		}
	}
	out := url.URL{Scheme: u.Scheme, Host: host, Path: u.Path, RawPath: u.RawPath}
	return out.String()
}

// redactURLValue is v (a string, a list of strings or a map of strings)
// with every string passed through RedactURL; any other kind is returned
// as is.
func redactURLValue(v reflect.Value) reflect.Value {
	switch v.Kind() {
	case reflect.String:
		return reflect.ValueOf(RedactURL(v.String()))
	case reflect.Slice:
		if v.Type().Elem().Kind() != reflect.String {
			return v
		}
		out := make([]string, v.Len())
		for i := range out {
			out[i] = RedactURL(v.Index(i).String())
		}
		return reflect.ValueOf(out)
	case reflect.Map:
		if v.Type().Elem().Kind() != reflect.String || v.Type().Key().Kind() != reflect.String {
			return v
		}
		out := make(map[string]string, v.Len())
		for _, k := range v.MapKeys() {
			out[k.String()] = RedactURL(v.MapIndex(k).String())
		}
		return reflect.ValueOf(out)
	}
	return v
}

// minCredentialPart is the shortest userinfo name or query value of a
// configured URL that CredentialValues reports: shorter ones ("1", "on")
// are not credentials, and replacing them in a text would only shred it.
// A Secret-class value and a URL password are reported whatever their
// length.
const minCredentialPart = 4

// CredentialValues are the configured values that must never appear in
// text the API passes on from elsewhere (an upstream answer placed in an
// admin response or a log line): every set Secret-class value, the ones of
// fields this build does not read (GOWE_TOKEN) included (strings,
// list elements, map keys — the API keys of API_KEY_TENANTS and
// API_KEY_ROLES; a numeric secret is not a credential and is left out),
// and, of every URL-typed field and every Secret-class value that parses
// as a URL (the DSNs), the password, "user:password", the user name and
// every query value. Longest first, without duplicates.
func (s Settings) CredentialValues() []string {
	seen := map[string]bool{}
	add := func(v string, min int) {
		if len(v) >= min && v != "" {
			seen[v] = true
		}
	}
	addURL := func(raw string) {
		for _, one := range strings.Split(raw, ",") {
			u, err := url.Parse(strings.TrimSpace(one))
			if err != nil {
				continue
			}
			if u.User != nil {
				name := u.User.Username()
				add(name, minCredentialPart)
				if pw, ok := u.User.Password(); ok {
					add(pw, 1)
					add(name+":"+pw, 1)
				}
				add(u.User.String(), minCredentialPart)
			}
			for _, vals := range u.Query() {
				for _, q := range vals {
					add(q, minCredentialPart)
				}
			}
			if u.RawQuery != "" {
				add(u.RawQuery, minCredentialPart)
			}
		}
	}
	addAny := func(v any, secret bool) {
		min := minCredentialPart
		if secret {
			min = 1
		}
		switch x := v.(type) {
		case string:
			if secret {
				add(x, 1)
			}
			addURL(x)
		case []string:
			for _, e := range x {
				if secret {
					add(e, 1)
				}
				addURL(e)
			}
		case map[string]string:
			for k, e := range x {
				if secret {
					add(k, min)
				}
				addURL(e)
			}
		}
	}
	addAny(s.phase0Secrets.Reveal(), true)
	v := reflect.ValueOf(&s).Elem()
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("env")
		if tag == "" {
			continue
		}
		f, _ := Lookup(tag)
		fv := v.Field(i)
		if r, ok := fv.Interface().(revealer); ok {
			addAny(r.revealAny(), true)
			continue
		}
		if f.URL {
			addAny(fv.Interface(), false)
		}
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) > len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}
