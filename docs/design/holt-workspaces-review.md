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

## Fixed on the holt side

`buildPaths` treated any `$` in a compose path as dynamic, including holt's own
`${HOLT_CHECKOUT_ACHSITE}` and `${HOLT_WORKSPACE_DIR}`. As a result, `ach` granted
"the whole source", and any commit to holt-workspaces would have asked everyone to
approve `ach` again. holt sets both variables in compose's process environment, which
a `.env` cannot override. So `buildPaths` now resolves `HOLT_WORKSPACE_DIR` to the
workspace folder and names a `HOLT_CHECKOUT_<MEMBER>` path by the member's path, not
its contents, since it holds the member's own code. Only members of the workspace
count: holt does not set the variable for any other name, so a `.env` can. Defaults,
`..` and other variables stay dynamic, including a `..` in a dockerfile. To keep that safe, a remote
workspace member path inside or holding any setup's clones of remote sources is refused.
`ach` now grants `ach/compose.yml`'s folder by tree and the `achsite` checkout's path.
