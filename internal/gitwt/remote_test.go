package gitwt

import "testing"

func TestParseRemote(t *testing.T) {
	for in, want := range map[string][3]string{
		"https://github.com/acme/pbx.git":      {"github.com", "acme", "pbx"},
		"https://github.com/acme/pbx/":         {"github.com", "acme", "pbx"},
		"ssh://git@github.com:22/acme/pbx.git": {"github.com", "acme", "pbx"},
		"git@github.com:acme/pbx.git":          {"github.com", "acme", "pbx"},
		"gitlab.com:group/sub/pbx":             {"gitlab.com", "group/sub", "pbx"},
		"https://gitlab.com/group/sub/pbx.git": {"gitlab.com", "group/sub", "pbx"},
	} {
		h, o, r, err := ParseRemote(in)
		if err != nil || [3]string{h, o, r} != want {
			t.Errorf("%s: %s %s %s %v", in, h, o, r, err)
		}
	}
	for _, in := range []string{"/local/repo", "../repo", "https://github.com/pbx", "git@github.com:acme/../../etc", "file:///src/acme/pbx", "https://github.com//pbx"} {
		if _, _, _, err := ParseRemote(in); err == nil {
			t.Errorf("%s accepted", in)
		}
	}
}
