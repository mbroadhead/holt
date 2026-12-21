package cli

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

// Stopping reaches the members named only, and never a program that took
// over a recorded pid.
func TestStopStarted(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	sleeper := func() (int, chan error) {
		cmd := exec.Command("sleep", "60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		t.Cleanup(func() { cmd.Process.Kill() })
		return cmd.Process.Pid, done
	}
	web, webDone := sleeper()
	api, _ := sleeper()
	other, _ := sleeper()
	now := time.Now()
	registry.Update(func(r *registry.Registry) error {
		r.Instances["shop"] = &registry.Instance{Name: "shop", Started: []registry.Proc{
			{Pid: web, Member: "web", Command: "web", Started: now},
			{Pid: api, Member: "api", Command: "web", Started: now},
			{Pid: other, Member: "web", Command: "worker", Started: now.Add(-time.Hour)}, // recorded before this pid's program began
		}}
		return nil
	})
	stopped, err := orchestrator.StopStarted("shop", "", "web")
	if err != nil || len(stopped) != 1 || stopped[0].Pid != web {
		t.Fatalf("stopped %+v: %v", stopped, err)
	}
	select {
	case <-webDone:
	case <-time.After(5 * time.Second):
		t.Fatal("web still runs")
	}
	if !registry.Alive(api) || !registry.Alive(other) {
		t.Fatal("stopped another member's process, or another program")
	}
	if reg, _ := registry.Read(); len(reg.Instances["shop"].Started) != 1 {
		t.Fatalf("left recorded: %+v", reg.Instances["shop"].Started)
	}
}

// holt down --only reaches a member's process under a detached holt start
// --all, which goes on with the rest; one started by hand is left alone.
func TestStopStartedUnderAll(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	self := os.Getpid() // stands in for the holt start --all
	child := func() *exec.Cmd {
		cmd := exec.Command("sleep", "60")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill() })
		return cmd
	}
	web, api := child(), child()
	now := time.Now()
	record := func(started []registry.Proc) {
		registry.Update(func(r *registry.Registry) error {
			r.Instances["shop"] = &registry.Instance{Name: "shop", Off: []string{"web"}, Started: started, Procs: []registry.Proc{
				{Pid: web.Process.Pid, Member: "web", Started: now}, {Pid: api.Process.Pid, Member: "api", Started: now}}}
			return nil
		})
	}
	record(nil)
	if stopped, err := orchestrator.StopStarted("shop", "", "web"); err != nil || len(stopped) != 0 {
		t.Fatalf("stopped a foreground process: %+v %v", stopped, err)
	}
	record([]registry.Proc{{Pid: self, Command: "all", Started: now}})
	if stopped, err := orchestrator.StopStarted("shop", "", "web"); err != nil || len(stopped) != 1 || stopped[0].Pid != web.Process.Pid {
		t.Fatalf("stopped %+v: %v", stopped, err)
	}
	web.Wait()
	// One process for two members of a checkout stops only with both.
	registry.Update(func(r *registry.Registry) error {
		r.Instances["shop"].Procs = []registry.Proc{{Pid: api.Process.Pid, Member: "web", Shares: []string{"api"}, Started: now}}
		return nil
	})
	if stopped, err := orchestrator.StopStarted("shop", "", "web"); err != nil || len(stopped) != 0 || turnedOff("shop", "/src", "web", "api") {
		t.Fatalf("stopped what api still uses: %+v %v", stopped, err)
	}
	if !registry.Alive(api.Process.Pid) || !turnedOff("shop", "/src", "web") || turnedOff("shop", "/src", "api") {
		t.Fatal("api, still on, stopped or counts as off")
	}
}

// A member holt wt rm moved to another checkout no longer runs from the old
// one; outside a workspace nothing is ever off.
func TestTurnedOffByAMove(t *testing.T) {
	t.Setenv("HOLT_STATE_DIR", t.TempDir())
	registry.Update(func(r *registry.Registry) error {
		r.Instances["shop"] = &registry.Instance{Name: "shop", Members: map[string]registry.Member{"web": {Checkout: "/main"}, "api": {Checkout: "/wt"}}}
		return nil
	})
	if !turnedOff("shop", "/wt", "web") || turnedOff("shop", "/wt", "api") || turnedOff("shop", "/wt", "") {
		t.Fatal("want web off /wt, api still on it, and no member never off")
	}
}
