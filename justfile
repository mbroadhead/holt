default:
    @just --list

# Show past release tags, the commits since the last one, and the version `just release` would tag (or force patch|minor|major).
release-status bump="auto":
    #!/usr/bin/env bash
    set -euo pipefail
    case "{{bump}}" in auto|patch|minor|major) ;; *) echo "bump must be auto, patch, minor or major" >&2; exit 1 ;; esac
    command -v git-cliff >/dev/null || { echo "needs git-cliff: brew install git-cliff" >&2; exit 1; }
    git fetch -q --tags origin
    echo "Releases:"
    git for-each-ref --sort=-v:refname --format='  %(refname:short)  %(creatordate:short)' 'refs/tags/v[0-9]*'
    last=$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*')
    echo
    echo "$(git rev-list --count "$last..HEAD") commits on $(git branch --show-current || true) since $last:"
    git --no-pager log --format='  %h %s' "$last..HEAD"
    next=$(git-cliff --bumped-version --bump "{{bump}}" 2>/dev/null)
    echo
    if [ "$next" = "$last" ]; then echo "Next release: none (only docs, ci, test or chore commits since $last)"; else echo "Next release: $last -> $next"; fi

# Tag the next version from conventional commits since the last tag (or force patch|minor|major) and push it; release.yml publishes.
release bump="auto":
    #!/usr/bin/env bash
    set -euo pipefail
    case "{{bump}}" in auto|patch|minor|major) ;; *) echo "bump must be auto, patch, minor or major" >&2; exit 1 ;; esac
    command -v git-cliff >/dev/null || { echo "needs git-cliff: brew install git-cliff" >&2; exit 1; }
    [ "$(git branch --show-current)" = main ] || { echo "not on main" >&2; exit 1; }
    [ -z "$(git status --porcelain)" ] || { echo "working tree is not clean" >&2; exit 1; }
    git fetch -q --tags origin main
    head=$(git rev-parse HEAD)
    [ "$head" = "$(git rev-parse origin/main)" ] || { echo "main is not origin/main: pull or push first" >&2; exit 1; }
    # release.yml does not wait for CI, so the gate is here.
    read -r ci url < <(gh run list --commit "$head" --workflow CI --event push --json status,conclusion,url --jq '.[0] // empty | "\(.status)/\(.conclusion) \(.url)"') || true
    [ "${ci:-}" = completed/success ] || { echo "CI on $head is '${ci:-not run}', not completed/success${url:+: $url}" >&2; exit 1; }
    last=$(git describe --tags --abbrev=0 --match 'v[0-9]*.[0-9]*.[0-9]*')
    next=$(git-cliff --bumped-version --bump "{{bump}}" 2>/dev/null)
    [ "$next" != "$last" ] || { echo "nothing to release since $last: only docs, ci, test or chore commits" >&2; exit 1; }
    just release-status "{{bump}}"
    echo
    read -r -p "Create the release $next? (y/n) " ok
    [ "$ok" = y ] || { echo "not released" >&2; exit 1; }
    git tag -a "$next" -m "$next"
    git push origin "$next"
    echo "$next pushed: gh run watch \$(gh run list --workflow Release --limit 1 --json databaseId --jq '.[0].databaseId')"
