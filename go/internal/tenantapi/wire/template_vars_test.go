package wire

import "testing"

// template_vars values that do not decode to valid UTF-8 are flagged at
// decode (encoding/json would hold them as U+FFFD without a trace).
func TestUnencodableTemplateVars(t *testing.T) {
	for body, want := range map[string]map[string]bool{
		`{"query":"q","template_vars":{"c":"\ud800"}}`:            {"c": true},
		`{"query":"q","template_vars":{"c":"a\udc00"}}`:           {"c": true},
		`{"query":"q","template_vars":{"c":"\ud800A","d":"ok"}}`:  {"c": true},
		`{"query":"q","template_vars":{"c":"\ud800\\udc00"}}`:     {"c": true},
		`{"query":"q","template_vars":{"c":"🧬","d":"\\u"}}`:       nil,
		`{"query":"q","template_vars":{"c":"\\ud800"}}`:           nil,
		`{"query":"q","template_vars":{"c":"\ud800","c":"fine"}}`: nil,
		`{"query":"q","template_vars":{"c":"\uDBFF"}}`:            {"c": true},
		`{"query":"q","template_vars":{"c":"é ok é \"\ud800\""}}`: {"c": true},
	} {
		r, err := DecodeQueryRequest([]byte(body), DecodeOptions{AllowUnknown: true})
		if err != nil {
			t.Errorf("%s: %v", body, err)
			continue
		}
		if len(r.UnencodableTemplateVars) != len(want) {
			t.Errorf("%s: %v, want %v", body, r.UnencodableTemplateVars, want)
		}
		for k := range want {
			if !r.UnencodableTemplateVars[k] {
				t.Errorf("%s: %q not flagged", body, k)
			}
		}
	}
	if validStringLiteral([]byte("\"a\xffb\"")) {
		t.Error("invalid UTF-8 bytes not flagged")
	}
}
