# holt

Isolated dev infrastructure for every checkout, main or worktree: `holt up` starts
that checkout's own services on allocated ports and writes `.holt/env`.

A Rails app needs no `holt.yml`: the `rails` preset is detected from the Gemfile,
brings postgres and redis, runs `bin/rails db:prepare` on the first `up`, and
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
YML
holt up          # adopt, allocate ports, start, wait for health, write .holt/env
holt status      # this instance
holt ls          # every instance on the machine
holt env         # --format sh|dotenv|json
holt run         # the preset's web process on $PORT
holt exec -- sh -c 'bin/rails server -p $PORT'
holt down        # stop, keep data
holt destroy     # stop, delete data, release ports
```

Load the env into every shell in the checkout with `mise.toml`:

```toml
[env]
_.file = ".holt/env"
```

State lives in `~/.local/state/holt` (`$HOLT_STATE_DIR` overrides it).
