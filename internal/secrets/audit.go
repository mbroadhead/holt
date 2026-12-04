package secrets

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// AuditEntry is one secret access: what was read, from where, for what. Never the value.
type AuditEntry struct {
	Time     time.Time `json:"time"`
	Instance string    `json:"instance,omitempty"`
	Group    string    `json:"group"`
	Secret   string    `json:"secret"`
	From     string    `json:"from,omitempty"`
	Served   string    `json:"served"`        // literal, store, store (checked), source, stale copy, set, import
	For      string    `json:"for,omitempty"` // exec <cmd>, run <process>, a hook or step by name, pull
	Pid      int       `json:"pid"`
}

// auditMax is the size past which the log rolls over to audit.jsonl.1.
const auditMax = 10 << 20

// AuditPath is the machine's audit log in holt's state dir.
func AuditPath(stateDir string) string { return filepath.Join(stateDir, "audit.jsonl") }

// audit appends one line. A failure to log is a warning, not a refusal:
// the log is a record, not a gate.
func (r *Resolver) audit(name, from, served string) {
	if r.StateDir == "" {
		return
	}
	path := AuditPath(r.StateDir)
	if fi, err := os.Stat(path); err == nil && fi.Size() > auditMax {
		os.Rename(path, path+".1")
	}
	line, _ := json.Marshal(AuditEntry{Time: r.now(), Instance: r.Instance, Group: r.Group, Secret: name, From: from, Served: served, For: r.For, Pid: os.Getpid()})
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		r.warn("audit log: %v", err)
		return
	}
	defer f.Close()
	// One write per line, so lines from parallel sessions never interleave.
	if _, err := f.Write(append(line, '\n')); err != nil {
		r.warn("audit log: %v", err)
	}
}

// ReadAudit returns the last n entries, oldest first.
func ReadAudit(stateDir string, n int) ([]AuditEntry, error) {
	f, err := os.Open(AuditPath(stateDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var all []AuditEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var e AuditEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			all = append(all, e)
		}
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all, sc.Err()
}
