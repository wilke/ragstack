package envfile

import (
	"reflect"
	"testing"

	shared "github.com/ragstack/ragstack/internal/settings"
)

// TestSharedReaderAgreesWithParse: internal/settings.ParseEnvFile (which may
// not import this package) accepts exactly what the strict Parse accepts,
// with the same values (last assignment wins).
func TestSharedReaderAgreesWithParse(t *testing.T) {
	inputs := []string{
		"", "\n", "A=1\n", "A=1", "\ufeffA=1\n", "A=1\r\nB=2\r\n", "# c\n; c\n\nA=x\n",
		"A=  lead  \n", "A='lit $x \\n # c'\n", "A=\"esc \\\" \\\\ \\n kept\"\n", "A=\nB=''\nC=\"\"\n",
		"A=1\nA=2\n", "A=\"x\"   \n", "A='x'  \n", "lower_key=1\n",
		"export A=1\n", "A=1 \\\n", "A=$HOME\n", "A=\"$HOME\"\n", "A=\"\\$x\"\n", "A=x # c\n", "A=x\t# c\n",
		"A=\"x\" # c\n", "A='x' # c\n", "A='un\n", "A=\"un\n", "A='a'b'\n", "A=it's\n", "A=a|b\n", "A=(x)\n",
		"A=~/x\n", "A=a;b\n", "A=a&b\n", "A=a<b\n", "A=`id`\n", "1A=x\n", "A B=x\n", "noequals\n", "A=\"x\"y\n",
		"A=x#y\n", "A=\"dangling\\\n", "  A=indented\n", "A= 'q'\n",
	}
	for _, in := range inputs {
		f, perr := Parse([]byte(in))
		got, serr := shared.ParseEnvFile([]byte(in))
		if (perr == nil) != (serr == nil) {
			t.Errorf("%q: envfile.Parse err=%v, settings.ParseEnvFile err=%v", in, perr, serr)
			continue
		}
		if perr != nil {
			continue
		}
		want := map[string]string{}
		for _, k := range f.Keys() {
			want[k], _ = f.Get(k)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q: envfile.Parse %q, settings.ParseEnvFile %q", in, want, got)
		}
	}
}
