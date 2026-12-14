package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/mbroadhead/holt/internal/gitwt"
	"github.com/mbroadhead/holt/internal/recipe"
)

func pushCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "push <image>",
		Short: "Build this checkout's image with its recipe inside and push it; holt run <image> then runs it anywhere",
		Long: "Builds the one compose_files service that has build:, labels the image with holt.yml and\n" +
			"its compose files, and pushes it as <image>, such as ghcr.io/acme/api:1.4, with your docker login.\n" +
			"holt.local.yml is never included. A recipe runs in containers only: bind mounts, host variables\n" +
			"and anything else that reaches the host are refused here, as holt run would refuse them.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			image := args[0]
			if _, err := recipe.Dir(image); err != nil {
				return err
			}
			id, err := gitwt.Identify(cwd())
			if err != nil {
				return err
			}
			rec, files, builder, err := recipe.Pack(id.Root)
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
			base := []string{"compose", "-p", "holt-push"}
			for _, f := range files {
				base = append(base, "-f", filepath.Join(id.Root, f))
			}
			base = append(base, "-f", tmp.Name())
			for _, verb := range []string{"build", "push"} {
				if err := docker(cmd.Context(), append(base, verb, builder)...); err != nil {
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
		if err := docker(ctx, "pull", image); err != nil {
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

// docker runs docker with its output on stderr.
func docker(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", args[0], err)
	}
	return nil
}
