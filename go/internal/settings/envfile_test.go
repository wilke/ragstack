package settings

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseEnvFile(t *testing.T) {
	in := "\ufeff# comment\n; also a comment\n\nA=plain\nB=  lead-trimmed  \nC='lit $x \\n # not a comment'\n" +
		"D=\"esc \\\" \\\\ \\n kept\"\nE=\nF=''\nA=last-wins\r\nG=\"x\"   \n"
	got, err := ParseEnvFile([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"A": "last-wins", "B": "lead-trimmed", "C": `lit $x \n # not a comment`,
		"D": `esc " \ \n kept`, "E": "", "F": "", "G": "x",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseEnvFile = %q\nwant %q", got, want)
	}
	if got, err := ParseEnvFile(nil); err != nil || len(got) != 0 {
		t.Errorf("empty file: %v %v", got, err)
	}
	for _, bad := range []string{
		"export A=1", "A=1 \\", "A=$HOME", `A="$HOME"`, `A="\$x"`, "A=x # c", "A=x\t# c", `A="x" # c`,
		"A='un", `A="un`, "A='a'b'", "A=it's", "A=a|b", "A=(x)", "A=~/x", "1A=x", "A B=x", "noequals",
		`A="x"y`,
	} {
		_, err := ParseEnvFile([]byte(bad + "\n"))
		if err == nil {
			t.Errorf("ParseEnvFile(%q): want an error", bad)
		}
	}
	// An error names the line and key, never the value.
	_, err = ParseEnvFile([]byte("OK=1\nAPI_KEYS=\"sk-$ecret\"\n"))
	if err == nil || !strings.Contains(err.Error(), "line 2 (API_KEYS)") || strings.Contains(err.Error(), "ecret") {
		t.Errorf("error text: %v", err)
	}
}
