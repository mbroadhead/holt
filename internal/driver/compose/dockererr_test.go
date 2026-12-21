package compose

import (
	"os/exec"
	"testing"
)

func TestDockerErrKeepsStderr(t *testing.T) {
	_, err := exec.Command("sh", "-c", "echo daemon down >&2; exit 1").Output()
	if got := dockerErr(err).Error(); got != "exit status 1: daemon down" {
		t.Fatalf("got %q", got)
	}
}
