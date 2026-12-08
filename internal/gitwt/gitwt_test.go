package gitwt

import "testing"

func TestProjectName(t *testing.T) {
	for dir, want := range map[string]string{
		"/src/My App":               "my-app",
		"/src/pbx/checkouts/main":   "pbx",
		"/src/pbx/main":             "pbx",
		"/src/pbx/worktrees/master": "pbx",
		"/src/pbx/develop":          "develop",
	} {
		if got := projectName(dir); got != want {
			t.Errorf("%s: %s, want %s", dir, got, want)
		}
	}
}
