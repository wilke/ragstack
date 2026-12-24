package settings

import (
	"math"
	"reflect"
	"strings"
	"testing"
)

// The Python results in these tables were obtained by running
// ragstack.config.Settings() (pydantic 2.13.4, pydantic-settings 2.14.2) on
// each value; TestBadValuesAgreeWithPython re-runs a cross-section of them
// against Python whenever an interpreter with pydantic-settings is present.

func TestParseBool(t *testing.T) {
	cases := []struct {
		in      string
		want    bool
		wantErr bool
	}{
		{"true", true, false}, {"TRUE", true, false}, {"True", true, false},
		{"yes", true, false}, {"Y", true, false}, {"on", true, false}, {"1", true, false}, {"t", true, false},
		{"false", false, false}, {"0", false, false}, {"off", false, false}, {"N", false, false}, {"f", false, false},
		// pydantic does NOT strip a bool (it does strip an int or a float).
		{" true", false, true}, {"true ", false, true}, {"true\n", false, true}, {"\ttrue", false, true},
		{"", false, true}, {"2", false, true}, {"tru", false, true}, {"enabled", false, true},
	}
	for _, c := range cases {
		got, err := ParseBool(c.in)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("ParseBool(%q) = %v, %v; want %v, err=%v", c.in, got, err, c.want, c.wantErr)
		}
	}
}

func TestParseInt(t *testing.T) {
	ok := map[string]int64{
		"5": 5, " 5": 5, "5 ": 5, "\t5\n": 5, " 5": 5, "+5": 5, "-5": -5, "05": 5, "00": 0,
		"-0": 0, "+0": 0, "1_000": 1000, "1_0": 10,
		// A fraction of zeros only is accepted (pydantic's int-from-float).
		"5.0": 5, "5.00": 5, " 5.0 ": 5, "1_0.0": 10, "-1_0.0": -10, "-00.000": 0, "0.0": 0,
	}
	for in, want := range ok {
		got, err := ParseInt(in)
		if err != nil || got != want {
			t.Errorf("ParseInt(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	bad := []string{"", "1__0", "_1", "5_", "1_", "+_1", "5.", "5.5", "5.000000001", "0x10", "0b1", "0o7",
		"1e3", "5.0e0", "1.0_0", "5_0.0_0", "1 0", "٣", "١٢",
		// Python accepts this (unbounded int); Go refuses what int64 cannot hold.
		"9223372036854775808"}
	for _, in := range bad {
		if got, err := ParseInt(in); err == nil {
			t.Errorf("ParseInt(%q) = %d, want an error", in, got)
		}
	}
}

func TestParseFloat(t *testing.T) {
	ok := map[string]float64{
		"2": 2, " 2.5": 2.5, "2.5 ": 2.5, " 2.5": 2.5, "1e3": 1000, ".5": 0.5, "5.": 5, "1.e3": 1000,
		"+.5e-3": 0.0005, "1_000.000_1": 1000.0001, "1_0.5": 10.5, "1_000": 1000,
		// pydantic-core drops single inner underscores ANYWHERE, unlike
		// Python's float(): all of these parse in Settings().
		"1._5": 1.5, "1_.5": 1.5, "._5": 0.5, "5_._5": 5.5, "+_1": 1, "1_e3": 1000, "1e_3": 1000,
		"1e+_3": 1000, "1e_+3": 1000, "1e3_0": 1e30,
		"inf": math.Inf(1), "+inf": math.Inf(1), "-inf": math.Inf(-1), "Infinity": math.Inf(1),
		"iNfInItY": math.Inf(1), "inF": math.Inf(1), "in_f": math.Inf(1),
		// Overflow is inf in Python, not an error.
		"1e400": math.Inf(1), "-1e400": math.Inf(-1),
	}
	for in, want := range ok {
		got, err := ParseFloat(in)
		if err != nil || got != want {
			t.Errorf("ParseFloat(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"nan", "-nan", "+nan", "NaN"} {
		if got, err := ParseFloat(in); err != nil || !math.IsNaN(got) {
			t.Errorf("ParseFloat(%q) = %v, %v; want NaN", in, got, err)
		}
	}
	bad := []string{"", " ", "0x1p4", "_1.5", "1.5_", "1__5", "_inf", "nan_", "1e3_", "in f", "1e", "e3",
		"1 5", "١", "٣.5", "None", "null"}
	for _, in := range bad {
		if got, err := ParseFloat(in); err == nil {
			t.Errorf("ParseFloat(%q) = %v, want an error", in, got)
		}
	}
}

func TestCtlStrictHelpersUnchanged(t *testing.T) {
	// The moved ctl helpers keep their stricter syntax: no whitespace, no
	// ".0" for an int, no inf/nan for a float.
	for in, want := range map[string]bool{"5": true, "1_000": true, "-5": true, " 5": false, "5.0": false, "1__0": false} {
		if IsDecimalInt(in) != want {
			t.Errorf("IsDecimalInt(%q) = %v", in, !want)
		}
	}
	for in, want := range map[string]bool{"5.": true, ".5": true, "1e3": true, "1_0.5": true, "inf": false, "0x1p4": false, " 1": false} {
		if IsDecimalFloat(in) != want {
			t.Errorf("IsDecimalFloat(%q) = %v", in, !want)
		}
	}
	if err := PydanticBool("yes"); err != nil {
		t.Errorf("PydanticBool(yes) = %v", err)
	}
	if err := PydanticBool("x"); err == nil || err.Error() != `"x" is not a boolean (true|false|1|0|yes|no|on|off)` {
		t.Errorf("PydanticBool(x) error text changed: %v", err)
	}
	if _, err := SplitURLList("K", ","); err == nil || !strings.Contains(err.Error(), "env unset-surface") {
		t.Errorf("SplitURLList empty error text changed: %v", err)
	}
	if got, err := SplitURLList("K", `[" a ",""]`); err != nil || !reflect.DeepEqual(got, []string{"a"}) {
		t.Errorf("SplitURLList trims JSON elements: %v %v", got, err)
	}
}

func TestSplitListEnv(t *testing.T) {
	ok := map[string][]string{
		"": {}, " ": {}, ",,": {}, "[]": {},
		"a, b ,,c":                      {"a", "b", "c"},
		`["a"," b ",""]`:                {"a", " b ", ""}, // JSON elements are NOT stripped
		` ["a"] `:                       {"a"},
		`["a,b"]`:                       {"a,b"},
		`"x"`:                           {`"x"`},     // not "[": a comma list of one
		"null":                          {"null"},    // ditto
		`{"a":1}`:                       {`{"a":1}`}, // ditto
		"http://h1:8000,http://h2:8000": {"http://h1:8000", "http://h2:8000"},
	}
	for in, want := range ok {
		got, err := SplitListEnv(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("SplitListEnv(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"[", `[1]`, `["a", 1]`, `[null]`, `["a"] x`} {
		if got, err := SplitListEnv(in); err == nil {
			t.Errorf("SplitListEnv(%q) = %q, want an error", in, got)
		}
	}
}

func TestJSONKinds(t *testing.T) {
	if got, err := ParseJSONList(` ["a", " b "]` + "\n"); err != nil || !reflect.DeepEqual(got, []string{"a", " b "}) {
		t.Errorf("ParseJSONList = %q, %v", got, err)
	}
	for _, in := range []string{"", " ", "a,b", "*", `[1]`, `{"a":"b"}`, `["a"] x`} {
		if _, err := ParseJSONList(in); err == nil {
			t.Errorf("ParseJSONList(%q): want an error", in)
		}
	}
	if _, err := ParseJSONList("null"); err != errNull {
		t.Errorf("ParseJSONList(null) = %v, want errNull (the default applies)", err)
	}
	if got, err := ParseJSONMap(` {"k":"t", "k":"u"} `); err != nil || !reflect.DeepEqual(got, map[string]string{"k": "u"}) {
		t.Errorf("ParseJSONMap = %v, %v (Python: last duplicate wins)", got, err)
	}
	for _, in := range []string{"", `{"k":1}`, `{"k":null}`, `[]`} {
		if _, err := ParseJSONMap(in); err == nil {
			t.Errorf("ParseJSONMap(%q): want an error", in)
		}
	}
	if got, err := ParseJSONListMap(`{"t":["a"]}`); err != nil || !reflect.DeepEqual(got, map[string][]string{"t": {"a"}}) {
		t.Errorf("ParseJSONListMap = %v, %v", got, err)
	}
	for _, in := range []string{`{"t":"a"}`, `{"t":null}`, `{"t":[1]}`} {
		if _, err := ParseJSONListMap(in); err == nil {
			t.Errorf("ParseJSONListMap(%q): want an error", in)
		}
	}
}

func TestParseExtraBody(t *testing.T) {
	for _, in := range []string{"", " ", "{}", `{"a":1}`, ` {"a":1} `, `{"ok": 1.0}`, `{"modality":"codon"}`} {
		if _, err := ParseExtraBody(in); err != nil {
			t.Errorf("ParseExtraBody(%q) = %v", in, err)
		}
	}
	got, _ := ParseExtraBody(`{"a":1e3}`)
	if got["a"].(interface{ String() string }).String() != "1e3" {
		t.Errorf("numbers are kept as written: %v", got)
	}
	bad := []string{"x", "[]", "null", `"s"`, `{"model":"x"}`, `{"input":"x"}`, `{"api_key":"x"}`,
		`{"a":{"Authorization":1}}`, `{"a":[{"x_api_key":1}]}`, `{"apiKey":1}`, `{"accessToken":1}`,
		`{"a":NaN}`, `{"a": 1e400}`, `{"a":1} x`,
		`{"a":"` + strings.Repeat("x", 4090) + `"}`}
	for _, in := range bad {
		if _, err := ParseExtraBody(in); err == nil {
			t.Errorf("ParseExtraBody(%.40q): want an error", in)
		}
	}
}

func TestSecretLike(t *testing.T) {
	for k, want := range map[string]bool{
		"api_key": true, "apiKey": true, "accessToken": true, "api-secret": true, "Authorization": true,
		"key": true, "x_api_key": true, "HTTPKey": true, "my_password": true,
		"modality": false, "keyword": false, "tokens": false, "monkey": false, "max_tokens": false,
	} {
		if secretLike(k) != want {
			t.Errorf("secretLike(%q) = %v, want %v", k, !want, want)
		}
	}
}

func TestParsePrefix(t *testing.T) {
	ok := map[string]string{
		`"query: "`:   "query: ",
		"query: ":     "query: ",
		`"x`:          `"x`, // starts with " but does not end with it: verbatim
		`"query: "x`:  `"query: "x`,
		`""`:          "",
		`"a\nb"`:      "a\nb",
		"Instruct: t": "Instruct: t",
	}
	for in, want := range ok {
		if got, err := ParsePrefix("EMBEDDING_QUERY_PREFIX", in); err != nil || got != want {
			t.Errorf("ParsePrefix(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{`"\u0000"`, `"\x"`, "a\rb", strings.Repeat("é", 2001)} {
		if _, err := ParsePrefix("EMBEDDING_QUERY_PREFIX", in); err == nil {
			t.Errorf("ParsePrefix(%.20q): want an error", in)
		}
	}
	if _, err := ParsePrefix("P", strings.Repeat("é", 2000)); err != nil {
		t.Errorf("2000 characters (not bytes) is the cap: %v", err)
	}
}

func TestParseNormalize(t *testing.T) {
	ok := map[string][]string{
		"": {}, "[]": {}, "uppercase,,": {"uppercase"},
		"uppercase,strip_whitespace":   {"strip_whitespace", "uppercase"},
		`["uppercase", " uppercase "]`: {"uppercase"},
		` [ "uppercase" ] `:            {"uppercase"},
	}
	for in, want := range ok {
		if got, err := ParseNormalize(in); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ParseNormalize(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"bogus", `[1]`, `"uppercase"`, "[", "UPPERCASE"} {
		if _, err := ParseNormalize(in); err == nil {
			t.Errorf("ParseNormalize(%q): want an error", in)
		}
	}
}

func TestParseEnum(t *testing.T) {
	if got, err := ParseEnum(" FLOAT32 ", []string{"float32", "float16"}, true); err != nil || got != "float32" {
		t.Errorf("folded enum = %q, %v", got, err)
	}
	if _, err := ParseEnum("", []string{"float32", "float16"}, true); err == nil {
		t.Error("empty enum value: want an error (Python refuses QDRANT_VECTOR_DATATYPE='')")
	}
	if _, err := ParseEnum("Fixed", []string{"fixed"}, false); err == nil {
		t.Error("CHUNK_METHOD compares verbatim: want an error")
	}
}

func TestURLAllowed(t *testing.T) {
	allow := []string{"http://localhost", "http://127.0.0.1:8000"}
	for u, want := range map[string]bool{
		"http://localhost:9005/v1":  true, // no port in the entry: any port
		"http://LOCALHOST/v1":       true, // urlsplit lower-cases the host
		"http://localhost.evil.com": false,
		"https://localhost":         false,
		"http://127.0.0.1:8000/x":   true,
		"http://127.0.0.1:8001/x":   false,
		"http://127.0.0.1/x":        false, // the entry pins a port
		"localhost:8000":            false,
		"http://localhost:99999":    false, // bad port: ValueError -> refused
		"":                          false,
	} {
		if got := URLAllowed(u, allow); got != want {
			t.Errorf("URLAllowed(%q) = %v, want %v", u, got, want)
		}
	}
	if URLAllowed("http://localhost", nil) {
		t.Error("an empty allowlist permits nothing")
	}
}
