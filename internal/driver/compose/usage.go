package compose

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/registry"
)

// Memory reads docker stats for the containers of this state dir's instances.
func (Driver) Memory(ctx context.Context) ([]driver.Usage, int64, error) {
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.MemTotal}}").Output()
	if err != nil {
		return nil, 0, fmt.Errorf("docker info: %w", dockerErr(err))
	}
	limit, _ := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	out, err = exec.CommandContext(ctx, "docker", "ps", "--filter", "label=dev.holt.state="+registry.StateDir(),
		"--format", `{{.ID}}	{{.Label "dev.holt.instance"}}	{{.Label "dev.holt.service"}}`).Output()
	if err != nil {
		return nil, 0, fmt.Errorf("docker ps: %w", dockerErr(err))
	}
	owner := map[string][2]string{}
	args := []string{"stats", "--no-stream", "--format", "{{json .}}"}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 {
			owner[f[0]] = [2]string{f[1], f[2]}
			args = append(args, f[0])
		}
	}
	if len(owner) == 0 {
		return nil, limit, nil
	}
	out, err = exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return nil, 0, fmt.Errorf("docker stats: %w", dockerErr(err))
	}
	var list []driver.Usage
	for _, line := range lines(out) {
		var s struct{ ID, CPUPerc, MemUsage string }
		if err := json.Unmarshal(line, &s); err != nil {
			return nil, 0, err
		}
		mem, _, _ := strings.Cut(s.MemUsage, " / ")
		cpu, _ := strconv.ParseFloat(strings.TrimSuffix(s.CPUPerc, "%"), 64)
		o := owner[s.ID]
		list = append(list, driver.Usage{Instance: o[0], Service: o[1], Kind: "container", Bytes: Size(mem), CPU: cpu})
	}
	return list, limit, nil
}

// Disk reads docker system df: volumes and containers by their holt labels,
// images by the names compose gives what it builds, <project>-<service>.
func (Driver) Disk(ctx context.Context, insts []*registry.Instance) ([]driver.Usage, int64, error) {
	out, err := exec.CommandContext(ctx, "docker", "system", "df", "--format", "{{json .}}").Output()
	if err != nil {
		return nil, 0, fmt.Errorf("docker system df: %w", dockerErr(err))
	}
	var total int64
	for _, line := range lines(out) {
		var t struct{ Size string }
		if err := json.Unmarshal(line, &t); err != nil {
			return nil, 0, err
		}
		total += Size(t.Size)
	}
	out, err = exec.CommandContext(ctx, "docker", "system", "df", "-v", "--format", "{{json .}}").Output()
	if err != nil {
		return nil, 0, fmt.Errorf("docker system df -v: %w", dockerErr(err))
	}
	var df struct {
		Volumes, Containers []struct{ Labels, Size string }
		Images              []struct{ Repository, Tag, UniqueSize string }
	}
	if err := json.Unmarshal(out, &df); err != nil {
		return nil, 0, err
	}
	var list []driver.Usage
	add := func(kind, labels, size string) {
		l := Labels(labels)
		if l["dev.holt.state"] == registry.StateDir() {
			list = append(list, driver.Usage{Instance: l["dev.holt.instance"], Snapshot: l["dev.holt.snapshot"], Service: l["dev.holt.service"], Kind: kind, Bytes: Size(size)})
		}
	}
	for _, v := range df.Volumes {
		add("volume", v.Labels, v.Size)
	}
	for _, c := range df.Containers {
		add("container", c.Labels, c.Size)
	}
	built := map[string][2]string{}
	for _, inst := range insts {
		for name, m := range inst.Members {
			if m.AppPort != 0 {
				built[Project(inst)+"-"+name] = [2]string{inst.Name, name}
			}
		}
	}
	for _, im := range df.Images {
		// UniqueSize: what removing it frees; base layers stay with other images.
		if o, ok := built[im.Repository]; ok {
			list = append(list, driver.Usage{Instance: o[0], Service: o[1], Kind: "image", Bytes: Size(im.UniqueSize)})
		} else if im.Repository == "holt-gateway" || im.Repository == "holt-proxy" {
			list = append(list, driver.Usage{Service: im.Repository + ":" + im.Tag, Kind: "image", Bytes: Size(im.UniqueSize)})
		}
	}
	return list, total, nil
}

func lines(out []byte) [][]byte {
	var list [][]byte
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		if l := bytes.TrimSpace(sc.Bytes()); len(l) > 0 {
			list = append(list, append([]byte(nil), l...))
		}
	}
	return list
}

// Labels parses docker's k=v,k=v label list.
// shortcut: a label value holding a comma splits wrong; holt's own labels have none unless the state dir path does.
func Labels(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

// Size parses docker's sizes: 13.9MB, 335.6kB, 11.37MiB, 0B, "1.6GB (29%)".
func Size(s string) int64 {
	s, _, _ = strings.Cut(strings.TrimSpace(s), " ")
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i < 0 {
		i = len(s)
	}
	n, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0
	}
	mult := map[string]float64{
		"B": 1, "kB": 1e3, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
		"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40,
	}[s[i:]]
	return int64(n * mult)
}
