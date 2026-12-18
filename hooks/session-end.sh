#!/usr/bin/env bash
# SessionEnd hook: WIP auto-push. If the tree is dirty, snapshot everything and
# push it to sync/<hostname> on origin so the other device can pick up in-flight
# work. The snapshot is built in a temporary index and written with
# commit-tree, so the user's branch, index and HEAD are never touched.
# Contract: never fails the session — always exit 0, errors go to the log.
set -u
idx=""
trap 'rm -f "$idx"; exit 0' EXIT

cfg="${CLAUDE_CONFIG_DIR:-$HOME/.claude-me}"
logdir="$cfg/logs"
log="$logdir/wip.log"

logline() {
    mkdir -p "$logdir" 2>/dev/null || true
    printf '%s %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >> "$log" 2>/dev/null || true
}

sanitize_host() {
    local h
    h=$(hostname 2>/dev/null || true)
    h=${h%%.*}
    h=$(printf '%s' "$h" | tr -c 'A-Za-z0-9-' '-')
    while [[ "$h" == -* ]]; do h=${h#-}; done
    while [[ "$h" == *- ]]; do h=${h%-}; done
    printf '%s' "${h:-unknown}"
}

url=$(git remote get-url --push origin 2>/dev/null) || { logline "skip: cwd is not a git repo with an origin remote ($PWD)"; exit 0; }
[[ -n "$(git status --porcelain 2>/dev/null)" ]] || { logline "skip: tree is clean ($PWD)"; exit 0; }

host=$(sanitize_host)
stamp=$(date -u +%Y-%m-%dT%H:%M:%SZ)

git rev-parse --verify -q 'HEAD^{commit}' >/dev/null 2>&1 || { logline "skip: no commit yet to snapshot from ($PWD)"; exit 0; }

# Temporary index: seeded from HEAD, then every working-tree change added.
idx=$(mktemp 2>/dev/null) || { logline "error: cannot create a temporary index ($PWD)"; exit 0; }
export GIT_INDEX_FILE="$idx"
if ! git read-tree HEAD >>"$log" 2>&1 || ! git add -A >>"$log" 2>&1; then
    unset GIT_INDEX_FILE
    logline "error: git add failed ($PWD)"
    exit 0
fi
tree=$(git write-tree 2>>"$log")
unset GIT_INDEX_FILE
[[ -n "$tree" ]] || { logline "error: write-tree failed ($PWD)"; exit 0; }

# -c identity overrides so commits never fail on unconfigured machines
commit=$(git -c user.name="claude-sync" -c user.email="claude-sync@localhost" \
        commit-tree "$tree" -p HEAD -m "wip: $host $stamp" 2>>"$log") || commit=""
if [[ -z "$commit" ]]; then
    logline "error: commit failed ($PWD)"
    exit 0
fi
if ! git push origin "$commit:refs/heads/sync/$host" >>"$log" 2>&1; then
    logline "error: push failed for sync/$host (non-force; nothing kept locally, your files are untouched)"
    exit 0
fi
logline "ok: pushed a snapshot to sync/$host ($url)"
exit 0
