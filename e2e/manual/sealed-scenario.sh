#!/bin/sh
# Manual check of a sealed scenario, for a person at a terminal: it needs
# holt approve, which holt only accepts from a human.
#
#   e2e/manual/sealed-scenario.sh          set up, approve, check
#   e2e/manual/sealed-scenario.sh clean    tear it down
#
# Needs go, git, docker with compose, python3. Pulls alpine:latest.
# It runs as the named setup sealed-scenario, with its state and config dirs
# under $SANDBOX (default: a fixed dir in /tmp): its Docker names, checkout
# env files and dirs are its own, and a setup starts no router, so no other
# holt instance, and no router, is touched.
set -eu

SANDBOX=${SANDBOX:-/tmp/holt-sealed-scenario}
REPO=$(cd "$(dirname "$0")/../.." && pwd)
export HOLT_SETUP=sealed-scenario HOLT_STATE_DIR="$SANDBOX/state" HOLT_CONFIG_DIR="$SANDBOX/config"
export PATH="$SANDBOX/bin:$PATH"

if [ "${1:-}" = clean ]; then
	[ -f "$SANDBOX/api.pid" ] && kill "$(cat "$SANDBOX/api.pid")" 2>/dev/null || true
	(cd "$SANDBOX/src/shop" 2>/dev/null && holt destroy -y) || true
	rm -rf "$SANDBOX"
	echo "cleaned up $SANDBOX"
	exit 0
fi

echo "== building holt into $SANDBOX/bin"
mkdir -p "$SANDBOX/bin" "$SANDBOX/state" "$SANDBOX/config/workspaces" "$SANDBOX/src"
(cd "$REPO" && go build -o "$SANDBOX/bin/holt" ./cmd/holt)

# A server answering every request with one line.
srv() { printf '    command: ["sh", "-c", "while true; do printf '"'"'HTTP/1.0 200 OK\\\\r\\\\n\\\\r\\\\n%s\\\\n'"'"' | nc -l -p 80 >/dev/null; done"]\n' "$1"; }
commit() { git -c user.name=holt -c user.email=holt@localhost commit -qm init; }

if [ ! -d "$SANDBOX/src/platform/.git" ]; then
	echo "== creating repos platform (components api, files) and shop"
	P="$SANDBOX/src/platform" SH="$SANDBOX/src/shop"
	mkdir -p "$P/files" "$SH"
	cat >"$P/holt.yml" <<'EOF'
components:
  api:
    processes: { web: "python3 -m http.server $PORT --bind 0.0.0.0" }
  files:
    compose: [files/compose.yml]
    provides:
      http: { service: www, port: 80 }
EOF
	{ echo "services:"; echo "  www:"; echo "    image: alpine:latest"; srv files-www
	  echo "  other:"; echo "    image: alpine:latest"; srv files-other; } >"$P/files/compose.yml"
	echo api-root >"$P/index.html"
	(cd "$P" && git init -q -b main && git add . && commit)

	cat >"$SH/holt.yml" <<'EOF'
compose_files: [compose.yml]
needs:
  API_URL: { kind: http }
  FILES_URL: { kind: http }
EOF
	{ echo "services:"; echo "  www:"; echo "    image: alpine:latest"; srv shop-www; } >"$SH/compose.yml"
	(cd "$SH" && git init -q -b main && git add . && commit)

	cat >"$SANDBOX/config/workspaces/repos.yml" <<EOF
platform: { path: $P }
shop: { path: $SH }
EOF
	cat >"$SANDBOX/config/workspaces/market.yml" <<'EOF'
scenario: market
components:
  api: { from: platform/api }
  files: { from: platform/files }
  shop: { from: shop }
wire:
  shop.API_URL: api.http
  shop.FILES_URL: files.http
network: sealed
EOF
fi

cd "$SANDBOX/src/shop"
echo
echo "== holt approve: read what the sealed scenario grants, then answer."
echo "   Expect: link files--other files--www, link shop--www files--www, relay shop--www api"
holt approve

echo "== holt up"
holt up

echo "== starting api (a host process) in the background; log: $SANDBOX/api.log"
[ -f "$SANDBOX/api.pid" ] && kill "$(cat "$SANDBOX/api.pid")" 2>/dev/null || true
# & on holt alone, so $! is its pid, which holt run execs into the api; on the
# whole "cd && holt" list it would be a subshell's, and clean would orphan the api.
(cd "$SANDBOX/src/platform" && { nohup holt --member api run web >"$SANDBOX/api.log" 2>&1 & echo $! >"$SANDBOX/api.pid"; })
sleep 2

check() { # name, container, url, want ("" = must not connect)
	got=$(docker exec "$2" sh -c "wget -qO- -T 3 $3 2>/dev/null | head -1" || true)
	if { [ -n "$4" ] && [ "$got" = "$4" ]; } || { [ -z "$4" ] && [ -z "$got" ]; }; then
		echo "PASS  $1"
	else
		echo "FAIL  $1 (got: ${got:-nothing})"
		failed=1
	fi
}
failed=0
p=holt_sealed-scenario_market
shop=$p-shop--www-1 files=$p-files--www-1 other=$p-files--other-1
echo
echo "== shop's wired env:"; docker exec $shop env | grep _URL
check "shop reaches files.http through its wire"  $shop  '$FILES_URL'        files-www
check "shop reaches api (host) through the relay" $shop  '$API_URL'          api-root
check "shop's own www by its bare name"           $shop  http://www          shop-www
check "shop cannot reach unwired files--other"    $shop  http://files--other ""
check "shop has no internet (sealed)"             $shop  http://example.com  ""
check "files www reaches its sibling as 'other'"  $files http://other        files-other
check "files--other cannot reach shop (unwired)"  $other http://shop--www    ""
check "files has no internet (sealed)"            $files http://example.com  ""
echo
[ $failed = 0 ] && echo "all checks passed" || echo "some checks FAILED"
echo "tear down with: $0 clean"
exit $failed
