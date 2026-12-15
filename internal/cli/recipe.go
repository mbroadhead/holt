package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/orchestrator"
	"github.com/mbroadhead/holt/internal/recipe"
)

func pushCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "push <image>",
		Short: "Build this checkout's image with its recipe inside and push it; holt run <image> then runs it anywhere",
		Long: "Packs what holt up runs here: the services and compose files of this checkout's holt.yml, or of\n" +
			"its workspace file when the repo holds none. Builds the one compose service that has build:, labels\n" +
			"the image with them, and pushes it as <image>, such as ghcr.io/acme/api:1.4, with your docker login.\n" +
			"A recipe runs in containers only: bind mounts, host variables and anything else that reaches the\n" +
			"host are refused here, as holt run would refuse them.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			image := args[0]
			if _, err := recipe.Dir(image); err != nil {
				return err
			}
			// What holt up would run here, so the files may be the checkout's own
			// or its workspace's, and the repo may hold none.
			plan, err := orchestrator.Resolve(cwd())
			if err != nil {
				return err
			}
			web := plan.WebPort
			if ws := plan.Workspace; ws != nil {
				// shortcut: one server; a workspace of several is a stack, which holt run cannot start yet.
				if ws.Scoped || len(ws.Members) != 1 {
					return fmt.Errorf("%s has %d members, and holt push shares one server", ws.Name, len(ws.Members))
				}
				web = plan.MemberWeb[plan.Member]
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
			// No env: the plan's has holt.local.yml's, which may hold a secret.
			rec, builder, err := recipe.Pack(holt, files)
			if err != nil {
				return err
			}
			// A compose file over the repo's: the same build, tagged and labeled.
			over, err := yaml.Marshal(map[string]any{"services": map[string]any{builder: map[string]any{
				"image": image,
				"build": map[string]any{"labels": map[string]string{recipe.Label: rec.Encode()}},
			}}})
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
}

// pullRecipe unpacks the recipe in image's label; dir is the folder holt up
// then runs it from. pull is docker run's --pull: missing pulls only an image
// this machine lacks, always pulls first, never refuses to.
func pullRecipe(ctx context.Context, image, pull string) (dir string, err error) {
	if dir, err = recipe.Dir(image); err != nil {
		return "", err
	}
	have := exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() == nil
	switch {
	case pull != "missing" && pull != "always" && pull != "never":
		return "", fmt.Errorf("--pull %q: use missing, always or never", pull)
	case pull == "never" && !have:
		return "", fmt.Errorf("%s is not on this machine, and --pull never", image)
	case pull == "always" || pull == "missing" && !have:
		if err := docker(ctx, nil, "pull", image); err != nil {
			host, _, _ := strings.Cut(image, "/")
			return "", fmt.Errorf("%w; a private image needs docker login %s first, and read access to it", err, host)
		}
	}
	out, err := exec.CommandContext(ctx, "docker", "image", "inspect", "--format", `{{index .Config.Labels "`+recipe.Label+`"}}`, image).Output()
	if err != nil {
		return "", fmt.Errorf("docker image inspect %s: %w", image, err)
	}
	label := strings.TrimSpace(string(out))
	if label == "" {
		return "", fmt.Errorf("%s carries no recipe: publish it with holt push", image)
	}
	rec, err := recipe.Decode(label)
	if err != nil {
		return "", err
	}
	return dir, rec.Unpack(dir, image)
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
