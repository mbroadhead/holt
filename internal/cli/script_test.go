package cli

import (
	"os/exec"
	"strings"
	"testing"
)

// A plain command gets its arguments appended; anything else gets them only
// as "$@", and is refused arguments it never uses rather than dropping them.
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
		"echo one\nprintf '[%s]' \"$@\"": "one\n[a][b c]",
		"printf '[%s]' \"$@\" | cat":     "[a][b c]",
		"(printf '[%s]' \"${1}\")":       "[a]",
		"echo x # note":                  "error: script s is not a plain command",
		"echo x | cat":                   "error: script s is not a plain command",
		"{ echo x; }":                    "error: script s is not a plain command",
		"echo one\necho two":             "error: script s is not a plain command",
		"printf '[%s]' \"$@\"":           "[a][b c]", // uses them once, not twice
		"'/tmp/a (b)/x' 2>/dev/null; printf '[%s]' \"$@\"": "[a][b c]",
	} {
		if got := run(line); !strings.HasPrefix(got, want) {
			t.Errorf("%q: got %q, want %q", line, got, want)
		}
	}
	// A leading quoted path is one word, whatever it holds.
	if argv, err := scriptArgv("s", "'/Users/me/Code (work)/ws/login' --as", []string{"x"}); err != nil || !strings.HasSuffix(argv[2], `--as "$@"`) {
		t.Fatalf("%q %v", argv, err)
	}
	// Without arguments, any script runs as written.
	if argv, err := scriptArgv("s", "echo x | cat", nil); err != nil || argv[2] != "echo x | cat" {
		t.Fatalf("%q %v", argv, err)
	}
}
