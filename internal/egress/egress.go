// Package egress reads what each allow-list proxy let through or refused.
//
// proxy-<c> is a tinyproxy whose log is bind-mounted from
// <instance dir>/egress/<c>.log. holt creates that file before the proxy
// starts, so it stays owned by the user and not by the container's root,
// and turns its lines into Records when read.
package egress

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Record is one request through a proxy. #10 and #13 add decisions
// (captured, forwarded, intercepted) and the HTTP fields.
type Record struct {
	Time      time.Time `json:"time"`
	Instance  string    `json:"instance"`
	Container string    `json:"container"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	Method    string    `json:"method"`
	Decision  string    `json:"decision"` // allowed, refused, failed (the proxy could not reach it), pending
	Path      string    `json:"path,omitempty"`
	Status    int       `json:"status,omitempty"`
}

// rollMax is the size past which the previous runs' log is dropped.
const rollMax = 10 << 20

// Path is owner's proxy log in the instance's dir.
func Path(instDir, owner string) string { return filepath.Join(instDir, "egress", owner+".log") }

// Prepare runs before the proxies start: it creates each owner's log, so
// a bind mount finds a file, and moves the last run's lines to <log>.1,
// so the log holds only this run. The proxy keeps its file open, so the
// lines are copied and the file truncated rather than renamed.
func Prepare(instDir string, owners []string) error {
	if err := os.MkdirAll(filepath.Join(instDir, "egress"), 0o700); err != nil {
		return err
	}
	for _, o := range owners {
		p := Path(instDir, o)
		f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return err
		}
		err = roll(f, p+".1")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func roll(f *os.File, old string) error {
	if fi, err := f.Stat(); err != nil || fi.Size() == 0 {
		return err
	}
	if fi, err := os.Stat(old); err == nil && fi.Size() > rollMax {
		if err := os.Remove(old); err != nil {
			return err
		}
	}
	dst, err := os.OpenFile(old, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, f)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err // keep the lines in the log rather than lose them
	}
	return f.Truncate(0)
}

// Read returns the records in instDir, oldest first: this run's, and with
// all, the previous runs' too.
func Read(instDir, instance string, all bool) ([]Record, error) {
	logs, err := filepath.Glob(filepath.Join(instDir, "egress", "*.log"))
	if err != nil {
		return nil, err
	}
	var out []Record
	for _, p := range logs {
		owner := strings.TrimSuffix(filepath.Base(p), ".log")
		files := []string{p}
		if all {
			files = []string{p + ".1", p}
		}
		for _, name := range files {
			f, err := os.Open(name)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			rs, err := Parse(f, instance, owner, time.Now())
			f.Close()
			if err != nil {
				return nil, err
			}
			out = append(out, rs...)
		}
	}
	slices.SortStableFunc(out, func(a, b Record) int { return a.Time.Compare(b.Time) })
	return out, nil
}

var (
	lineRe     = regexp.MustCompile(`^\S+\s+(\w{3} [ \d]\d \d\d:\d\d:\d\d\.\d+) \[\d+\]: (.*)$`)
	requestRe  = regexp.MustCompile(`^Request \(file descriptor \d+\): (\S+) (\S+) `)
	allowedRe  = regexp.MustCompile(`^Established connection to host "([^"]+)"`)
	filteredRe = regexp.MustCompile(`^Proxying refused on filtered domain "([^"]+)"`)
	portRe     = regexp.MustCompile(`^Refused CONNECT method on port (\d+)`)
	failedRe   = regexp.MustCompile(`^opensock: Could not .* for (\S+):(\d+)`)
)

// Parse turns tinyproxy's log into Records. Every line names the same
// pid, so an outcome is matched to the oldest open request it names: by
// host, or by port for a refused CONNECT port. A request with no outcome
// yet is pending. now supplies the year, which tinyproxy leaves out.
func Parse(r io.Reader, instance, container string, now time.Time) ([]Record, error) {
	var out []Record
	var open []int // indexes into out still waiting for an outcome
	settle := func(decision string, match func(Record) bool) {
		for i, j := range open {
			if match(out[j]) {
				out[j].Decision = decision
				open = slices.Delete(open, i, i+1)
				return
			}
		}
	}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		m := lineRe.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		msg := m[2]
		if q := requestRe.FindStringSubmatch(msg); q != nil {
			host, port := target(q[1], q[2])
			if host == "" {
				continue
			}
			out = append(out, Record{Time: stamp(m[1], now), Instance: instance, Container: container,
				Host: host, Port: port, Method: q[1], Decision: "pending"})
			open = append(open, len(out)-1)
		} else if h := allowedRe.FindStringSubmatch(msg); h != nil {
			settle("allowed", func(r Record) bool { return r.Host == h[1] })
		} else if h := filteredRe.FindStringSubmatch(msg); h != nil {
			settle("refused", func(r Record) bool { return r.Host == h[1] })
		} else if p := portRe.FindStringSubmatch(msg); p != nil {
			port, _ := strconv.Atoi(p[1])
			settle("refused", func(r Record) bool { return r.Method == "CONNECT" && r.Port == port })
		} else if f := failedRe.FindStringSubmatch(msg); f != nil {
			port, _ := strconv.Atoi(f[2])
			settle("failed", func(r Record) bool { return r.Host == f[1] && r.Port == port })
		}
	}
	return out, sc.Err()
}

// target is the host and port a request names: host:port for CONNECT,
// a URL for the rest.
func target(method, uri string) (string, int) {
	port := 80
	if method == "CONNECT" {
		port = 443
	} else if rest, ok := strings.CutPrefix(uri, "http://"); ok {
		uri, _, _ = strings.Cut(rest, "/")
	} else {
		return "", 0 // not a proxy request
	}
	if h, p, ok := strings.Cut(uri, ":"); ok {
		if n, err := strconv.Atoi(p); err == nil {
			return h, n
		}
		return h, port
	}
	return uri, port
}

// stamp reads tinyproxy's time, which is UTC with no year: the year is
// now's, or the one before when that would put it in the future.
func stamp(s string, now time.Time) time.Time {
	now = now.UTC()
	t, err := time.Parse("2006 Jan _2 15:04:05.000", strconv.Itoa(now.Year())+" "+s)
	if err != nil {
		return time.Time{}
	}
	if t.After(now.Add(24 * time.Hour)) {
		t = t.AddDate(-1, 0, 0)
	}
	return t
}
