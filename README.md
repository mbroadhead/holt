# holt

Isolated dev infrastructure for every checkout, main or worktree: `holt up` starts
that checkout's own services on allocated ports and writes `.holt/env`.

```sh
go build -o ~/bin/holt ./cmd/holt
cat > holt.yml <<'YML'
services:
  postgres: { version: "16" }
  redis: {}
YML
holt up          # adopt, allocate ports, start, wait for health, write .holt/env
holt status      # this instance
holt ls          # every instance on the machine
holt env         # --format sh|dotenv|json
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
