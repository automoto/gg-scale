#!/usr/bin/env bash
# Print ./data/bootstrap.token without changing ownership.
# The server writes it as uid 65532 mode 0600 so it can overwrite the file on restart.
# With CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log there is no file: the token is in the logs.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

TOKEN_FILE="./data/bootstrap.token"
WAIT_SECONDS="${BOOTSTRAP_TOKEN_WAIT:-15}"

# The output as Compose sees it. A shell value wins, also when it is empty.
# Otherwise the last line in .env counts, read as Compose reads it: an
# optional "export", spaces around "=", quotes, and a comment after a space.
# It reads only that plain KEY=value form: not the "KEY: value" form, not a
# value filled from another variable, and not a file with a byte order mark.
token_output() {
  if [ -n "${CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT+set}" ]; then
    printf '%s' "$CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT"
    return
  fi
  if [ ! -f .env ]; then
    return
  fi
  local line value
  line="$(grep -E '^[[:space:]]*(export[[:space:]]+)?CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT[[:space:]]*=' .env | tail -n 1 || true)"
  value="$(sed -E 's/^[^=]*=[[:space:]]*//' <<< "$line")"
  case "$value" in
    \"*) value="$(sed -E 's/^"([^"]*)".*/\1/' <<< "$value")" ;;
    \'*) value="$(sed -E "s/^'([^']*)'.*/\\1/" <<< "$value")" ;;
    *) value="$(sed -E 's/[[:space:]]+#.*$//; s/[[:space:]]+$//' <<< "$value")" ;;
  esac
  printf '%s' "$value"
}

if [ "$(token_output)" = "log" ]; then
  cat >&2 <<'EOF'
CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log: the server prints the token to its logs, not to a file.
Read it with:
  docker compose logs ggscale-server | grep 'GG Scale bootstrap token'
To get the file again, remove CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log and restart with 'make up'.
EOF
  exit 1
fi

wait_for_token() {
  local waited=0
  while [ ! -f "$TOKEN_FILE" ]; do
    if [ "$waited" -ge "$WAIT_SECONDS" ]; then
      return 1
    fi
    sleep 1
    waited=$((waited + 1))
  done
}

if [ ! -f "$TOKEN_FILE" ]; then
  if ! wait_for_token; then
    echo "bootstrap.token not found — run 'make up' first, then retry 'make bootstrap-token'." >&2
    exit 1
  fi
fi

if [ -r "$TOKEN_FILE" ]; then
  cat "$TOKEN_FILE"
  exit 0
fi

sudo cat "$TOKEN_FILE"
