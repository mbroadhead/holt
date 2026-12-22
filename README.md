# holt

Isolated dev infrastructure for every checkout, main or worktree: `holt up` starts
that checkout's own services on allocated ports and writes `.holt/env`.

A Rails app needs no `holt.yml`: the `rails` preset is detected from the Gemfile,
brings postgres and redis, links `config/master.key` and `config/credentials/*.key`
from the main checkout into a worktree, runs `bin/rails db:prepare` on the first `up`, and
leaves `DATABASE_URL` out so the test suite never reaches the development
database. Other presets, each detected from one file:

| Preset | Detected by | Services | `holt start` |
| --- | --- | --- | --- |
| `rails` | `Gemfile` names rails | postgres, redis | `bin/rails server -b 127.0.0.1 -p $PORT` |
| `django` | `manage.py` names django | postgres | `python manage.py runserver 127.0.0.1:$PORT`; `migrate` on the first up |
| `fastapi` | `pyproject.toml` or `requirements.txt` names fastapi | postgres | `uvicorn app.main:app --reload --host 127.0.0.1 --port $PORT` |
| `perl-mojo` | `cpanfile` names Mojolicious | postgres | `morbo -l http://127.0.0.1:$PORT script/app` |

`examples/fastapi` and `examples/perl-mojo` start with nothing but their
`holt.yml`. Catalog services: `postgres`, `redis`, `mysql` (`MYSQL_URL`,
`MYSQL_HOST`, `MYSQL_TCP_PORT`; no `DATABASE_URL`, so it runs beside Postgres
mid-migration) and `mailpit` (SMTP on the service port, `SMTP_URL`; its web
inbox on a second port, `MAILPIT_URL`). Anything else lists its services:

```sh
brew install mbroadhead/tap/holt   # macOS
go install github.com/mbroadhead/holt/cmd/holt@latest   # Linux and others, Go 1.25+
# or the .rpm / .deb from https://github.com/mbroadhead/holt/releases
holt init        # or write a starter holt.yml: detected preset, its services, the rest as comments
cat > holt.yml <<'YML'
preset: none            # optional: turn detection off
services:
  postgres: { version: "16" }
  redis: {}
hooks:                  # replaces the preset's list per hook; $HOLT_BIN calls holt back
  after_create: [bin/setup]
link_files: [.env.local]  # added to the preset's; symlinked from the main checkout
env:                    # over the preset's env; templated like it
  PERL5LIB: local/lib/perl5
processes:              # replaces the preset's per process; holt start [name]
  web: { cmd: morbo -l http://127.0.0.1:$PORT script/reports }
seed: { strategy: clone }  # new worktrees copy the main checkout's postgres databases
YML
holt up          # adopt, allocate ports, start, wait for health, write .holt/env
holt status      # this instance
holt status -a   # the whole machine: workspaces, scenarios, instances, services, health; flags idle and left-over instances
holt ls          # every instance on the machine
holt env         # --format sh|dotenv|json
holt config      # what holt up would run: the env, then the compose file; allocates ports, starts nothing
holt watch       # docker compose watch on this instance: its compose files' develop: sections
holt start       # the preset's web process on $PORT
holt start -d    # the same in the background, its output in a log file; --all -d for every process
holt stop [process]   # end what start -d started: one process, or all; holt down and destroy do too
holt use real    # this instance's compose profiles, in place of the config's; holt use --default returns
holt open        # http://myapp.localhost, or http://feat-x.myapp.localhost in a worktree
holt exec -- sh -c 'bin/rails server -p $PORT'
holt logs [-f] [service...]   # this instance's container logs
holt sh postgres              # psql on the database DATABASE_URL names (the server's own until it exists)
holt sh redis -- redis-cli info   # or any command there; exit status passes through
holt down        # stop, keep data
holt destroy     # stop, delete data, release ports
holt doctor      # Docker, Caddy, port 80, *.localhost DNS, stale, idle and left-over instances, routes that answer 502, env loading
holt docs        # this guide and a command reference from the binary, in the browser
holt clone <url>     # clone to config.yml's clones, e.g. ~/src/{host}/{owner}/{repo}
holt migrate         # move this repo's main checkout to its clones path; worktrees and instances follow
holt wt new feat/x   # worktree at config.yml's worktrees (default <project>-feat-x beside the main checkout), linked files, holt up
holt wt ls           # checkouts with their instance, state and URL
holt wt rm feat/x    # destroy its instance, then remove the worktree; the branch stays
                     # (a workspace instance other members' worktrees still use stays up)
holt prune           # dry run: instances whose checkout is gone, orphaned containers and state, unused dataset downloads
holt prune --yes     # remove them, with their data
holt top             # memory and CPU per workspace, instance and service, largest first
holt du [--all]      # disk: volumes, containers, built images; --all adds Docker's non-holt usage
holt gc [--yes]      # stop instances idle longer than gc.idle (default 12h); data stays
holt gc --destroy-after 14d --yes   # also destroy worktree instances down that long
holt keep [--off]    # mark this instance kept: gc and prune never destroy it
holt snapshot [ws]   # save the main instance's data; new instances start from it
holt dataset encrypt <file> --key <secret>  # encrypt a dump once, to a key holt keeps; prints its sha256
```

`top`, `du` and `gc` cover every instance on the machine; `--workspace <name>`
(a workspace, or a project outside one) or `--instance <name>` narrows them,
and `--json` prints JSON. An instance is idle when no `holt up`, `down`, `exec`
or `start` has touched it for that long and no process `holt exec` or `holt start`
started there is still running. `gc` never destroys a main checkout's instance,
nor one marked with `holt keep` (`--instance <name>` for another, `--off` to
clear it), which `holt prune` leaves too once its checkout is gone: for an
instance whose data must outlive idle weeks, such as a restored production
copy. Only `holt destroy` removes a kept instance.
Set the threshold in `~/.config/holt/config.yml`:

```yaml
gc:
  idle: 12h   # or 90m, 2d
```

`worktrees:` in the same file is where `holt wt new` checks a branch out:
relative to the main checkout, `~/...`, or absolute. `{main}` is the project's
name (below), `{branch}` the branch's slug, and `{host}`, `{owner}` and `{repo}`
come from the origin remote's URL; `--path` overrides it.

```yaml
worktrees: ../{main}-{branch}     # default: src/pbx-feat-x beside src/pbx
worktrees: ../{branch}            # pbx/checkouts/main -> pbx/checkouts/feat-x
worktrees: ~/wt/{main}/{branch}   # ghq: keep worktrees out of the ghq root
worktrees: ~/worktrees/{host}/{owner}/{repo}/{branch}   # gwq's layout
```

In a bare repo, such as `ghq get --clean-bare`'s `repo/.git`, the main
checkout is the worktree on the repo's default branch (`repo/main`), and with
no `worktrees:` set, new worktrees go beside it (`repo/feat-x`).

`clones:` is where `holt clone <url>` puts a repo: `~/...` or absolute, with
`{host}`, `{owner}` (GitLab subgroups included) and `{repo}` from the URL. It
has no default; `--path` overrides it.

```yaml
clones: ~/src/{repo}/checkouts/main   # pair with worktrees: ../{branch}
clones: ~/ghq/{host}/{owner}/{repo}   # ghq's layout
```

`holt migrate [dir]` moves an existing repo's main checkout to its `clones:`
path (from its origin; `--path` to pick one), runs `git worktree repair` so
its worktrees still find it, and points holt's instances at the new path. It
refuses while an instance there is up, and when the move would rename a
project that has instances (`project:` in `holt.yml` keeps the name). Workspace
files that name the old path are listed, not rewritten.

A project's default name is its main checkout's folder name, skipping up past
`main`, `master`, `checkouts` and `worktrees`: `pbx/checkouts/main` is project
`pbx`. `project:` in `holt.yml` sets it outright.

A YAML file in `~/.config/holt/services/` or `~/.config/holt/presets/` (same
format as `catalog/`, `name:` matching the file name) shadows the built-in of
that name or adds a new one, for every project on the machine. An executable
`holt-<name>` on PATH runs as `holt <name>` when no built-in has that name, with
the checkout's instance env and `HOLT_BIN` (secrets are not passed).

`--instance <name>` makes `up`, `down`, `destroy`, `status`, `env`, `exec` and
`open` act on any instance. All but `up` and `exec`, which read the checkout's
config, also work on one whose checkout was deleted.

`holt up` writes each instance's env to `.holt/instances/<instance>.env` in
every checkout it runs from, and points `.holt/env` at one of them: a
worktree's at its branch's instance, a main checkout's at the main instance,
else at the first. `holt focus` lists a checkout's instances, and
`holt focus <instance>` points `.holt/env` at another. Commands in a
checkout act on, in order: `--instance`; the focused instance; the only one
that runs from it; the main one; else they list the candidates and stop.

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

The router also serves HTTPS on 443 (else 8443 or 9443) with certificates from
its own local CA, issued on demand for `*.localhost` names and loopback clients
only; the app sees `X-Forwarded-Proto: https`. `holt open --https` opens it.
Browsers trust it after `holt router trust` (once; asks for an administrator's
password). Tools that skip the keychain take the root from
`$HOLT_STATE_DIR/router/data/pki/authorities/local/root.crt`
(`NODE_EXTRA_CA_CERTS`, `curl --cacert`). `holt doctor` checks both.

State lives in `~/.local/state/holt` (`$HOLT_STATE_DIR` overrides it).

`HOLT_ROUTER=off` turns routing off: holt starts no router and adds no routes,
`HOLT_HOST` is `localhost`, and `holt open` opens `http://localhost:<port>`.

### Named setups

`HOLT_SETUP=<name>` (or `--setup <name>`) runs a second holt beside your usual
one, for tests, a dev build of holt, CI or agents: its own state
(`~/.local/state/holt-<name>`) and config (`~/.config/holt-<name>`), Docker
projects named `holt_<name>_<instance>`, and env files in a checkout's
`.holt-<name>/`, so shells there still load your `.holt/env`. A setup starts
no router, since yours holds port 80 and localhost:2019; `HOLT_ROUTER=on`
routes it when no other router runs. `HOLT_STATE_DIR` and `HOLT_CONFIG_DIR`
still override its dirs. Names are lowercase letters, digits and `-`.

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
    in: api                  # default: the member whose checkout first brought the instance up
    run: ./bin/load-fixtures
    once: true               # or done_when: <shell test>, or after: <dataset>
```

A member may carry what its repo's `holt.yml` would, so the repo needs none:

```yaml
members:
  app:
    path: ~/src/app
    preset: none             # no detected preset: no services, hooks or process of its
    processes:               # as holt.yml's; holt start runs them in the checkout
      web: bin/serve -p $PORT
      worker: bin/work
    scripts:                 # holt script login admin runs it in the checkout, with that argument
      login: ./tools/login   # ./: a file beside this workspace file; else a command
    link_files: [config/master.key]   # linked from the main checkout into each worktree
```

These go over the repo's own `holt.yml` where both speak, and `link_files`
are added to its. A scenario component takes the same four. From a git
source, each process, script and `env:` entry is a grant: `holt approve` shows
the command or value, and pins the folder of a `./` script.

An instance is the workspace's, not a checkout's: `holt up` in any member's
checkout brings up the same instance, built from every member's `holt.yml`.
Its project is the workspace's name (`DATABASE_URL` ends
`<workspace>_development` for every member), its services are every
member's plus the workspace's (members asking for different versions of one
must have it set in the workspace), and each member keeps its own preset,
hooks, `link_files` and `env:`.

Each member is bound to the checkout it runs from. A new instance binds the
member `holt up` runs in to its checkout and the others to a worktree on the
same branch, else to their main checkout. A member bound to its main checkout
moves to a worktree of its own on the branch as soon as `holt up` (or
`holt wt new`) runs there, so the repos of a feature branch can be branched
in any order. `holt bind web=../shop-web-spike` runs a member from any
checkout of its repo and pins it there; holt never moves a pinned member.

Hooks run per member, in that member's checkout with its env: `after_create`
once per member and checkout, so a member that moves to a worktree is set up
there; `before_up`, `after_up` and the stop hooks every time. Hooks in a
borrowed main checkout serve the branch's instance too, so keep them
idempotent. Only host members get `.holt/env`.

```sh
holt up --label demo        # a second instance of this branch: shop-demo, web.demo.shop.localhost
holt up --instance shop-demo  # bring a recorded instance up from anywhere
holt start --all            # every process of every host member at once, output prefixed; --all web: only web
holt up --start             # holt up, then holt start --all web
holt up --only a,b          # a scenario's components a and b, in place of its start: auto ones
holt bind web=<path>        # run a member from another checkout of its repo
```

`holt env|exec|start --member api` act on another member of the instance;
`holt ws ls` lists workspaces, instances and URLs. Every member's checkout
finds the instance and acts as that member.
`holt up <name>` picks a workspace or scenario when a repo is in several, for
that run; `workspace: <name>` in `holt.local.yml` picks it for the checkout,
and `workspace: none` opts out. The checkout's later commands act on the
instance `holt up` last brought up there (`holt focus` changes it), a plain
`holt up` included. `holt dataset --workspace <name> ...` names one before
any instance of it exists; `--instance` names one after.

Workspace files can live in a team repo: list its folder in
`~/.config/holt/config.yml` and member paths may be relative to the file.
A file of the same name in `~/.config/holt/workspaces` overrides a shared
one. `holt ws check` reports files that do not load, members that are no
checkout, missing compose build folders and templates naming missing members.

```yaml
workspace_dirs: [~/src/team-config/holt]
```

Or name the team repo by its git URL, and holt keeps its own clone under
its state dir, using your git credentials:

```yaml
workspace_dirs:
  - git: git@github.com:example/holt-workspaces.git
    ref: main            # branch, tag or commit; default the remote's HEAD
repos:                   # this machine's checkouts of repos.yml entries
  web: { path: ~/work/web }
```

`holt ws pull` fetches it; `holt up` never reaches the network and reads the
last fetch. A source never fetched is skipped with a warning naming that
command, so repos of no workspace still come up.
`holt ws ls` and `holt ws check` show each source's ref, commit and fetch
time. The clone is read-only: a pull and `holt up` refuse local edits in it,
and a local file of the same name wins over a remote one. One URL at two refs
gets a clone each. Members of a remote file name
a `repos.yml` entry with `repo: web` (or an absolute or `~` path); a relative
path would land in holt's clone and is refused. `holt ws check` gives the
clone command for a member whose checkout is missing. Each bootstrap command
and dataset, with the member it runs in and the secret a dataset is decrypted
with, each member's `env:` entry (a variable such as `BASH_ENV` can run a
command), and each compose file's folder, by git tree, is a grant: a pull that
changes one asks `holt approve` again, and the prompt gives the `git diff`
since the commit a person last approved. A pull that changes none asks nothing.
holt never writes into its clone: `holt secret set`, `secret rekey`,
`dataset keygen` and `dataset rotate` refuse a team store there, since the
change must reach the team as a commit anyway. Make it in your own checkout
of the repo, named under `workspace_dirs` as a local folder (its files win),
then push and `holt ws pull`. A `keep:` copy in such a store is skipped, with
a warning, and the value fetched on every use.

A workspace file can bring the compose files itself, so a member's repo
holds no infrastructure: `compose_files:` are relative to the workspace file,
and holt sets `HOLT_CHECKOUT_<MEMBER>` (the name in upper case, `-` as `_`)
to the checkout each member runs from in that instance, a worktree's for a
worktree's instance, and `HOLT_WORKSPACE_DIR` to the workspace file's folder.
`web_port:` on a member points its route and `PORT` at a compose port, as in
its `holt.yml`, and wins over it. `web_subdomains: true`, there or in its
`holt.yml`, routes every `<label>.<member>.<name>.localhost` to it too.

```yaml
# ~/src/team-config/holt/shop.yml
name: shop
members:
  web: { path: ~/src/shop, web_port: app }
compose_files: [shop/compose.yml]
```

```yaml
# ~/src/team-config/holt/shop/compose.yml
services:
  app:
    build:
      context: ${HOLT_CHECKOUT_WEB}
      dockerfile: ${HOLT_WORKSPACE_DIR}/shop/Dockerfile
    ports: ["80:80"]
    volumes: ["${HOLT_CHECKOUT_WEB}:/app", "./app.ini:/etc/app.ini:ro"]
```

Each member's `compose_files` and the workspace's are loaded on their own, so
relative paths resolve from each set's own first file; a service belongs to one
set. A compose file that reads `HOLT_CHECKOUT_` of no member is refused.
A scenario file brings them per component (see Scenarios).

`compose_profiles: [mock]` in a workspace file turns profiles of those files
on, as in a `holt.yml`. `holt use real` runs one instance with other profiles
in their place and brings it up again: the mock stops, the real service
starts, and data stays. The choice lasts until `holt use` picks others or
`holt use --default` returns to the file's; `holt use` alone prints it. A
template reads which are on, so a member's env follows the switch:

```yaml
members:
  web:
    env:
      BILLING_URL: '{{ if index .Profiles "real" }}http://{{ .Services.billing.URL }}{{ else }}http://{{ .Services.mock.URL }}{{ end }}'
compose_files: [shop/compose.yml]   # mock in profile mock, billing in profile real
compose_profiles: [mock]
```

`include: [base.yml]` builds a workspace file on others of the same folder:
maps merge key by key, lists append after the included file's (a repeat is
dropped), and any other value is the including file's. So a second workspace
adds a member, an env entry or a compose file without restating the first:

```yaml
# shop-billing.yml
name: shop-billing
include: [shop.yml]
members:
  web: { env: { BILLING: "on" } }
  billing: { path: ~/src/billing }
```

An included file is a workspace file in its own right, and a scenario file
neither includes nor is included.

### Sharing servers: push and run

`holt push <image>` packs what `holt up` runs in a checkout: the services
and compose files of its `holt.yml`, or of its workspace file when the repo
holds none, and what its containers may reach. It builds the one compose
service that has `build:`, puts them in the image as a label, and pushes it
with your `docker login`. `holt run <image>` pulls it and brings an instance
up from the image alone, in any folder: no clone, no build. `run` is for
images, as `docker run` is; `holt start` runs a checkout's own processes.

```sh
holt push ghcr.io/acme/api:1.4    # in the api checkout, or in CI on merge
holt run ghcr.io/acme/api:1.4     # anywhere, by anyone who can pull it
holt down --instance api          # an instance like any other, named after the image
```

Who can pull the image can run the server; the registry's permissions are
the access control, and holt stores no token. `registry: ghcr.io/acme` in
`config.yml` goes before a name without a `/`, so `holt run api` is enough.
`holt push --platform linux/amd64,linux/arm64` builds for both, so an image
CI pushed is not emulated on a laptop. A Dockerfile with a `RUN` step then
needs an emulator where it builds: on GitHub, `docker/setup-qemu-action`
before the push.

A **stack** is an image that only lists servers. `holt run` starts each in
one instance, where a container reaches the others by service name, as in
any compose project:

```sh
holt push ghcr.io/acme/checkout:12 --stack ghcr.io/acme/web:3.2,ghcr.io/acme/api:1.4
holt run ghcr.io/acme/checkout:12
```

Two servers of a stack may not name a compose service the same. A server you
cannot pull is named with every other one before anything starts, so you ask
for all the access you lack at once.

`holt run` writes a workspace of its own for the image, which `holt ws ls`
lists, with a network policy: a container reaches the stack's other
containers and the hosts its recipe names, nothing else. Those hosts are what
the container could reach where it was pushed: its workspace's `network:`
egress, or any host when there is no policy. The first run asks you to
approve them in a terminal, and a later one only what is new; without a
terminal it is refused, as `holt approve` is.

As `docker run` does, `holt run` pulls only an image this machine lacks, and
the instance is pinned to the digest it had then. `holt pull <image>` fetches
the newest of it and of a stack's servers, and the next `holt run` moves the
instance; `holt run --pull always` does both, and `--pull never` stays off
the network.

An instance is named after the image, so a run of another tag updates it.
`holt run --name api-next ghcr.io/acme/api:1.5` runs a second copy beside it,
as `docker run --name` does: its own ports, data and pinned images, approved
on its own.

`holt edit <instance> <member>` runs one server from a checkout of its repo,
built from the checkout's own `holt.yml`, in the same instance with the same
data, while the others stay on their images. It clones the repo the image was
pushed from to `config.yml`'s `clones` layout when it is not there, or takes
`--path`. `holt run <image>` returns every member to its image. `holt search
[term]` lists a ghcr.io registry's images through `gh`.

Nothing of a recipe runs on the host. From `holt.yml` it keeps `project`,
`services` with their versions, `compose_files`, `compose_profiles`, `web_port`,
`web_subdomains`, `needs`, and the `provides` a compose service serves; hooks,
processes and the outputs they serve, `link_files`, `seed`, secrets, a preset,
and a service's `isolation` and `driver` are dropped, and no `env` is packed, as `holt.local.yml`'s may hold a secret. A `build:` may read holt's variables, such as
`HOLT_CHECKOUT_WEB`, since a recipe never builds. Its compose files may hold
services and option-less named volumes only, with a short list of service
keys: a bind mount, `privileged`, `env_file`, networks, or a `${VARIABLE}`
outside `build:` (which would read the env of whoever runs it) is refused,
at push and again at run. Keep a dev-only mount of the checkout in a compose
file that neither `holt.yml` nor the workspace file lists.

In CI, on GitHub:

```yaml
permissions: { contents: read, packages: write }
steps:
  - uses: actions/checkout@v4
  - run: echo "${{ secrets.GITHUB_TOKEN }}" | docker login ghcr.io -u "${{ github.actor }}" --password-stdin
  - run: holt push ghcr.io/${{ github.repository }}:${{ github.sha }}
```

### Scenarios

A scenario is a workspace built from parts that each repo describes for itself.
In a workspace file, you name whole repos and write their env by hand. In a
scenario, each repo's `holt.yml` says what it can run (components), what it
serves (`provides:`) and what it takes in (`needs:`). The scenario file only
chooses components and wires one's needs to another's outputs.

| | Workspace | Scenario |
|---|---|---|
| Runs | `members:`, whole repos, by `path:` or `repo:` | `components:`, by `from: <repo>[/<component>]` |
| Connects them with | templated `env:` (`{{ .Members.api.URL }}`) | `wire:` from `needs:` to `provides:` |
| Code per part | its checkout | its checkout, or a `ref:` or `image:` |
| Compose service names | shared by the instance | `<component>--<service>`, private to the component |
| Compose files | its own `compose_files:` may hold them | each component's `holt.yml`, or its `compose_files:` in the scenario file |
| Network | `network:` policy | the same, or `sealed`, `open`, `capture` |

Use a workspace when one team repo owns the setup and the app repos carry no holt
or Docker files. Use a scenario when each repo should describe itself and other
setups should reuse it.

Each repo declares its components in its `holt.yml`. Without `components:`, a
file is one component named after the repo:

```yaml
# ~/src/platform/holt.yml: two components
components:
  api:
    processes: { web: "bin/api --port $PORT" }   # offers http: its web process
  files:
    compose: [files/compose.yml]                 # relative to the repo
    provides:
      http: { service: www, port: 80 }           # a compose service's container port
```

```yaml
# ~/src/shop/holt.yml: one component, shop
compose_files: [compose.yml]
needs:
  API_URL: { kind: http }
  FILES_URL: { kind: http }
  METRICS_ADDR: { kind: tcp, optional: true }
```

A scenario file sits beside a `repos.yml` that names those repos. Its
`scenario:` must match the file's name:

```yaml
# ~/src/team-config/holt/market.yml
scenario: market
components:
  api:   { from: platform/api }
  files: { from: platform/files }
  shop:  { from: shop }
wire:
  shop.API_URL: api.http           # <component>.<NEED>: <component>.<output>
  shop.FILES_URL: files.http
network: sealed
```

```yaml
# ~/src/team-config/holt/repos.yml
platform: { url: git@github.com:example/platform.git }   # checked out at ~/src/platform
shop:     { url: git@github.com:example/shop.git, path: ~/work/shop }
```

holt reads scenario files from the same places as workspace files: the
`workspaces` folder of holt's config, and the folders or `{ git, ref }` sources
listed under `workspace_dirs` or `scenarios` in `config.yml`. `repos:` in
`config.yml` overrides where this machine checks a repo out, and `holt ws check`
gives the clone command for a missing one. `holt up` in a checkout of any
component's repo brings up the scenario, and binds and names the instance as it
does for a workspace.

**A repo with no `holt.yml`.** A component may take its compose files and
outputs from the scenario file instead, so its repo holds no holt or Docker
files and any ref of it runs:

```yaml
components:
  legacy:
    from: legacy
    ref: master
    compose_files: [legacy/compose.yml]          # relative to the scenario file
    provides: { http: { service: app, port: 80 } }
```

The files read `HOLT_CHECKOUT_<COMPONENT>` and `HOLT_WORKSPACE_DIR`, as a
workspace's do, and from a git source their folder is a grant by git tree in
the same way. A component whose `holt.yml` brings compose files too, or
provides an output of the same name, is refused.

**Provides.** Each `provides:` entry is an output, named by its key. It points
at a compose service's container port (`service:` and `port:`) or at a host
process (`process:`). A host process serves an output other than `web` on the
port in `PORT_<OUTPUT>`. An output's kind defaults to its name, and `kind:`
overrides it. A component that declares no outputs offers `http`: its `web`
process, or its compose app.

**Needs and wires.** A need is an env var the component reads. Its value is the
provider's address: `<kind>://<host>:<port>`, or `<host>:<port>` for kind `tcp`.
Host processes get a `127.0.0.1` port. Containers get the provider's service name,
or, when the provider is a host process, `host.docker.internal` (a relay
container when sealed). `holt up` refuses a need that isn't wired unless it is
`optional: true`. It also refuses a wire whose output kind isn't the need's
`kind:`, and a need wired twice. When a component declares `needs:`, a wire must
name one of them.

**Bindings.** A component runs from a checkout of its repo, as a workspace
member does: the one `holt up` ran in, else a worktree on the same branch, else
the main checkout. `ref:` runs it from a git ref (a branch, tag or commit)
instead, in a worktree that holt keeps under its state dir. Each `holt up`
fetches the ref from origin, which never prompts and gives up after a minute,
and moves the worktree to it. The repo's own ref wins when it is ahead of
origin's. When the fetch fails, as offline, holt warns and keeps the commit the
worktree already has. A worktree with local changes, or with commits no branch
holds, also stays where it is, with a warning, until you commit or discard them. `image:` runs a prebuilt image in place of the one
compose service that builds, and the component's definition is still read
from its main checkout. A component has one or the other. `holt bind` clears
either one and pins the component to the checkout you name. It removes holt's
ref worktree, unless it has local changes, ignored files other than holt's
`.holt` and build output, or commits on no branch. holt leaves such a worktree
in place and stops using it until you remove it.

```yaml
components:
  api:   { from: platform/api, ref: v2.3.0 }
  files: { from: platform/files, image: ghcr.io/example/files:1.4 }
```

**Isolation.** Each component's compose services are named
`<component>--<service>`, so two components can each have a `db`. Inside a
component, they still reach each other by their own names. With a `network:`
set, a container reaches its own component's containers, the scenario's catalog
`services:`, and the components it is wired to, and nothing else. The wires are
its links, so a scenario takes no `network.links`. `sealed` denies egress for
every container. `open` allows all of it, and `capture` records what apps call
(see Capture below). The full form sets egress per component:
`network: { default: { egress: deny }, egress: { api: open } }`. Egress is
enforced for containers. For host processes, it is advisory.

**Starting some components.** A component with `start: manual` is off until
asked for. `holt up` starts the others; `holt up --only <a>,<b>` starts the
ones named in their place. Neither stops a component already running, so a
later plain `holt up` keeps one started by name. `holt down` stops them all,
and `holt down --only <a>` stops one and leaves the rest running.

```yaml
components:
  shop:    { from: shop }
  staging: { from: shop, compose_files: [staging/compose.yml], start: manual }
```

```sh
holt up                     # shop
holt up --only staging      # staging too; shop keeps running
holt down --only staging    # shop alone again
holt down && holt up --only staging   # staging alone
```

A component that is off has no containers, ports or route, and `holt status`
lists it as `off`. Its datasets and bootstrap steps (`in:` it, a dataset's
`service:` of it, or `after:` such a dataset) are skipped, so their secrets are
never read, and its egress and intercepts are left out. A component that is on
and wired to one that is off is refused, naming both, unless the need is
`optional: true`.

**Data.** `data: { class: production }` marks a scenario that runs on production
data. holt then refuses `capture` with `forward:`, which would carry that data to
the real host.

A scenario also takes `services:`, `bootstrap:`, `datasets:`, `secrets:` and
`uses:`, as a workspace does (a dataset's `in:` names a component, and its
`service:` a compose service as `<component>--<service>`), and the same approval rules apply. From a git source, a change to
a component's `ref:` or `image:` asks for `holt approve` again, and `holt up`
asks before it checks the new ref out.

### Network policy

A `network:` section turns on policy for the workspace's containers. Each
then sits on internal networks only, and the host reaches it through a small
gateway published on `127.0.0.1` that forwards every port the container
publishes (TCP or UDP, catalog extra ports such as mailpit's inbox too), so
ports and hostnames stay the same.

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
  (`HTTP(S)_PROXY` set) that reaches the listed domains only: HTTPS
  (CONNECT) on port 443, and plain HTTP on any port of a listed domain. Each proxy logs every request, allowed, refused or failed:
  `holt egress log [-n N] [--json] [--container C] [--refused] [--all]`
  shows them, and `holt status` counts them per container since the last `up`.
- `links` pairs containers that may talk; the rest cannot resolve each other.
  A link is two-way.
- Host members cannot be enforced: `allow` gives them a proxy and
  `HTTP(S)_PROXY`, which a program may ignore. `holt status` marks each rule
  enforced or advisory.
- Under policy, containers cannot reach host members (`host.docker.internal`).
- A policy takes one Docker network per container and a few more. Each gets
  a /27 of a /22 that is the instance's own, out of 10.128.0.0/9, so the
  count is not held to Docker's own address pools (about 31 networks on a
  default install). An instance from before this stops its containers once on
  its next `holt up`, to move its networks; its data stays.

#### Intercept: a real hostname answered by a mock

```yaml
network:
  default: { egress: deny }
  intercept:
    api.payments.example: payments-mock:8080              # https://api.payments.example -> http://payments-mock:8080
    api.tax.example: { to: tax-mock:8080, http: true }    # plain http on port 80 too
  ca_bundle: { legacy-java: false }                      # keep this container's own trust store
```

Inside the instance each host resolves to one TLS front end (Caddy), which
holds a certificate for exactly that name, and forwards with the original
`Host` and `X-Forwarded-*`. The name resolves only on the target's networks:
the mesh, or with `links`, the networks of containers linked to the target.
The certificate is signed on the host by the instance's own intercept CA,
valid 30 days and renewed by `holt up`, which only the instance's containers
trust: never your machine or its browsers, so a certificate for a real API's
name works nowhere else. That CA's key never enters a container. Each
intercepted host is still a grant, and a new one asks `holt approve`, since
it redirects a real name. Every container gets a CA bundle
(the public roots plus the instance's CAs) mounted over `/etc/ssl/certs/ca-certificates.crt`
and `/etc/ssl/cert.pem`, and `SSL_CERT_FILE`, `CURL_CA_BUNDLE`,
`REQUESTS_CA_BUNDLE` and `NODE_EXTRA_CA_CERTS` unless set. Java keystores
and apps that pin certificates need their own setup. A host both intercepted
and in an `allow:` list of a container that reaches its target is refused.
Requests through the front end show in `holt egress log` as `intercepted`.

#### Capture: find the hosts an app calls

`holt up --capture` (one run), `network: { capture: refuse }` in a
workspace, or `network: capture` in a scenario. Every container's egress
becomes deny, and each container's DNS falls through to a capture container:
names the instance answers itself (containers, aliases, intercepted hosts)
resolve as before; every other name resolves to capture, which logs the
lookup and what connects next (HTTP and HTTPS through mitmproxy, any other
TCP port through a catch-all) and refuses it.

```yaml
network:
  capture: refuse                    # or forward (needs holt approve), or { forward: [registry.example.org] }
```

```sh
holt capture report     # host, ports, containers, counts, first/last seen, sample requests
holt capture suggest    # a network section to edit, not to apply blindly
holt capture reset      # delete capture's CA, log and saved flows
```

Capture's CA is its own: self-signed per instance, valid 30 days, its key
mounted only into the capture container, in the containers' bundle only while
capture is on, never in the host's trust store; `holt status` shows when it
is active. Without it (or with `ca_bundle: false`) a container's TLS fails,
but the hostname is logged first. `forward` sends real requests (charges,
emails, webhooks), so it needs `holt approve` and is refused under
`data: { class: production }`. Only what runs during the capture is seen;
addresses hard-coded as IPs skip DNS and are not caught. Capture replaces a
service's own `dns:` setting. A connection on a port other than 80 and 443
carries no hostname, so capture names it by the container's lookups in the
last 10 minutes: with several, the latest is logged as a guess and the
connection is never forwarded; with none, it shows as `(unknown)`.

### Snapshots

Restoring a big dump takes minutes; do it once, in the main checkout, and let
every other instance start from a copy.

```sh
holt snapshot shop             # copy the main instance's service data (services stop meanwhile)
holt snapshot shop --refresh   # replace it, e.g. after loading a new dump
holt snapshot ls
holt snapshot rm shop          # instances made from it keep their data
holt snapshot shop seeded      # a named one, beside the default
holt up --from seeded          # a new instance starts from it instead
holt snapshot rm shop seeded
```

An instance's first `holt up` fills its volumes from the default snapshot of its
workspace (or project), or from a named one with `--from`, before its services start, for each service whose
version matches; others start empty, with a warning. Bootstrap steps marked
`once` that had run when the snapshot was taken count as done, so only the
rest run, such as a `done_when` migration step. `holt du` lists snapshots, and
`holt prune` deletes one once no instance of its workspace is left.
Compose copies volumes in full, so each copy costs the snapshot's size on disk.

Named volumes of `compose_files` go in too, external ones excepted, but only
once a person approves `snapshot volume <key>` for each: such a volume may hold
anything, a production dump with personal data included, and a snapshot puts a
copy of it in every new worktree. `holt snapshot` asks in a terminal, `holt
approve` approves them ahead, and without a terminal it is refused. `holt up`
neither asks for these grants nor drops them once approved. Catalog services'
volumes need no approval.

### Shared Postgres

```yaml
services:
  postgres: { isolation: shared }   # default: dedicated
```

Every instance of the workspace (or project) then uses one Postgres server
per version, `<workspace>--postgres-<version>`, each with databases of its
own named from `$HOLT_DATABASE` (`shop`, `shop_feat_x`; `DATABASE_URL` uses it).
The app must name its databases from it, for example in `database.yml`:
`database: <%= ENV.fetch("HOLT_DATABASE") %>_development`; with fixed names,
every worktree would share one database. A snapshot is then a set of template
databases on the server, and a new instance's databases are
`CREATE DATABASE ... TEMPLATE` copies: seconds, and no volume copy.
`seed: { strategy: clone }` copies the same way. `holt destroy` drops the
instance's databases; `holt prune` removes the server once no instance uses
it. Only Postgres can be shared, and not under a network policy yet.

### Native services, no Docker

```yaml
services:
  postgres: { driver: native }   # default: compose
  redis: { driver: native }
```

A native service runs as a host process from the mise-installed tool
(`mise install postgres@16 redis@7`; `holt doctor` names what is missing),
bound to 127.0.0.1 on its allocated port. Its data, pidfile and log live in
the instance's state dir; Postgres is initialized once with trust auth.
`holt up` starts only what is not running, `holt down` stops the processes and
keeps the data, `holt destroy` deletes it. Snapshots copy the data dir as
APFS clones on macOS (`cp -c`) or reflinks on Linux (`cp --reflink=auto`), so restores take a second
and share blocks until written. An instance whose services are all native
runs with Docker stopped. Services can mix drivers; `holt logs` then needs
services of one kind. Not combinable with `isolation: shared`, a network
policy, or seed strategy `clone`, and `holt top`/`du` measure containers only.
mise builds Postgres from source; on macOS without pkg-config, pass ICU:
`ICU_CFLAGS=-I$(brew --prefix icu4c)/include ICU_LIBS="-L$(brew --prefix icu4c)/lib -licui18n -licuuc -licudata" mise install postgres@16`.

## Compose files a repo already has

```yaml
# holt.yml
compose_files: [docker/compose.dev.yml]
compose_profiles: [debug]   # optional: as docker compose --profile
web_port: gateway            # optional: the port key that serves this checkout's web
web_subdomains: true         # optional: <label>.<host> goes to the web too
```

Their services run in the instance's compose project beside the catalog's:
each published port moves to an allocated port on 127.0.0.1 (the service's
name is the port key, `<service>-<port>` for further ones), `container_name`
is dropped, and named volumes and networks belong to the instance, even where
the file fixes a `name:` or marks a network `external`, so worktrees never
share one. Services in a profile run only when `compose_profiles` turns the
profile on; services in none always run. In a workspace, each
member's `holt.yml` brings its own; templates reach them as
`.Services.<name>`, and the network policy covers them like any container.
holt reads the files with
`docker compose config`, so `.env` interpolation and relative paths work.
Their named volumes go into snapshots once a person approves (see Snapshots).
A service's `develop:` section stays as written: `holt watch [service...]`
runs `docker compose watch` on the instance, in the foreground, so files sync
into a container, or it rebuilds, as its checkout changes.
A service that builds gets an image named for the instance
(`holt-<instance>-<service>`) in place of a fixed `image:`, so instances never
build over one tag, and `holt destroy` removes it; a service that only runs
that fixed image runs the builder's. holt warns when a bind mount's source is
missing, as a folder git ignores is in a new worktree: Docker would create it
empty.
`web_port` points the checkout's route and `web` port at a compose port, for
a repo whose app runs in its own compose files; it cannot sit beside
`processes`, which would get the same port. A service may be named `web` as
long as it publishes nothing.
`web_subdomains: true` routes every `<label>.<host>` to the checkout's web as
well as `<host>`, for an app that picks a tenant or page from the first host
label. One label only, and a host another instance has, such as a worktree's
`<branch>.<project>.localhost`, stays that instance's.
`routes: { mailpit: 8025 }` gives a compose or catalog service that serves
HTTP on that container port its own hostname, `mailpit.<host>`, and puts it in
the env as `HOLT_ROUTE_MAILPIT` while routing is on.

## Secrets

`secrets:` in a workspace file or `holt.yml` names where each secret comes
from, and optionally an age store that keeps a copy. It never holds a value;
only `holt.local.yml` may, as a local override. The first time holt reads a
`holt.local.yml`, it adds the file to the repo's `.git/info/exclude` (shared by
every worktree, never committed) unless git already ignores it, so a value put
there is not committed by accident. A file git already tracks stays tracked,
and holt warns about it: `git rm --cached holt.local.yml`, commit, and rotate
any secret it held.

```yaml
secrets:
  recipients: [age1...]                          # who team files are encrypted to
  backends:
    gcp:  { type: gcp, project: my-dev-project } # gcloud, with your own login
    team: { type: age, file: shop.secrets.age }  # in git, encrypted to recipients
  values:
    API_TOKEN:     { from: gcp:dev-api-token, keep: age, max_age: 7d }  # age alone: your personal store
    SMTP_PASSWORD: { from: team }
    METRICS_KEY:   { from: "file:~/.config/acme/metrics_key" }
    PROD_DB:       { from: "1password:op://Ops/db/password", class: production }  # never kept
    PARTNER_API_KEY:   # minted per instance, revoked on holt destroy
      mint: bin/create-test-account                # your script; stdout is the value
      revoke: bin/delete-test-account "$PARTNER_API_KEY"
```

A minted secret's command runs, in the checkout and with the instance's env,
the first time the instance needs the value; the value stays in your personal
store under the instance until `holt destroy` runs `revoke` with it in the
secret's own variable. A failed revoke stops the destroy, so a rerun retries.

Backends: `age`, `gcp`, `1password` (`op`), `keychain` (`service/account`),
`file`, and any `holt-secret-<type>` plugin on PATH, which answers one JSON
request (`{"op":"get"|"latest","ref":…,"backend":{…}}`) with
`{"value":"<base64>","version":{"id":…}}`.

A secret resolves from, in order: a literal in `holt.local.yml`; the kept copy,
if younger than `max_age` or still the source's latest version; the source,
whose value is then kept with its provenance; a stale copy, with a warning,
when the source is unreachable. Values reach `holt exec`, `holt start`, hooks and
bootstrap steps, resolved only when one runs, and never `.holt/env`; containers get them as files.

```sh
holt secret keygen                           # your age key (~/.config/holt/age.txt), or the one you have
holt secret ls                               # source, store, version, freshness; never values
holt secret pull [NAME...]                   # fetch into the stores now
holt secret set SMTP_PASSWORD --to team      # hidden prompt, or stdin
holt secret import API_TOKEN --from gcp:dev-api-token --to team
holt secret rekey team                       # after recipients change; rotate what a removed key read
```

holt finds your age key as mise does: `$HOLT_AGE_KEY`, `~/.config/holt/age.txt`,
`$MISE_AGE_KEY`, `~/.config/mise/age.txt`, then `~/.ssh/id_ed25519` (without
a passphrase). A plugin key, such as `age-plugin-se`'s, works; with access
control it prompts once per holt command.

### Secrets in containers

A container of a workspace member's `compose:` app, or of a scenario
component's compose files, gets the secrets of its own repo's `holt.yml` and
`holt.local.yml` and of the workspace or scenario file, never another
member's. Each is a read-only file at `/run/holt/secrets/<NAME>`, named in
`<NAME>_FILE` (the convention images such as postgres's read). A
`<NAME>_FILE` the compose file sets itself wins. holt resolves them on
`holt up`, each logged with the containers it goes to, and writes them under
the instance's state dir (`instances/<instance>/secrets`, mode 0700, the files
0644 so a container user of any uid can read its own); `compose.yml` names
only the path, so a value is in neither it nor `docker inspect`. `holt down`
and `holt destroy` delete the files. Each secret delivered to each container
is a grant, `secret NAME to <container>`, so a new container that would read
one makes `holt up` ask for `holt approve`. A minted secret is minted on that
`holt up`, and still revoked on `holt destroy`. Catalog services and
`compose_files` services get no secrets. A secret a dataset decrypts with
(its `key:`) is holt's alone: no container gets it, nor any process's env.

```yaml
# holt.yml of a scenario component, or of a member with compose:
secrets_env: true   # also as env vars, for an app that reads env only
```

With `secrets_env`, holt runs its own binary, mounted read-only at
`/run/holt/holt`, as the container's entrypoint: `holt __env-exec` sets each
file as an env var of its name, over one the container already has, and
execs the entrypoint and command the container would have run, from the
compose file or else the image (`holt up` builds or pulls it first to read
them). The values are in that process's env, not in the container's config.
A value changed since the container started reaches its file at once, its
env at the next start. This needs holt's binary to run in the container: a
statically linked Linux build (releases are; build your own with
`CGO_ENABLED=0`) on a Linux host, and an image of the same architecture. On
macOS, or for an image of another platform, `holt up` fails before it starts
anything, rather than run an app that reads env only without its secrets:
drop `secrets_env` and have the app read `$<NAME>_FILE`. `secrets_env` where
holt runs no such container, as in a checkout outside a workspace, is refused.

A workspace instance resolves each secret name once, for every member, so
the workspace file and its members may each define a name only alike: two
different definitions of one name (a different source, or a literal in one
member's `holt.local.yml`) make `holt up` refuse, naming both. Each member's
secrets read through its own backends, then the workspace file's, so two
repos may each have a `team` backend of their own file: `from: team` in each
is two definitions, refused if both name one secret. `holt secret rekey team`,
and `holt secret set` or `dataset keygen` of a name no config defines yet,
use the `team` of the member whose checkout you run them in (`--member`
names another), else the workspace file's; with neither, several members'
different `team` backends are refused rather than one picked. Define a secret
every member shares once, in the workspace file, and give members' own
secrets names of their own. A member may still supply a `uses:` credential
nobody bound.

### Datasets

A workspace's `datasets:` are files a new instance starts from, such as a
client's database dump. `holt up` fetches each one (`gs://` with your gcloud
login, `http(s)://`, or a path relative to the workspace file), checks its
`sha256`, and pipes it into `run` before bootstrap, datasets in name order: in a member's checkout, or
with `service:` inside that service's container. An encrypted one is decrypted on
the way, with the age key in the secret `key` names; the plaintext is never
written to disk by holt.

```yaml
secrets:
  recipients: [age1...mitch, age1...dana]
  backends:
    team: { type: age, file: shop.secrets.age }
  values:
    DATA_KEY: { from: team }
datasets:
  db:
    url: gs://dev-assets/shop/staging-2026-12.sql.gz.age
    sha256: 61042a3f01b015c050e1969ce942c52e25d199b3b0cde82158b4ef38b7785b53
    key: DATA_KEY                     # omit for a file that is not encrypted
    service: database                 # or in: <member>; default the anchor member
    run: gunzip | mariadb -uroot -proot shop
```

The file is encrypted once, to the dataset key, so who can read it is who can
read the secret: adding a reader is `holt secret rekey`, not a new upload.
Removing one stops them reading the next key, not a key or file they already
have, so rotate it:

```sh
holt dataset keygen DATA_KEY --to team        # a new dataset key, kept in the team file
holt dataset encrypt dump.sql.gz --key DATA_KEY  # writes dump.sql.gz.age, prints its sha256
mysqldump ... | gzip | holt dataset encrypt - --key DATA_KEY -o dump.sql.gz.age  # from stdin: never in clear on disk
holt dataset rotate DATA_KEY --dir out        # a new key; every dataset with key: DATA_KEY again
```

`rotate` puts a new key in the secret's age store, encrypted to its current
recipients, and writes each dataset that uses the key into `--dir`, decrypted
and encrypted again without being written in clear, named with the first 12
digits of its new sha256. It prints each new `url` and `sha256`, and the `gcloud storage cp`
for a `gs://` one. Upload the files, put those values in `datasets:` and
commit them with the store together: until then a new instance cannot open
the old files. Each instance loads a rotated file again, since its sha256 is
new.

A download is kept in holt's state dir under its sha256, so each file is
fetched once per machine; `holt prune` removes those no workspace file names.
A load that fails is not recorded, so the next `holt up` runs it again: make
`run` start clean, such as dropping the database first. A dataset loads once per instance and file: a new
`sha256` loads again, and a snapshot taken after the load carries it, so
instances made from the snapshot skip it. `run` gets the instance's env, not
its secrets. In a remote workspace file, a dataset's `url`, `run`, `service` and
`done_when` are grants, as a bootstrap step's `run` and `done_when` are.

A snapshot holds volumes only, so a dataset written into a checkout, such as
code unpacked into a folder git ignores, is recorded as loaded in a worktree
made from the snapshot that does not have its files. `done_when: <shell test>`
on the dataset, run in its member's checkout, loads it again when the test
fails. It only adds loads: a dataset not yet loaded, or with a new `sha256`,
loads whatever the test says.

```yaml
datasets:
  code:
    url: gs://dev-assets/shop/code.zip.age
    sha256: 54a51b43a606cc88feb308280175b0c7d81e001c14d40de4d10031dec71c644f
    key: DATA_KEY
    run: mkdir -p app && bsdtar -xf - -C app
    done_when: test -f app/composer.json
```

A bootstrap step with `after: <dataset>` runs once per file of that dataset,
and again whenever that dataset loads, so a new or reloaded dump is sanitized again:

```yaml
bootstrap:
  - name: sanitize
    after: db                         # implies once; recorded under db's sha256
    run: ./bin/sanitize
```

### Approval and the audit log

What a config grants (container egress, links between containers, each
secret's source and each container a secret goes to; no `network:` section
counts as `egress * open`) is approved
per workspace or project. Narrowing passes silently; widening makes `holt up`,
`exec`, `start` and hooks refuse until a
person runs `holt approve` in a terminal, or answers holt's prompt in one. A
`before_down` hook is skipped with a warning instead, so services still stop. Agents and CI have no terminal. This guards
against unreviewed widening, not a determined process: an agent runs as the
same user and can fake a terminal (`script`) or edit the approval file.

Every secret holt resolves is logged to `~/.local/state/holt/audit.jsonl`
(rolls over past 10 MB): time, instance, secret, source, how it was served,
what asked (`exec <cmd>`, `start <process>`, a hook or step, `container <names>`) and the pid; never
the value. `holt secret log [-n N] [--json]` shows the latest.

Two more sources: `command:<shell>` takes a command's output, such as a vendor
CLI's "print the key", and `looks_like: '^test_'` on any secret refuses a
value that does not match.

### Integrations

A team describes the outside services its apps call, one file each in
`integrations/` beside the workspace files of any source, or in
`~/.config/holt/integrations/`. A file holds environments and where a
developer's own credential may be; never a value.

```yaml
# integrations/billing.yml
name: billing
envs:
  mock:
    intercept: { api.billing.example: billing-mock:8080 }
  sandbox:
    url: https://api.sandbox.billing.example   # set as BILLING_URL
    egress: [api.sandbox.billing.example]
    credentials:
      BILLING_API_KEY:
        looks_like: '^test_'
        find:                                  # tried in order
          - 1password: { tag: "holt:billing-sandbox" }
          - gcp: { label: "holt-service=billing-sandbox" }
          - keychain: { service: billing-sandbox }
          - command: billing-cli config get test_key
        mint: bin/billing-sandbox-key          # else a value per instance; revoke: optional
  production:
    class: production                          # never used by a local instance
```

`holt integrations discover [integration...]` runs only those lookups, tried
in order until one gives a value that matches `looks_like`, and reports where
each credential is, never the value. `command` lookups run only once you say
yes (or pass `--commands`): a team repo's file would otherwise run its shell
here. Confirming writes references to `~/.config/holt/bindings.yml`, on this
machine alone; `holt integrations ls` shows what is bound. A workspace or
scenario picks an environment per integration:

```yaml
uses:
  billing: sandbox     # mock: the network follows
```

holt then sets `BILLING_URL` on every member, adds each credential as a
secret from your binding (or minted; the workspace's own `secrets:` entry
wins), puts the environment's `egress` hosts in each member's allow list
under a network policy, or its `intercept` in the network for a mock. A
credential nobody bound refuses `holt up` with the command to run, and a new
binding is a new secret source, so `holt approve` asks. `holt capture report`
names the integration each host belongs to, and which hosts none has. Discovery finds only what a convention makes findable: agree a tag or
label such as `holt:<service>-<env>`. Credentials reach `exec`, `start` and
hooks, and containers as files (see Secrets in containers).

## Tests

`go test ./...` runs the unit tests, with fake drivers and no Docker.

`go test -tags e2e ./e2e/` builds holt and runs it against real Docker in
throwaway git repos, each test with its own `HOLT_STATE_DIR` and
`HOLT_CONFIG_DIR`: separate data per worktree, down and up keep data, destroy
and prune, snapshots, `compose_files` volumes, native services with Docker
unreachable (skipped without mise's postgres@16 and redis@7), shared Postgres,
and router ownership. Each test ends by destroying, pruning, and failing on
any container or volume left with its state label. About a minute. The router
test starts a real Caddy (from PATH or mise) and checks that a holt with
another state dir leaves it alone; it skips when a router already answers on
localhost:2019.

A router is marked with the state dir that started it, and holt only routes
into, rebuilds or stops a router its own state dir owns; the admin address,
localhost:2019, is the same for all of them. A router started before that mark
is treated as the default state dir's.

## Releasing

`just release` tags the next version from the conventional commits since the
last tag (`feat` minor, `fix` patch; a breaking change is minor before 1.0)
and pushes it; `release.yml` publishes. It refuses off a clean, pushed `main`,
before CI passed on it, or with only `docs`/`ci`/`test`/`chore`/`build`/`style`/`refactor` commits.
`just release patch|minor|major` forces the bump. Needs `git-cliff`.

## License

MIT. See [LICENSE](LICENSE).
