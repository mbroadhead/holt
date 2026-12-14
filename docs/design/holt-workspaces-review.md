# Is Paymentbox-com/holt-workspaces still the right shape?

Checked against `fix/review-bugs` at 37f42cf, on 2026-12-14.

## Verdict

Yes. The repo is the pattern holt now documents for team workspaces (the README's
git-source example is a `holt-workspaces` repo). Its one workspace, `ach.yml`, loads
cleanly as a local `workspace_dirs` folder. It needs one 4-line change before it works
as a git source, which is the setup the README now recommends.

## Results

| Setup | `holt ws check` |
|---|---|
| `workspace_dirs: [<local clone>]` (the repo's README) | ok |
| `workspace_dirs: [{git: ..., ref: main}]` | fails: `member achsite: path "../achsite" would be inside holt's clone of the source` |
| git source, with the change below | ok |
| local folder, with the change below | ok |

## Change needed in holt-workspaces

Use a `repos.yml` entry in place of the relative path. A checkout defaults to
`~/src/achsite`, and `repos.achsite.path` in `~/.config/holt/config.yml` overrides it.
This works for both local folders and git sources.

```diff
--- a/ach.yml
+++ b/ach.yml
-    path: ../achsite    # relative to this file: clone the repos side by side
+    repo: achsite       # repos.yml: ~/src/achsite unless config.yml repos: says
--- /dev/null
+++ b/repos.yml
+# Repos the workspace files name with repo:. A checkout defaults to ~/src/<name>;
+# set repos.<name>.path in ~/.config/holt/config.yml to put it elsewhere.
+achsite: { url: git@github.com:Paymentbox-com/achsite.git }
```

The README also needs these updates:
- Replace "Set up" with the `git:` source form, `holt ws pull`, and the `repos:` override.
- Drop "Needs a holt with workspace-level `compose_files` (mbroadhead/holt#17)". #17 is merged.

## Friction on the holt side, not fixed here

`buildPaths` treats any `$` in a compose path as dynamic
(`internal/workspace/buildpaths.go`). That includes `${HOLT_CHECKOUT_ACHSITE}` and
`${HOLT_WORKSPACE_DIR}`, which holt sets itself, and which a source's `.env` cannot
override because the shell environment wins. So `holt approve` for `ach` grants
"the whole source at tree ...". With a git source, any commit to holt-workspaces then
asks every developer to approve `ach` again, including a README edit or another app's
workspace. `ach/compose.yml` cannot avoid the variables, because the Dockerfile lives in
the workspace repo and the build context is the member checkout.

Possible fix: before the `$` check, resolve `HOLT_WORKSPACE_DIR` to the workspace file's
folder, and treat `HOLT_CHECKOUT_*` paths as outside the source.
This matters more as the repo adds workspaces.
