package gitwt

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
)

// ParseRemote splits a clone URL (https://, ssh://, or git@host:owner/repo)
// into host, owner and repo. owner is every path segment between host and
// repo, so a GitLab subgroup's is group/sub.
func ParseRemote(remote string) (host, owner, repo string, err error) {
	bad := fmt.Errorf("%q is not a host/owner/repo clone URL", remote)
	var path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", "", "", bad
		}
		host, path = u.Hostname(), u.Path
	} else if h, p, ok := strings.Cut(remote, ":"); ok && !strings.Contains(h, "/") {
		_, host, _ = strings.Cut(h, "@")
		if host == "" {
			host = h
		}
		path = p
	} else {
		return "", "", "", bad
	}
	parts := strings.Split(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
	if host == "" || len(parts) < 2 {
		return "", "", "", bad
	}
	for _, p := range append(parts, host) {
		if p == "" || p == "." || p == ".." { // they would escape the clones folder
			return "", "", "", bad
		}
	}
	return host, strings.Join(parts[:len(parts)-1], "/"), parts[len(parts)-1], nil
}

// Origin is the URL of dir's origin remote, "" when it has none.
func Origin(dir string) string {
	url, _ := git(dir, "config", "--get", "remote.origin.url")
	return url
}

// Clone runs git clone, its output on stderr.
func Clone(remote, path string) error {
	cmd := exec.Command("git", "clone", remote, path)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr // stdout is holt clone's path alone
	return cmd.Run()
}
