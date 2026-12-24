package settings

// A reader for tenant.env / secrets.env files, in the strict grammar the
// control plane writes (internal/ctl/envfile, which this package may not
// import): the subset of shell-sourcing syntax that systemd's
// EnvironmentFile= reads identically.
//
//	KEY=value          unquoted; no '$', no quote, no ` #`, no shell metachar
//	KEY='literal'      no "'" inside
//	KEY="escaped"      only \\ and \" are escapes; other backslashes literal; no '$'
//	# comment / ; comment / blank lines; a comment after a closing quote is
//	refused (strict), as are `export`, line continuations and `$`.
//
// The last assignment of a key wins. A UTF-8 BOM and CRLF endings are
// accepted. A test in internal/ctl/envfile checks this reader against the
// ctl's Parse on the same inputs.
//
// This is NOT python-dotenv's grammar (which pydantic-settings uses for its
// own .env file): dotenv expands ${VAR}, decodes "\n" inside double quotes,
// accepts `export` and inline comments. The Go API is handed a tenant.env;
// Python is handed the same file as process environment, so the grammar that
// matters is the one systemd and the ctl agree on.

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ParseEnvFile parses b strictly and returns key -> value. An error names the
// line and the key, never the value (the file may be secrets.env).
func ParseEnvFile(b []byte) (map[string]string, error) {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	out := map[string]string{}
	text := strings.TrimSuffix(string(b), "\n")
	if len(b) == 0 {
		return out, nil
	}
	for i, raw := range strings.Split(text, "\n") {
		key, val, ok, err := parseEnvLine(strings.TrimSuffix(raw, "\r"))
		if err != nil {
			if key != "" {
				return nil, fmt.Errorf("line %d (%s): %v", i+1, key, err)
			}
			return nil, fmt.Errorf("line %d: %v", i+1, err)
		}
		if ok {
			out[key] = val
		}
	}
	return out, nil
}

func parseEnvLine(raw string) (key, val string, ok bool, err error) {
	t := strings.TrimLeft(raw, " \t")
	if strings.TrimSpace(t) == "" || t[0] == '#' || t[0] == ';' {
		return "", "", false, nil
	}
	if strings.HasSuffix(strings.TrimRight(t, " \t"), "\\") {
		return "", "", false, fmt.Errorf("line continuations are not supported")
	}
	if strings.HasPrefix(t, "export ") || strings.HasPrefix(t, "export\t") {
		return "", "", false, fmt.Errorf("`export` prefix is not supported")
	}
	eq := strings.IndexByte(t, '=')
	if eq < 0 {
		return "", "", false, fmt.Errorf("expected KEY=value")
	}
	key = t[:eq]
	if !envKeyPattern.MatchString(key) {
		return "", "", false, fmt.Errorf("invalid key")
	}
	rest := strings.TrimLeft(t[eq+1:], " \t")
	if strings.TrimSpace(rest) == "" {
		return key, "", true, nil
	}
	switch rest[0] {
	case '\'':
		end := strings.IndexByte(rest[1:], '\'')
		if end < 0 {
			return key, "", false, fmt.Errorf("unterminated single quote")
		}
		if strings.TrimSpace(rest[2+end:]) != "" {
			return key, "", false, fmt.Errorf("unexpected text after the closing quote")
		}
		return key, rest[1 : 1+end], true, nil
	case '"':
		var sb strings.Builder
		s := rest[1:]
		for i := 0; i < len(s); i++ {
			switch c := s[i]; c {
			case '\\':
				if i+1 >= len(s) {
					return key, "", false, fmt.Errorf("dangling backslash")
				}
				i++
				switch s[i] {
				case '\\', '"':
					sb.WriteByte(s[i])
				case '$':
					return key, "", false, fmt.Errorf("`\\$` is not portable between sh and systemd")
				default:
					sb.WriteByte('\\')
					sb.WriteByte(s[i])
				}
			case '$':
				return key, "", false, fmt.Errorf("`$` in a double-quoted value")
			case '"':
				if strings.TrimSpace(s[i+1:]) != "" {
					return key, "", false, fmt.Errorf("unexpected text after the closing quote")
				}
				return key, sb.String(), true, nil
			default:
				sb.WriteByte(c)
			}
		}
		return key, "", false, fmt.Errorf("unterminated double quote")
	}
	rest = strings.TrimRight(rest, " \t")
	switch {
	case strings.ContainsAny(rest, "'\""):
		return key, "", false, fmt.Errorf("quote inside an unquoted value")
	case strings.ContainsRune(rest, '$'):
		return key, "", false, fmt.Errorf("`$` in an unquoted value")
	case strings.ContainsAny(rest, "`|&;<>()~"):
		return key, "", false, fmt.Errorf("shell metacharacter in an unquoted value")
	case strings.Contains(rest, " #") || strings.Contains(rest, "\t#"):
		return key, "", false, fmt.Errorf("inline comment after an unquoted value")
	}
	return key, rest, true, nil
}
