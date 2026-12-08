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
		name, dir, line string
		vars            []envgen.Var
	}
	var procs []proc
	if inst.Workspace == "" {
		_, vars, err := orchestrator.Env(orchestrator.Target{Instance: inst.Name})
		if err != nil {
			return err
		}
		line, err := orchestrator.Process(inst.Root, process)
		if err != nil {
			return err
		}
		procs = append(procs, proc{inst.Self(), inst.Root, line, vars})
	} else {
		for _, name := range slices.Sorted(maps.Keys(inst.Members)) {
			m := inst.Members[name]
			if m.AppPort != 0 {
				continue // compose runs it
			}
			line, err := orchestrator.Process(m.Checkout, process)
			if err != nil {
				fmt.Fprintf(os.Stderr, "holt: %s: %v; skipped\n", name, err)
				continue
			}
			_, vars, err := orchestrator.Env(orchestrator.Target{Instance: inst.Name, Member: name})
			if err != nil {
				return err
			}
			procs = append(procs, proc{name, m.Checkout, line, vars})
		}
	}
	if len(procs) == 0 {
		return fmt.Errorf("no member of %s has a %s process", inst.Name, process)
	}
	width := 0
	for _, p := range procs {
		width = max(width, len(p.name))
	}

	var mu sync.Mutex // one line at a time on the terminal
	var cmds []*exec.Cmd
	var pipes sync.WaitGroup
	for _, p := range procs {
		sv, err := orchestrator.SecretEnv(ctx, p.dir, "run "+process)
		if err != nil {
			stopAll(cmds, syscall.SIGTERM)
			return fmt.Errorf("%s: %w", p.name, err)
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
		if err := orchestrator.Attach(inst.Name, p.name, cmd.Process.Pid, p.line); err != nil {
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
		name string
		err  error
	}
	exits := make(chan exit, len(cmds))
	for i, cmd := range cmds {
		go func(name string, cmd *exec.Cmd) { exits <- exit{name, cmd.Wait()} }(procs[i].name, cmd)
	}
	var first *exit
	for left := len(cmds); left > 0; {
		select {
		case sig := <-sigs:
			stopAll(cmds, sig.(syscall.Signal))
		case e := <-exits:
			left--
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
	var ee *exec.ExitError
	if first.err != nil && errors.As(first.err, &ee) {
		return fmt.Errorf("%s exited with status %d", first.name, ee.ExitCode())
	}
	return first.err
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
