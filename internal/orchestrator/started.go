package orchestrator

import (
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/mbroadhead/holt/internal/registry"
)

// Running reports whether p still runs: its pid may be another program's by
// now, as after a reboot.
func Running(p registry.Proc) bool {
	return registry.Alive(p.Pid) && registry.StartedBy(p.Pid, p.Started)
}

// StopStarted ends what holt start --detach started for the instance: what
// names one, "" all; members, when given, only what runs in those. Each is
// the leader of its own process group; a holt start --all passes the signal
// on to the groups of what it started, and goes on without the members that
// are off when only theirs are stopped.
func StopStarted(name, what string, members ...string) ([]registry.Proc, error) {
	var stopped []registry.Proc
	err := registry.Update(func(r *registry.Registry) error {
		cur := r.Instances[name]
		if cur == nil {
			return nil
		}
		var every []int // holt start --all runs that go on
		cur.Started = slices.DeleteFunc(cur.Started, func(p registry.Proc) bool {
			if !Running(p) {
				return true
			}
			if what != "" && p.Command != what || len(members) > 0 && !slices.Contains(members, p.Member) {
				if p.Member == "" {
					every = append(every, p.Pid)
				}
				return false
			}
			syscall.Kill(-p.Pid, syscall.SIGTERM)
			stopped = append(stopped, p)
			return true
		})
		for _, p := range cur.Procs {
			serves := append([]string{p.Member}, p.Shares...)
			if len(every) > 0 && slices.ContainsFunc(serves, func(m string) bool { return slices.Contains(members, m) }) &&
				!slices.ContainsFunc(serves, func(m string) bool { return !slices.Contains(members, m) && !slices.Contains(cur.Off, m) }) && Running(p) && slices.Contains(every, parent(p.Pid)) {
				syscall.Kill(-p.Pid, syscall.SIGTERM)
				stopped = append(stopped, p)
			}
		}
		return nil
	})
	return stopped, err
}

// parent is pid's parent process, 0 when ps cannot tell.
func parent(pid int) int {
	out, _ := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid)).Output()
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}
