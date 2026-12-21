package orchestrator

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mbroadhead/holt/internal/catalog"
	"github.com/mbroadhead/holt/internal/driver"
	"github.com/mbroadhead/holt/internal/envgen"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/registry"
	"github.com/mbroadhead/holt/internal/workspace"
)

// binding is where a member runs before any recorded binding applies.
type binding struct {
	Checkout      string
	Pinned, Owned bool
	Image, Ref    string
}

// defaultBinding binds the members whose repo holt runs in to that
// checkout, a member the scenario binds to a ref or image to that, and
// every other member to its repo's worktree on the branch, else its main
// checkout.
func defaultBinding(ws *workspace.Workspace, instance, name string, id gitwt.Identity, entry bool) (binding, error) {
	mem := ws.Members[name]
	switch {
	case entry:
		return binding{Checkout: id.Root}, nil
	case mem.Image != "":
		// Nothing runs from disk; the component's definition is read from its main checkout.
		if err := present(name, mem); err != nil {
			return binding{}, err
		}
		return binding{Checkout: mem.Path, Image: mem.Image}, nil
	case mem.Ref != "":
		// Made by resolve, once it knows the member runs from it.
		return binding{Checkout: refPath(instance, name), Owned: true, Ref: mem.Ref}, nil
	}
	if err := present(name, mem); err != nil {
		return binding{}, err
	}
	return binding{Checkout: ws.Checkout(name, id.Branch)}, nil
}

func present(name string, mem workspace.Member) error {
	if _, err := os.Stat(mem.Path); err == nil {
		return nil
	}
	if mem.URL != "" {
		return fmt.Errorf("component %s: %s is not cloned: git clone %s %s", name, mem.Path, mem.URL, mem.Path)
	}
	return fmt.Errorf("member %s: %s does not exist", name, mem.Path)
}

func refPath(instance, member string) string {
	return filepath.Join(registry.StateDir(), "worktrees", instance, member)
}

// refElsewhere is where another instance of the scenario runs member at ref, else "".
func refElsewhere(ws, member, ref string) string {
	reg, err := registry.Read()
	if err != nil {
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(reg.Instances)) {
		m := reg.Instances[name].Members[member]
		if reg.Instances[name].Workspace != ws || m.Ref != ref || m.Checkout == "" {
			continue
		}
		if _, err := os.Stat(m.Checkout); err == nil {
			return m.Checkout
		}
	}
	return ""
}

// isRefPath reports whether root, symlinks resolved, is refPath(instance, member).
func isRefPath(root, instance, member string) bool {
	p, err := filepath.EvalSymlinks(refPath(instance, member))
	return err == nil && p == root
}

// atRef reports whether member runs from holt's own worktree at a ref. Owned
// alone is not enough: an older holt bind left it set on the user's checkout.
func atRef(inst *registry.Instance, member string) bool {
	m := inst.Members[member]
	return m.Owned && m.Checkout == refPath(inst.Name, member)
}

// keptMark, while it exists, says the worktree at refPath(instance, member)
// holds work holt bind left there: no longer holt's to move or remove.
func keptMark(instance, member string) string {
	return filepath.Join(registry.StateDir(), "kept", instance, member)
}

// RefCheckout is the worktree holt keeps for a member bound to a git ref,
// under its state dir, made from the member's repo on first use. update
// (holt up) moves one made before to the ref as it is now: the repo's own,
// or origin's when the repo's is only behind it; otherwise one made before is
// left as it is.
func RefCheckout(instance, member, repo, ref string, update bool) (string, error) {
	path := refPath(instance, member)
	if err := gitwt.CheckRef(ref); err != nil {
		return "", fmt.Errorf("member %s: %w", member, err)
	}
	if _, err := os.Stat(repo); err != nil {
		return "", fmt.Errorf("member %s: %s, its repo, does not exist", member, repo)
	}
	_, statErr := os.Stat(path)
	if _, err := os.Stat(keptMark(instance, member)); err == nil {
		if statErr == nil {
			return "", fmt.Errorf("member %s: %s holds work left there when holt bind moved the member away, so holt will not use it: git worktree remove --force %s once done with it", member, path, path)
		}
		os.Remove(keptMark(instance, member)) // removed by the user: the path is holt's again
	}
	if statErr == nil && !update {
		return path, nil
	}
	local, localErr := gitOut(repo, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	var remote string
	var fetchErr error
	if update || localErr != nil {
		remote, fetchErr = fetchRef(repo, ref)
	}
	var commit string
	switch {
	// Origin's when the repo has no such ref, or only an older one: local commits on it win.
	case fetchErr == nil && (localErr != nil || gitIn(repo, "merge-base", "--is-ancestor", local, remote) == nil):
		commit = remote
	case localErr == nil:
		commit = local
		if fetchErr != nil && statErr == nil {
			// Origin's commit for this same ref, taken before, may be ahead of the repo's own:
			// never move back from it. Any other HEAD (the repo's ref moved back, or the ref
			// named changed) moves to the repo's own.
			if head, _ := gitOut(path, "rev-parse", "HEAD"); head != "" && readOrigin(path) == head+" "+ref &&
				gitIn(repo, "merge-base", "--is-ancestor", local, head) == nil {
				warn("member %s: could not fetch %s, so %s stays where it is: %v", member, ref, path, fetchErr)
				return path, nil
			}
			warn("member %s: could not fetch %s, so %s moves to the repo's own: %v", member, ref, path, fetchErr)
		}
	case statErr == nil: // offline, say: the checkout made before still runs
		warn("member %s: could not fetch %s, so %s stays where it is: %v", member, ref, path, fetchErr)
		return path, nil
	default:
		return "", fmt.Errorf("member %s: no ref %q in %s, nor on its origin", member, ref, repo)
	}
	if statErr == nil {
		// Made before: move it to the ref as it is now, which may have changed.
		if head, _ := gitOut(path, "rev-parse", "HEAD"); head != commit {
			// Commits made on its detached HEAD would be left to its reflog alone, which a later remove deletes.
			if gitIn(path, "merge-base", "--is-ancestor", "HEAD", commit) != nil && unheld(path) {
				warn("member %s: %s has commits no branch holds, so it stays where it is, not at %s: put them on a branch (git -C %s branch <name>) for holt up to move it", member, path, ref, path)
				return path, nil
			}
			// Checkout would refuse local changes, failing every up, or carry them onto another commit.
			if dirty, err := gitwt.Dirty(path); err != nil || dirty != "" {
				warn("member %s: %s has local changes, so it stays where it is, not at %s: commit or discard them for holt up to move it", member, path, ref)
				return path, nil
			}
			if err := gitIn(path, "checkout", "--quiet", "--detach", commit); err != nil {
				return "", fmt.Errorf("member %s: moving to %s: %w", member, ref, err)
			}
		}
		writeOrigin(path, ref, commit, fetchErr == nil && commit == remote)
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := gitIn(repo, "worktree", "add", "--quiet", "--detach", path, commit); err != nil {
		return "", fmt.Errorf("member %s: checking out %s: %w", member, ref, err)
	}
	writeOrigin(path, ref, commit, fetchErr == nil && commit == remote)
	return path, nil
}

// originFile, in the worktree's own git dir (removed with it), records the
// origin commit and ref a ref worktree was last moved to: "<commit> <ref>".
func originFile(path string) string {
	dir, err := gitOut(path, "rev-parse", "--absolute-git-dir")
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "holt-origin")
}

// headFile, beside originFile, records the commit holt last moved the worktree to.
func headFile(origin string) string {
	return filepath.Join(filepath.Dir(origin), "holt-head")
}

func readOrigin(path string) string {
	f := originFile(path)
	if f == "" {
		return ""
	}
	b, _ := os.ReadFile(f)
	return strings.TrimSpace(string(b))
}

func writeOrigin(path, ref, commit string, fromOrigin bool) {
	f := originFile(path)
	if f == "" {
		return
	}
	// The commit holt put there, wherever from: no work of the user's (unheld).
	os.WriteFile(headFile(f), []byte(commit+"\n"), 0o644)
	if !fromOrigin {
		os.Remove(f)
		return
	}
	os.WriteFile(f, []byte(commit+" "+ref+"\n"), 0o644)
}

// fetchRef is the commit ref names on the repo's origin. It is fetched into a
// ref of this process's own, not FETCH_HEAD, which any other fetch in the repo
// rewrites; never prompting, and given up on after fetchTimeout.
func fetchRef(repo, ref string) (string, error) {
	dst := fmt.Sprintf("refs/holt/fetch/%d", os.Getpid())
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", repo, "fetch", "--quiet", "origin", "+"+ref+":"+dst)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = time.Second // ssh, left behind, keeps the output open
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("git fetch origin %s: %v: %s", ref, err, strings.TrimSpace(string(out)))
	}
	defer gitIn(repo, "update-ref", "-d", dst)
	return gitOut(repo, "rev-parse", dst+"^{commit}")
}

var fetchTimeout = time.Minute

func gitOut(dir string, args ...string) (string, error) {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

func gitIn(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// unsaved says what in the checkout at path removing it would lose: local
// changes, ignored files and directories (a .env.local, a dev database) other
// than holt's own .holt and build output (regenerable), or commits on its HEAD no ref holds (unheld). Empty when nothing, or
// path is no checkout.
func unsaved(path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	if dirty, err := gitwt.Dirty(path); err != nil || dirty != "" {
		return "has local changes"
	}
	// matching and -uall list each ignored file in an untracked directory, not the directory
	out, err := gitOut(path, "status", "--porcelain", "-z", "--ignored=matching", "--untracked-files=all")
	if err != nil {
		return "has ignored files"
	}
	for _, e := range strings.Split(out, "\x00") {
		// Dirty misses untracked files under status.showUntrackedFiles=no; -uall here does not
		if strings.HasPrefix(e, "?? ") {
			return "has local changes"
		}
		if p, ok := strings.CutPrefix(e, "!! "); ok && !regenerable(p) {
			return "has ignored files"
		}
	}
	if unheld(path) {
		return "has commits no branch holds"
	}
	return ""
}

// regenerable: an ignored path p under holt's own .holt or .holt-<setup>, or an
// ignored build output directory. Any other ignored path (a data/ or pgdata/
// directory) is the user's.
// shortcut: build output is a fixed list of names; add one here if bind keeps a worktree for it.
func regenerable(p string) bool {
	if top, _, _ := strings.Cut(p, "/"); top == ".holt" || strings.HasPrefix(top, ".holt-") {
		return true
	}
	d, ok := strings.CutSuffix(p, "/")
	if !ok {
		return false
	}
	switch filepath.Base(d) {
	case "node_modules", "dist", "build", "target":
		return true
	}
	return false
}

// unheld: the checkout at path has commits on its HEAD no branch, tag or
// remote ref holds, nor the commit holt last put there.
func unheld(path string) bool {
	args := []string{"rev-list", "-n1", "HEAD", "--not", "--branches", "--tags", "--remotes"}
	if c, _, ok := strings.Cut(readOrigin(path), " "); ok {
		args = append(args, c) // origin's commit holt checked out, held by no ref of the repo
	}
	if f := originFile(path); f != "" {
		if b, err := os.ReadFile(headFile(f)); err == nil {
			args = append(args, strings.TrimSpace(string(b)))
		}
	}
	out, err := gitOut(path, args...)
	return err != nil || out != ""
}

// dropOwned removes the worktrees holt made for an instance's ref bindings,
// with off those of components turned off since too: destroy's, as inst then
// names every member that still uses one.
func dropOwned(inst *registry.Instance, off bool) {
	owned := map[string]registry.Member{}
	for name, m := range inst.Members {
		if m.Owned {
			owned[name] = m
		}
	}
	var dirs []os.DirEntry
	if off {
		dirs, _ = os.ReadDir(filepath.Join(registry.StateDir(), "worktrees", inst.Name))
	}
	for _, d := range dirs {
		if _, ok := owned[d.Name()]; !ok {
			owned[d.Name()] = registry.Member{Checkout: refPath(inst.Name, d.Name())}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(owned)) {
		m := owned[name]
		if _, err := os.Stat(keptMark(inst.Name, name)); err == nil {
			warn("%s holds work left there by holt bind; leaving it", m.Checkout)
			continue
		}
		// Only ever a worktree holt made under its state dir, never the user's.
		if own := filepath.Join(registry.StateDir(), "worktrees", inst.Name) + string(filepath.Separator); !strings.HasPrefix(m.Checkout, own) {
			warn("member %s of %s runs from %s, which holt did not make; leaving it", name, inst.Name, m.Checkout)
			continue
		}
		if id, err := gitwt.Identify(m.Checkout); err == nil {
			if err := gitwt.RemoveWorktree(id.MainRoot(), m.Checkout, true); err != nil {
				warn("worktree %s of %s not removed: %v", m.Checkout, name, err)
			}
		} else {
			os.RemoveAll(m.Checkout)
		}
	}
	os.Remove(filepath.Join(registry.StateDir(), "worktrees", inst.Name))
}

// importScoped names each component's compose services and volumes
// <component>--<name>, so components never share one, and collects the
// container ports outputs need published.
func (p *Plan) importScoped() error {
	p.Expose = map[string][]int{}
	for _, name := range slices.Sorted(maps.Keys(p.MemberCompose)) {
		cs := p.MemberCompose[name]
		if len(cs.Files) == 0 {
			continue
		}
		if p.Members[name].AppPort != 0 {
			return fmt.Errorf("component %s: compose: in the scenario builds one container, and its holt.yml brings compose files; use one", name)
		}
		names, err := manifest.ComposeServices(cs.Files)
		if err != nil {
			return err
		}
		vols, err := manifest.ComposeVolumes(cs.Files)
		if err != nil {
			return err
		}
		for _, n := range names {
			p.Imported = append(p.Imported, name+"--"+n)
			p.deliverTo(name+"--"+n, cs.Secrets, cs.SecretsEnv)
		}
		for _, v := range vols {
			p.Volumes = append(p.Volumes, name+"--"+v)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(p.Provides)) {
		for _, out := range slices.Sorted(maps.Keys(p.Provides[name])) {
			pr := p.Provides[name][out]
			switch {
			case pr.Service != "" && pr.Process != "":
				return fmt.Errorf("component %s provides %s from both service %s and process %s; pick one", name, out, pr.Service, pr.Process)
			case pr.Service != "":
				svc := name + "--" + pr.Service
				if !slices.Contains(p.Imported, svc) {
					return fmt.Errorf("component %s provides %s from service %s, which its compose files do not define", name, out, pr.Service)
				}
				if pr.Port == 0 {
					return fmt.Errorf("component %s provides %s from service %s: port is required", name, out, pr.Service)
				}
				if !slices.Contains(p.Expose[svc], pr.Port) {
					p.Expose[svc] = append(p.Expose[svc], pr.Port)
				}
			case pr.Process != "":
				if _, ok := p.Processes[name][pr.Process]; !ok {
					return fmt.Errorf("component %s provides %s from process %s, which it does not have", name, out, pr.Process)
				}
			default:
				return fmt.Errorf("component %s provides %s from nothing: give it process: or service: and port:", name, out)
			}
		}
	}
	return nil
}

// output is what a component offers under a name. A component that
// declares no outputs offers http: its web process, or its compose app.
func (p *Plan) output(member, name string) (manifest.Provide, bool) {
	if pr, ok := p.Provides[member][name]; ok {
		return pr, true
	}
	if len(p.Provides[member]) == 0 && name == "http" {
		if p.Members[member].AppPort != 0 {
			return manifest.Provide{}, true
		}
		if _, ok := p.Processes[member]["web"]; ok {
			return manifest.Provide{Process: "web"}, true
		}
	}
	return manifest.Provide{}, false
}

// wires checks the scenario's wires against what components need and
// provide, and resolves each to where the provider listens.
func (p *Plan) wires() ([]registry.Wire, error) {
	var out []registry.Wire
	wired := map[string]bool{}
	for _, w := range p.Workspace.Wires {
		needs := p.Needs[w.Consumer]
		need, declared := needs[w.Need]
		if len(needs) > 0 && !declared {
			return nil, fmt.Errorf("wire %s.%s: component %s needs %s, not %s", w.Consumer, w.Need, w.Consumer, strings.Join(slices.Sorted(maps.Keys(needs)), ", "), w.Need)
		}
		pr, ok := p.output(w.Provider, w.Output)
		if !ok {
			have := slices.Sorted(maps.Keys(p.Provides[w.Provider]))
			return nil, fmt.Errorf("wire %s.%s: %s.%s: component %s provides %s", w.Consumer, w.Need, w.Provider, w.Output, w.Provider, or(strings.Join(have, ", "), "nothing it declares"))
		}
		kind := or(pr.Kind, w.Output)
		if need.Kind != "" && need.Kind != kind {
			return nil, fmt.Errorf("wire %s.%s: it needs %s, and %s.%s is %s", w.Consumer, w.Need, need.Kind, w.Provider, w.Output, kind)
		}
		if wired[w.Consumer+"."+w.Need] {
			return nil, fmt.Errorf("wire %s.%s appears twice", w.Consumer, w.Need)
		}
		wired[w.Consumer+"."+w.Need] = true
		rw := registry.Wire{Consumer: w.Consumer, Need: w.Need, Provider: w.Provider, Output: w.Output, Kind: kind}
		switch {
		case pr.Service != "":
			rw.Service, rw.Port = w.Provider+"--"+pr.Service, pr.Port
		case p.Members[w.Provider].AppPort != 0:
			rw.Port = p.Members[w.Provider].AppPort
		}
		out = append(out, rw)
	}
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(p.Needs)) {
		for _, n := range slices.Sorted(maps.Keys(p.Needs[name])) {
			if !p.Needs[name][n].Optional && !wired[name+"."+n] {
				missing = append(missing, name+"."+n)
			}
		}
	}
	for _, w := range p.Workspace.Dropped {
		if need, ok := p.Needs[w.Consumer][w.Need]; ok && !need.Optional || !ok && len(p.Needs[w.Consumer]) == 0 {
			return nil, fmt.Errorf("component %s needs %s from %s, which is off: holt up --only %s,%s, or make the need optional: true",
				w.Consumer, w.Need, w.Provider, w.Consumer, w.Provider)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("scenario %s does not wire %s: add wire: { %s: <component>.<output> }", p.Workspace.Name, strings.Join(missing, ", "), missing[0])
	}
	return out, nil
}

// containers is, per component, the containers it runs: its compose
// services, or the one its scenario builds.
func (p *Plan) containers() map[string][]string {
	out := map[string][]string{}
	for _, svc := range p.Imported {
		comp, _, _ := strings.Cut(svc, "--")
		out[comp] = append(out[comp], svc)
	}
	for name, m := range p.Members {
		if m.AppPort != 0 {
			out[name] = append(out[name], name)
		}
	}
	return out
}

// scopedNetwork is a scenario's network policy. Containers of one
// component reach each other under their own names; a consumer reaches
// the containers of what it is wired to, or, for a host process, a relay;
// every component reaches the scenario's catalog services. Egress is per
// component.
func (p *Plan) scopedNetwork() (*driver.Network, map[string]string, error) {
	ws := p.Workspace
	if ws.Network == nil {
		return nil, nil, nil
	}
	for name := range ws.Network.Egress {
		if _, ok := ws.Members[name]; !ok && !slices.ContainsFunc(p.Services, func(s catalog.Resolved) bool { return s.Name == name }) {
			return nil, nil, fmt.Errorf("network egress: no component or service %q", name)
		}
	}
	nw := &driver.Network{Egress: map[string]driver.Egress{}, Host: map[string]bool{}, Links: [][2]string{}, Alias: map[string]string{}, Relays: map[string]driver.Relay{}}
	policy := map[string]string{}
	set := func(container, owner string, onHost bool) {
		e := ws.Network.For(owner)
		nw.Egress[container] = driver.Egress{Mode: e.Mode, Allow: e.Allow}
		text := "egress " + e.Mode
		if e.Mode == "allow" {
			text = "egress " + strings.Join(e.Allow, ", ")
		}
		if onHost {
			text += " (advisory: not enforced on the host)"
		} else {
			text += " (enforced)"
		}
		policy[container] = text
	}
	link := func(a, b string) {
		if a != b && !slices.Contains(nw.Links, [2]string{a, b}) && !slices.Contains(nw.Links, [2]string{b, a}) {
			nw.Links = append(nw.Links, [2]string{a, b})
		}
	}
	ctrs := p.containers()
	for _, name := range slices.Sorted(maps.Keys(ws.Members)) {
		if hostRun(p, name) {
			nw.Host[name] = true
			set(name, name, true)
		}
		cs := ctrs[name]
		for i, c := range cs {
			set(c, name, false)
			if _, svc, ok := strings.Cut(c, "--"); ok {
				nw.Alias[c] = svc
			}
			for _, d := range cs[i+1:] {
				link(c, d)
			}
			for _, s := range p.Services {
				link(c, s.Name)
			}
		}
	}
	for _, s := range p.Services {
		set(s.Name, s.Name, false)
	}
	containers := map[string]bool{}
	for _, cs := range ctrs {
		for _, c := range cs {
			containers[c] = true
		}
	}
	for _, s := range p.Services {
		containers[s.Name] = true
	}
	for _, w := range p.Wires {
		var to []string
		switch {
		case w.Service != "":
			to = []string{w.Service}
		case w.Port != 0:
			to = []string{w.Provider}
		}
		for _, c := range ctrs[w.Consumer] {
			if to == nil {
				r := nw.Relays[w.Provider]
				if !slices.Contains(r.Consumers, c) {
					r.Consumers = append(r.Consumers, c)
				}
				nw.Relays[w.Provider] = r
			}
			for _, t := range to {
				link(c, t)
			}
		}
	}
	if err := networkExtras(ws.Network, nw, func(n string) bool { return containers[n] }, policy); err != nil {
		return nil, nil, err
	}
	return nw, policy, nil
}

// hostRun reports whether a component runs a process on the host: it has
// processes and is not one container its scenario builds or an image.
func hostRun(p *Plan, name string) bool {
	m := p.Members[name]
	return m.AppPort == 0 && m.Image == "" && len(p.Processes[name]) > 0
}

// scopedPublished is, per <component>--<service>, the container ports it
// publishes, those its outputs need appended, in the order the driver
// publishes them.
func (p *Plan) scopedPublished(ctx context.Context, imp driver.Importer) (map[string][]int, error) {
	out := map[string][]int{}
	for _, name := range slices.Sorted(maps.Keys(p.MemberCompose)) {
		cs := p.MemberCompose[name]
		if len(cs.Files) == 0 {
			continue
		}
		pub, err := imp.Published(ctx, [][]string{cs.Files}, cs.Profiles, p.ComposeEnv)
		if err != nil {
			return nil, fmt.Errorf("component %s: %w", name, err)
		}
		for svc, ports := range pub {
			key := name + "--" + svc
			for _, t := range p.Expose[key] {
				if !slices.Contains(ports, t) {
					ports = append(ports, t)
				}
			}
			out[key] = ports
		}
	}
	return out, nil
}

// components is what the driver runs of each component's compose files.
func (p *Plan) components(inst *registry.Instance) []driver.Component {
	var out []driver.Component
	for _, name := range slices.Sorted(maps.Keys(p.MemberCompose)) {
		cs := p.MemberCompose[name]
		if len(cs.Files) == 0 {
			continue
		}
		c := driver.Component{Name: name, Files: cs.Files, Profiles: cs.Profiles, Env: envgen.WireEnv(inst, name, true),
			Expose: map[string][]int{}, Image: p.Members[name].Image}
		for key, ports := range p.Expose {
			if comp, svc, _ := strings.Cut(key, "--"); comp == name {
				c.Expose[svc] = ports
			}
		}
		out = append(out, c)
	}
	return out
}

// outputKeys are the port keys of host processes' outputs other than web.
func (p *Plan) outputKeys() []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(p.Provides)) {
		for _, o := range slices.Sorted(maps.Keys(p.Provides[name])) {
			if pr := p.Provides[name][o]; pr.Process != "" && pr.Process != "web" {
				out = append(out, envgen.OutputKey(name, o))
			}
		}
	}
	return out
}

// httpService is the published service a component's http output comes
// from, whose port its host name routes to; "" for none.
func (p *Plan) httpService(name string) string {
	if pr, ok := p.Provides[name]["http"]; ok && pr.Service != "" {
		return name + "--" + pr.Service
	}
	return ""
}
