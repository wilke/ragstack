package loadtool

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// LoadKey reads the API key from a 0600 file or an environment variable. A
// key is never taken from the command line. With name set, the file is read
// as name=key lines (the format of the comparison tool); otherwise it must
// hold exactly one non-empty line, used verbatim.
func LoadKey(file, name, envVar string, getenv func(string) string) (string, error) {
	switch {
	case file != "" && envVar != "":
		return "", errors.New("use only one of --key-file and --key-env")
	case envVar != "":
		k := strings.TrimSpace(getenv(envVar))
		if k == "" {
			return "", fmt.Errorf("environment variable %s is empty or unset", envVar)
		}
		return k, nil
	case file == "":
		return "", nil
	}
	st, err := os.Stat(file)
	if err != nil {
		return "", fmt.Errorf("key file: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("key file %s must not be readable by group or others (chmod 600)", file)
	}
	f, err := os.Open(file)
	if err != nil {
		return "", fmt.Errorf("key file: %w", err)
	}
	defer f.Close()
	var lines []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("key file: %w", err)
	}
	if name != "" {
		for _, l := range lines {
			if n, k, ok := strings.Cut(l, "="); ok && n == name && k != "" {
				return k, nil
			}
		}
		return "", fmt.Errorf("key file has no entry named %q", name)
	}
	if len(lines) != 1 {
		return "", errors.New("key file must hold exactly one key line (or pass --key-name for name=key files)")
	}
	return lines[0], nil
}

// Fingerprint is the only form of a key that may be printed.
func Fingerprint(key string) string {
	if key == "" {
		return ""
	}
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:])[:8]
}

// Redact removes every occurrence of key from s.
func Redact(s, key string) string {
	if key == "" {
		return s
	}
	return strings.ReplaceAll(s, key, "[redacted]")
}
