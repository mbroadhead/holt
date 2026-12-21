package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/config"
	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/manifest"
	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/recipe"
	"github.com/mbroadhead/holt/internal/registry"
)

// imageName is an image as the person named it, with config.yml's registry
// before a name that has no /.
func imageName(arg string) (string, error) {
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	if cfg.Registry != "" && !strings.Contains(arg, "/") {
		arg = strings.TrimSuffix(cfg.Registry, "/") + "/" + arg
	}
	_, err = recipe.Repo(arg)
	return arg, err
}

// serviceOutputs are the outputs of provides a recipe can serve: a compose
// service's, as it runs no process on the host.
func serviceOutputs(provides map[string]manifest.Provide) map[string]manifest.Provide {
	out := map[string]manifest.Provide{}
	for name, p := range provides {
		if p.Process == "" {
			out[name] = p
		}
	}
	return out
}

func pushCmd() *cobra.Command {
	var stack, platforms []string
	cmd := &cobra.Command{
		Use:   "push <image>",
		Short: "Build this checkout's image with its recipe inside and push it; holt run <image> then runs it anywhere",
		Long: "Packs what holt up runs here: the services and compose files of this checkout's holt.yml, or of\n" +
			"its workspace file when the repo holds none, and what its containers may reach. Builds the one\n" +
			"compose service that has build:, labels the image with them, and pushes it as <image>, such as\n" +
			"ghcr.io/acme/api:1.4, with your docker login. A recipe runs in containers only: bind mounts, host\n" +
			"variables and anything else that reaches the host are refused here, as holt run would refuse them.\n\n" +
			"With --stack it pushes no server but a list of them, from any folder: holt run <image> then starts\n" +
			"every one in a single instance, where each reaches the others by service name.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			image, err := imageName(args[0])
			if err != nil {
				return err
			}
			if len(stack) > 0 {
				return pushStack(cmd.Context(), image, stack)
			}
			// What holt up would run here, so the files may be the checkout's own
			// or its workspace's, and the repo may hold none.
			plan, err := orchestrator.Resolve(cwd())
			if err != nil {
				return err
			}
			web, key := plan.WebPort, "web" // key: the route's, as plan.Subdomains names it
			if ws := plan.Workspace; ws != nil {
				if ws.Scoped || len(ws.Members) != 1 {
					return fmt.Errorf("%s has %d members, and an image holds one server: push each from a workspace of its own, then list them with holt push <image> --stack", ws.Name, len(ws.Members))
				}
				web, key = plan.MemberWeb[plan.Member], plan.Member
			}
			// shortcut: one set, as docker compose resolves every file's paths from the first one's folder.
			if len(plan.ComposeSets) != 1 {
				return fmt.Errorf("holt push takes the compose files of holt.yml or of the workspace file, and found %d sets", len(plan.ComposeSets))
			}
			files := plan.ComposeSets[0]
			services := map[string]string{}
			for _, s := range plan.Services {
				services[s.Name] = s.Version
			}
			holt := map[string]any{"project": plan.Project, "services": services, "compose_profiles": plan.ComposeProfiles}
			if web != "" {
				holt["web_port"] = web
			}
			if plan.Subdomains[key] {
				holt["web_subdomains"] = true
			}
			if len(plan.Routes) > 0 {
				holt["routes"] = plan.Routes // names only ports the recipe publishes
			}
			// What a scenario wires: the repo's own holt.yml's, or the one member's.
			provides, needs := plan.Provides[plan.Member], plan.Needs[plan.Member]
			if plan.Workspace == nil {
				m, err := manifest.Load(plan.ID.Root)
				if err != nil {
					return err
				}
				provides, needs = m.Provides, m.Needs
			}
			if out := serviceOutputs(provides); len(out) > 0 {
				holt["provides"] = out
			}
			if len(needs) > 0 {
				holt["needs"] = needs
			}
			// No env: the plan's has holt.local.yml's, which may hold a secret.
			rec, builder, err := recipe.Pack(holt, files)
			if err != nil {
				return err
			}
			// What each container reaches here is what it may reach where it runs.
			rec.Egress = map[string][]string{}
			for _, s := range plan.Imported {
				if plan.Network == nil {
					rec.Egress[s] = []string{"*"} // no policy here: open
				} else if e := plan.Network.Egress[s]; e.Mode == "open" {
					rec.Egress[s] = []string{"*"}
				} else if e.Mode == "allow" {
					rec.Egress[s] = e.Allow
				}
			}
			rec.Source = gitwt.Origin(plan.ID.Root)
			// A compose file over the repo's: the same build, tagged and labeled.
			build := map[string]any{"labels": map[string]string{recipe.Label: rec.Encode()}}
			if len(platforms) > 0 {
				build["platforms"] = platforms
			}
			over, err := yaml.Marshal(map[string]any{"services": map[string]any{builder: map[string]any{"image": image, "build": build}}})
			if err != nil {
				return err
			}
			tmp, err := os.CreateTemp("", "holt-push-*.yml")
			if err != nil {
				return err
			}
			defer os.Remove(tmp.Name())
			if _, err := tmp.Write(over); err != nil {
				return err
			}
			if err := tmp.Close(); err != nil {
				return err
			}
			// Without a terminal, bake refuses a Dockerfile outside the build
			// context, where a workspace keeps one, unless its file check is off.
			env := append(os.Environ(), "BUILDX_BAKE_ENTITLEMENTS_FS=0")
			// What the files' build reads: HOLT_CHECKOUT_<MEMBER>, HOLT_WORKSPACE_DIR.
			for k, v := range plan.ComposeEnv {
				env = append(env, k+"="+v)
			}
			base := []string{"compose", "-p", "holt-push"}
			for _, f := range files {
				base = append(base, "-f", f)
			}
			base = append(base, "-f", tmp.Name())
			for _, verb := range []string{"build", "push"} {
				if err := docker(cmd.Context(), env, append(base, verb, builder)...); err != nil {
					return fmt.Errorf("%s of %s as %s: %w", verb, builder, image, err)
				}
			}
			fmt.Println(image) // alone on stdout, for a script
			return nil
		},
	}
	cmd.Flags().StringSliceVar(&stack, "stack", nil, "push a stack of these servers' images instead of this checkout")
	cmd.Flags().StringSliceVar(&platforms, "platform", nil, "build for these, as linux/amd64,linux/arm64; default this machine's alone")
	return cmd
}

// pushStack pushes an image that holds only a recipe naming servers, for
// both architectures: it has no code to run on either.
func pushStack(ctx context.Context, image string, servers []string) error {
	rec := recipe.Recipe{}
	for _, s := range servers {
		name, err := imageName(s)
		if err != nil {
			return err
		}
		rec.Stack = append(rec.Stack, name)
	}
	dir, err := os.MkdirTemp("", "holt-stack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	list, _ := json.MarshalIndent(rec.Stack, "", "  ")
	for name, data := range map[string][]byte{"Dockerfile": []byte("FROM scratch\nCOPY stack.json /\n"), "stack.json": list} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			return err
		}
	}
	if err := docker(ctx, nil, "buildx", "build", "--platform", "linux/amd64,linux/arm64", "--label", recipe.Label+"="+rec.Encode(), "--tag", image, "--push", dir); err != nil {
		return err
	}
	fmt.Println(image)
	return nil
}

// fetch has image on this machine and reads its recipe. pull is docker run's
// --pull: missing pulls only an image this machine lacks, always pulls
// first, never refuses to. pinned names the image by the digest it has now,
// so the instance keeps running it until holt run moves it.
func fetch(ctx context.Context, image, pull string) (rec recipe.Recipe, pinned string, err error) {
	repo, err := recipe.Repo(image)
	if err != nil {
		return rec, "", err
	}
	have := exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() == nil
	switch {
	case pull != "missing" && pull != "always" && pull != "never":
		return rec, "", fmt.Errorf("--pull %q: use missing, always or never", pull)
	case pull == "never" && !have:
		return rec, "", fmt.Errorf("%s is not on this machine, and --pull never", image)
	case pull == "always" || pull == "missing" && !have:
		if err := docker(ctx, nil, "pull", image); err != nil {
			host, _, _ := strings.Cut(image, "/")
			return rec, "", fmt.Errorf("%s: %w; a private image needs docker login %s first, and read access to it", image, err, host)
		}
	}
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", `{{json .RepoDigests}} {{index .Config.Labels "`+recipe.Label+`"}}`, image).Output()
	if err != nil {
		return rec, "", fmt.Errorf("docker image inspect %s: %w", image, err)
	}
	digests, label, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	if label == "" {
		return rec, "", fmt.Errorf("%s carries no recipe: publish it with holt push", image)
	}
	if rec, err = recipe.Decode(label); err != nil {
		return rec, "", fmt.Errorf("%s: %w", image, err)
	}
	pinned = image // one never pushed has no digest
	var ds []string
	json.Unmarshal([]byte(digests), &ds)
	for _, d := range ds {
		if strings.HasPrefix(d, repo+"@") {
			pinned = d
		}
	}
	return rec, pinned, nil
}

// servers is the servers image runs: itself, or each one a stack names.
// Every server of a stack is tried before any error, so a person asks for
// all the access they lack at once.
func servers(ctx context.Context, image, pull string) ([]recipe.Member, error) {
	rec, pinned, err := fetch(ctx, image, pull)
	if err != nil {
		return nil, err
	}
	if len(rec.Stack) == 0 {
		return []recipe.Member{{Image: pinned, Source: rec.Source, Recipe: rec}}, nil
	}
	var out []recipe.Member
	var failed []string
	for _, ref := range rec.Stack {
		r, pin, err := fetch(ctx, ref, pull)
		switch {
		case err != nil:
			failed = append(failed, err.Error())
		case len(r.Stack) > 0:
			failed = append(failed, ref+" is a stack itself, and a stack lists servers")
		default:
			out = append(out, recipe.Member{Image: pin, Source: r.Source, Recipe: r})
		}
	}
	if len(failed) > 0 {
		return nil, fmt.Errorf("cannot get %d of the %d servers of %s:\n  %s", len(failed), len(rec.Stack), image, strings.Join(failed, "\n  "))
	}
	return out, nil
}

// runImage brings up the instance of an image holt push made, from the image alone.
func runImage(ctx context.Context, o orchestrator.Orchestrator, image, pull, as string) (*registry.Instance, error) {
	image, err := imageName(image)
	if err != nil {
		return nil, err
	}
	members, err := servers(ctx, image, pull)
	if err != nil {
		return nil, err
	}
	name, dir, err := recipe.Install(image, as, members)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		fmt.Fprintf(os.Stderr, "holt: %s runs %s\n", name, m.Image)
	}
	inst, _, err := o.UpWith(ctx, dir, orchestrator.UpOptions{Scenario: name})
	if errors.Is(err, orchestrator.ErrNotApproved) {
		return nil, fmt.Errorf("%w\nholt run %s in a terminal asks you, once, to approve what its containers may reach", err, image)
	}
	return inst, err
}

func pullCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pull <image>",
		Short: "Fetch the newest of an image holt run takes, and of each server of a stack; holt run then moves the instance to it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			image, err := imageName(args[0])
			if err != nil {
				return err
			}
			members, err := servers(cmd.Context(), image, "always")
			if err != nil {
				return err
			}
			for _, m := range members {
				fmt.Println(m.Image)
			}
			return nil
		},
	}
}

func editCmd(o orchestrator.Orchestrator) *cobra.Command {
	var path string
	cmd := &cobra.Command{
		Use:   "edit <instance> <member>",
		Short: "Run one server of an instance holt run made from a checkout of its repo, cloned if it is not there",
		Long: "The member then builds and runs from the checkout's own holt.yml and compose files, in the same\n" +
			"instance, with the same data; the others stay on their images. The checkout is --path, else where\n" +
			"config.yml's clones puts the repo the image was pushed from. holt run <image> again returns every\n" +
			"member to its image. A repo that holds no holt.yml is run by its workspace file instead: get that.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			st, err := recipe.ReadStack(args[0])
			if err != nil {
				return err
			}
			m, ok := st.Members[args[1]]
			if !ok {
				return fmt.Errorf("%s has no member %q", args[0], args[1])
			}
			if path == "" {
				if m.Source == "" {
					return fmt.Errorf("%s does not say which repo it was pushed from; pass --path <checkout>", m.Image)
				}
				host, owner, repo, err := gitwt.ParseRemote(m.Source)
				if err != nil {
					return fmt.Errorf("%w: pass --path", err)
				}
				cfg, err := config.Load()
				if err != nil {
					return err
				}
				if path, err = cfg.ClonePath(host, owner, repo); err != nil {
					return err
				}
			}
			if path, err = filepath.Abs(path); err != nil {
				return err
			}
			if _, err := os.Stat(path); err != nil {
				if m.Source == "" {
					return err
				}
				if err := gitwt.Clone(m.Source, path); err != nil {
					return fmt.Errorf("git clone %s: %w", m.Source, err)
				}
			}
			if err := recipe.SetPath(args[0], args[1], path); err != nil {
				return err
			}
			inst, _, err := o.UpWith(cmd.Context(), path, orchestrator.UpOptions{Scenario: args[0]})
			if err != nil {
				return err
			}
			fmt.Printf("%s runs %s from %s: %s\n", inst.Name, args[1], path, portList(inst))
			return nil
		},
	}
	cmd.Flags().StringVar(&path, "path", "", "the checkout to run it from, instead of config.yml's clones layout")
	return cmd
}

func searchCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "search [term]",
		Short: "List the images of config.yml's registry that you can read, newest first",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			// shortcut: ghcr.io only, through gh and its login; another registry needs its own listing call.
			owner, ok := strings.CutPrefix(cfg.Registry, "ghcr.io/")
			if !ok || owner == "" || strings.Contains(owner, "/") {
				return fmt.Errorf("holt search lists ghcr.io: set registry: ghcr.io/<org> in %s", filepath.Join(config.Dir(), "config.yml"))
			}
			var out []byte
			for _, kind := range []string{"orgs", "users"} { // an org's packages, else a person's
				out, err = exec.CommandContext(cmd.Context(), "gh", "api", "--paginate", "/"+kind+"/"+owner+"/packages?package_type=container",
					"--jq", `sort_by(.updated_at) | reverse | .[] | [.name, .visibility, .updated_at] | @tsv`).Output()
				if err == nil {
					break
				}
			}
			if err != nil {
				return fmt.Errorf("gh api: %w: holt search needs gh, logged in with the read:packages scope (gh auth refresh -s read:packages)", err)
			}
			tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "IMAGE\tVISIBILITY\tUPDATED")
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if f := strings.Split(line, "\t"); len(f) == 3 && (len(args) == 0 || strings.Contains(f[0], args[0])) {
					fmt.Fprintf(tw, "%s/%s\t%s\t%s\n", cfg.Registry, f[0], f[1], f[2])
				}
			}
			return tw.Flush()
		},
	}
}

// docker runs docker with its output on stderr; a nil env is holt's own.
func docker(ctx context.Context, env []string, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", args[0], err)
	}
	return nil
}
