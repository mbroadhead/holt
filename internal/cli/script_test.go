package cli

import (
	"os/exec"
	"strings"
	"testing"
)

// A one-line script gets its arguments appended, a multi-line one as "$@";
// an ending that would cut them off is refused rather than run.
func TestScriptArgv(t *testing.T) {
	run := func(line string) string {
		argv, err := scriptArgv("s", line, []string{"a", "b c"})
		if err != nil {
			return "error: " + err.Error()
		}
		out, err := exec.Command("/bin/sh", argv[1:]...).Output()
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		return strings.TrimSpace(string(out))
	}
	for line, want := range map[string]string{
		"printf '[%s]'":                  "[a][b c]",
		"printf '[%s]'\n":                "[a][b c]", // a block scalar's newline
		"cd /tmp && printf '[%s]'":       "[a][b c]",
		"echo one\nprintf '[%s]' \"$@\"": "one\n[a][b c]",
		"echo x # note":                  "error: script s: a # comment",
		"echo x;":                        "error: script s ends in ;",
		"echo x &":                       "error: script s ends in &",
	} {
		if got := run(line); !strings.HasPrefix(got, want) {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
}
