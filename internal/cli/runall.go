package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/registry"
)

// runAll runs one process in every host checkout of an instance at once,
// each with its own env, its output prefixed with its member's name. A
// signal goes to all of them; when one exits, the rest are stopped, and
// its exit status is runAll's.
func runAll(ctx context.Context, inst *registry.Instance, process string) error {
	type proc struct {
		name, member, process, dir, line string
		perCheckout                      bool
		shares                           []string // the other members a per-checkout process runs for
		vars                             []envgen.Var
	}
	var procs []proc
	members := []string{""}
	if inst.Workspace != "" {
		members = slices.Sorted(maps.Keys(inst.Members))
	}
	claimed := map[string]int{} // checkout/process of scope: checkout ones -> its index in procs
	for _, name := range members {
		m, dir := inst.Members[name], inst.Root
		if name != "" {
			if m.AppPort != 0 || m.Image != "" {
				continue // compose runs it
			}
			dir = m.Checkout
		}
		names := []string{process}
		if process == "" {
			var err error
			if names, err = orchestrator.Processes(inst, name); err != nil {
				return err
			}
		}
		for _, pn := range names {
			p, err := orchestrator.ProcessOf(inst, name, pn)
			if err != nil {
				if process != "" && name != "" {
					fmt.Fprintf(os.Stderr, "holt: %s: %v; skipped\n", name, err)
					continue
				}
				return err
			}
			if p.Scope == "checkout" {
				if i, ok := claimed[dir+"/"+pn]; ok {
					procs[i].shares = append(procs[i].shares, name)
					continue
				}
				claimed[dir+"/"+pn] = len(procs)
			}
			_, vars, err := orchestrator.Env(orchestrator.Target{Instance: inst.Name, Member: name})
			if err != nil {
				return err
			}
			label := or(name, inst.Self())
			if process == "" {
				label += "/" + pn
			}
			procs = append(procs, proc{label, name, pn, dir, p.Cmd, p.Scope == "checkout", nil, vars})
		}
	}
	if len(procs) == 0 {
		return fmt.Errorf("no member of %s has a %s process", inst.Name, or(process, "single"))
	}
	width := 0
	for _, p := range procs {
		width = max(width, len(p.name))
	}

	var mu sync.Mutex // one line at a time on the terminal
	var cmds []*exec.Cmd
	var pipes sync.WaitGroup
	for _, p := range procs {
		sv, err := orchestrator.SecretEnv(ctx, orchestrator.Target{Instance: inst.Name, Member: p.member}, "start "+p.process)
		if err != nil {
			stopAll(cmds, syscall.SIGTERM)
			return fmt.Errorf("%s: %w", p.name, err)
		}
		var lock *os.File
		if p.perCheckout {
			// holt holds it for as long as it runs the process.
			if lock, err = checkoutLock(p.dir, p.process, inst.Name, os.Getpid()); err != nil {
				stopAll(cmds, syscall.SIGTERM)
				return err
			}
			defer release(lock)
		}
		cmd := exec.Command("sh", "-c", "exec "+p.line)
		cmd.Dir, cmd.Env = p.dir, envgen.Environ(append(p.vars, sv...))
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // its own group, so a signal reaches what it starts
		out, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		cmd.Stderr = cmd.Stdout
		if err := cmd.Start(); err != nil {
			stopAll(cmds, syscall.SIGTERM)
			return fmt.Errorf("%s: %w", p.name, err)
		}
		cmds = append(cmds, cmd)
		if lock != nil {
			recordChild(lock, cmd.Process.Pid)
		}
		if err := orchestrator.Attach(inst.Name, strings.SplitN(p.name, "/", 2)[0], cmd.Process.Pid, p.line, p.shares...); err != nil {
			fmt.Fprintf(os.Stderr, "holt: %s: %v\n", p.name, err)
		}
		prefix := fmt.Sprintf("%-*s | ", width, p.name)
		pipes.Add(1)
		go func(r io.Reader) {
			defer pipes.Done()
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 64*1024), 1024*1024)
			for sc.Scan() {
				mu.Lock()
				fmt.Println(prefix + sc.Text())
				mu.Unlock()
			}
		}(out)
		fmt.Fprintf(os.Stderr, "holt: %s: %s (in %s)\n", p.name, p.line, p.dir)
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	type exit struct {
		name    string
		members []string
		dir     string
		err     error
	}
	exits := make(chan exit, len(cmds))
	for i, cmd := range cmds {
		go func(p proc, cmd *exec.Cmd) {
			exits <- exit{p.name, append([]string{p.member}, p.shares...), p.dir, cmd.Wait()}
		}(procs[i], cmd)
	}
	var first *exit
	for left := len(cmds); left > 0; {
		select {
		case sig := <-sigs:
			stopAll(cmds, sig.(syscall.Signal))
		case e := <-exits:
			left--
			if first == nil && turnedOff(inst.Name, e.dir, e.members...) {
				fmt.Fprintf(os.Stderr, "holt: %s is off or moved now; the rest runs on\n", e.name)
				continue
			}
			if first == nil {
				first = &e
				if left > 0 {
					fmt.Fprintf(os.Stderr, "holt: %s exited (%v); stopping the rest\n", e.name, errOr(e.err))
					stopAll(cmds, syscall.SIGTERM)
				}
			}
		}
	}
	pipes.Wait()
	if first == nil {
		return nil // every one was turned off
	}
	var ee *exec.ExitError
	if first.err != nil && errors.As(first.err, &ee) {
		return fmt.Errorf("%s exited with status %d", first.name, ee.ExitCode())
	}
	return first.err
}

// turnedOff reports whether every one of members no longer runs from dir:
// holt down --only took it off, or holt wt rm moved it off the running instance.
func turnedOff(instance, dir string, members ...string) bool {
	reg, err := registry.Read()
	if err != nil || reg.Instances[instance] == nil {
		return false
	}
	inst := reg.Instances[instance]
	return !slices.ContainsFunc(members, func(m string) bool {
		now, on := inst.Members[m]
		return !slices.Contains(inst.Off, m) && (!on || now.Checkout == dir)
	})
}

// stopAll signals every started process group; one that is gone already
// answers ESRCH, which is fine.
func stopAll(cmds []*exec.Cmd, sig syscall.Signal) {
	for _, c := range cmds {
		syscall.Kill(-c.Process.Pid, sig)
	}
}

func errOr(err error) any {
	if err == nil {
		return "status 0"
	}
	return err
}
