# holt

Isolated dev infrastructure for every checkout, main or worktree: `holt up` starts
that checkout's own services on allocated ports and writes `.holt/env`.

A Rails app needs no `holt.yml`: the `rails` preset is detected from the Gemfile,
brings postgres and redis, links `config/master.key` and `config/credentials/*.key`
from the main checkout into a worktree, runs `bin/rails db:prepare` on the first `up`, and
leaves `DATABASE_URL` out so the test suite never reaches the development
database. Anything else lists its services:

```sh
go build -o ~/bin/holt ./cmd/holt
cat > holt.yml <<'YML'
preset: none            # optional: turn detection off
services:
  postgres: { version: "16" }
  redis: {}
hooks:                  # replaces the preset's list per hook
  after_create: [bin/setup]
link_files: [.env.local]  # added to the preset's; symlinked from the main checkout
seed: { strategy: clone }  # new worktrees copy the main checkout's postgres databases
YML
holt up          # adopt, allocate ports, start, wait for health, write .holt/env
holt status      # this instance
holt ls          # every instance on the machine
holt env         # --format sh|dotenv|json
holt run         # the preset's web process on $PORT
holt open        # http://myapp.localhost, or http://feat-x.myapp.localhost in a worktree
holt exec -- sh -c 'bin/rails server -p $PORT'
holt down        # stop, keep data
holt destroy     # stop, delete data, release ports
holt doctor      # Docker, Caddy, port 80, *.localhost DNS, stale instances, env loading
holt wt new feat/x   # worktree beside the main checkout (<main>-feat-x), linked files, holt up
holt wt ls           # checkouts with their instance, state and URL
holt wt rm feat/x    # destroy its instance, then remove the worktree; the branch stays
holt prune           # dry run: instances whose checkout is gone, orphaned containers and state
holt prune --yes     # remove them, with their data
holt top             # memory and CPU per workspace, instance and service, largest first
holt du [--all]      # disk: volumes, containers, built images; --all adds Docker's non-holt usage
holt gc [--yes]      # stop instances idle longer than gc.idle (default 12h); data stays
holt gc --destroy-after 14d --yes   # also destroy worktree instances down that long
holt snapshot [ws]   # save the main instance's data; new instances start from it
```

`top`, `du` and `gc` cover every instance on the machine; `--workspace <name>`
(a workspace, or a project outside one) or `--instance <name>` narrows them,
and `--json` prints JSON. An instance is idle when no `holt up`, `down`, `exec`
or `run` has touched it for that long and no process `holt exec` or `holt run`
started there is still running. `gc` never destroys a main checkout's instance.
Set the threshold in `~/.config/holt/config.yml`:

```yaml
gc:
  idle: 12h   # or 90m, 2d
```

`--instance <name>` makes `down`, `destroy`, `status`, `env`, `exec` and `open`
act on any instance, including one whose checkout was deleted.

Load the env into every shell in the checkout with `mise.toml`:

```toml
[env]
_.file = ".holt/env"
```

`holt up` starts one shared Caddy (from `caddy` on PATH: `mise use -g caddy`) and
adds the instance's route through its admin API on localhost:2019. It listens on
port 80, or 8080 when 80 is taken, and answers loopback clients only.
`holt router up|down|status` manages it; `holt router up` rebuilds every route
from the registry.

State lives in `~/.local/state/holt` (`$HOLT_STATE_DIR` overrides it).

## Workspaces

A workspace is one environment spanning several repos, declared outside all of
them in `~/.config/holt/workspaces/<name>.yml`. `holt up` in a checkout of any
member brings up the whole workspace for that branch: `<name>` for main
checkouts, `<name>-<branch>` for a worktree, each with its own services,
ports and hostnames (`<member>.<name>.localhost`,
`<member>.<branch>.<name>.localhost`).

```yaml
name: shop
members:
  web:                       # runs on the host, like a project of its own
    path: ~/src/shop-web     # its main checkout
    env:
      API_URL: "{{ .Members.api.URL }}"
  api:                       # built from its checkout and run by compose
    path: ~/src/shop-api
    compose:
      build: docker
      port: 8000
      env:
        DB_HOST: "{{ .Services.postgres.Internal }}"   # postgres:5432
        WEB: "{{ .Members.web.Internal }}"              # host.docker.internal:<port>
services:
  postgres: { version: "16" }
bootstrap:                   # after services are up, before after_create
  - name: load-fixtures
    in: api
    run: ./bin/load-fixtures
    once: true               # or done_when: <shell test>
```

Other members run from a worktree on the same branch when one exists, else
from their main checkout. `holt env|exec|run --member api` act on another
member of the instance; `holt ws ls` lists workspaces, instances and URLs.
`workspace: <name>` in `holt.local.yml` picks one when a repo is in several;
`workspace: none` opts out.

### Network policy

A `network:` section turns on policy for the workspace's containers. Each
then sits on internal networks only, and the host reaches it through a small
gateway published on `127.0.0.1`, so ports and hostnames stay the same.

```yaml
network:
  default: { egress: deny }  # deny (the default) or open
  egress:
    api: { allow: [example.com, "*.stripe.com"] }  # HTTPS through a filtering proxy
    worker: open                                   # straight to the internet
  links:                     # omit: every container reaches every other
    - api -> postgres
```

- `deny`: no route out. `open`: full egress. `allow`: an HTTPS proxy
  (`HTTP(S)_PROXY` set) that lets CONNECT through to port 443 on the listed
  domains only.
- `links` pairs containers that may talk; the rest cannot resolve each other.
  A link is two-way.
- Host members cannot be enforced: `allow` gives them a proxy and
  `HTTP(S)_PROXY`, which a program may ignore. `holt status` marks each rule
  enforced or advisory.
- Under policy, containers cannot reach host members (`host.docker.internal`).

### Snapshots

Restoring a big dump takes minutes; do it once, in the main checkout, and let
every other instance start from a copy.

```sh
holt snapshot shop             # copy the main instance's service data (services stop meanwhile)
holt snapshot shop --refresh   # replace it, e.g. after loading a new dump
holt snapshot ls
holt snapshot rm shop          # instances made from it keep their data
```

An instance's first `holt up` fills its volumes from the snapshot of its
workspace (or project) before its services start, for each service whose
version matches; others start empty, with a warning. Bootstrap steps marked
`once` that had run when the snapshot was taken count as done, so only the
rest run, such as a `done_when` migration step. `holt du` lists snapshots, and
`holt prune` deletes one once no instance of its workspace is left.
Compose copies volumes in full, so each copy costs the snapshot's size on disk.
