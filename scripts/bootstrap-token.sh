#!/usr/bin/env bash
# Print ./data/bootstrap.token without changing ownership.
# The server writes it as uid 65532 mode 0600 so it can overwrite the file on restart.
# With CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=log there is no file: the token is in the logs.
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

TOKEN_FILE="./data/bootstrap.token"
WAIT_SECONDS="${BOOTSTRAP_TOKEN_WAIT:-15}"

# The output as compose sees it: the environment first, then the last line in .env.
token_output() {
  if [ -n "${CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT:-}" ]; then
    printf '%s' "$CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT"
    return
  fi
  if [ ! -f .env ]; then
    return
  fi
  local value
  value="$(grep -E '^[[:space:]]*CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=' .env | tail -n 1 | cut -d= -f2- || true)"
  value="${value%\"}"
  value="${value#\"}"
  value="${value%\'}"
  value="${value#\'}"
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
