package cli

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// checkoutLock claims a scope: checkout process for one checkout: whatever
// instance asks, one copy runs. The pid file names the process holding it;
// one whose process is gone is taken over.
func checkoutLock(checkout, process, instance string, pid int) (release func(), err error) {
	dir := filepath.Join(checkout, ".holt", "run")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, process+".pid")
	for range 2 {
		f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			fmt.Fprintf(f, "%d %s\n", pid, instance)
			f.Close()
			return func() { os.Remove(file) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		data, _ := os.ReadFile(file)
		fields := strings.Fields(string(data))
		if len(fields) > 0 {
			if other, _ := strconv.Atoi(fields[0]); other > 0 && syscall.Kill(other, 0) == nil {
				owner := ""
				if len(fields) > 1 {
					owner = " for " + fields[1]
				}
				return nil, fmt.Errorf("%s runs once per checkout, and pid %d runs it in %s%s", process, other, checkout, owner)
			}
		}
		os.Remove(file) // its process is gone
	}
	return nil, fmt.Errorf("could not claim %s", file)
}
