#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR/.."

# ---------------------------------------------------------------------------
# Load env: prefer ~/.trayline/env/server.env, fall back to local .env
# ---------------------------------------------------------------------------
TRAYLINE_ENV="${HOME}/.trayline/env/server.env"
if [ -f "$TRAYLINE_ENV" ]; then
  ENV_FILE="$TRAYLINE_ENV"
elif [ -f .env ]; then
  ENV_FILE=".env"
else
  echo "ERROR: No env file found." >&2
  echo "  Expected: $TRAYLINE_ENV" >&2
  echo "  Fallback: $(pwd)/.env" >&2
  echo "  Run './setup/install.sh' to create env templates." >&2
  exit 1
fi

set -a
# shellcheck disable=SC1090
source "$ENV_FILE"
set +a

echo "Using env: $ENV_FILE"

NETWORK_NAME="${TRAYLINE_NETWORK:-trayline-net}"
PROXY_NAME="${TRAYLINE_PROXY:-trayline-proxy}"
PROXY_IMAGE="${TRAYLINE_PROXY_IMAGE:-tecnativa/docker-socket-proxy}"

# ---------------------------------------------------------------------------
# Ensure Docker network exists.
# ---------------------------------------------------------------------------
if ! docker network inspect "$NETWORK_NAME" > /dev/null 2>&1; then
  echo "Creating Docker network: $NETWORK_NAME"
  docker network create "$NETWORK_NAME"
else
  echo "Network $NETWORK_NAME already exists."
fi

# ---------------------------------------------------------------------------
# Ensure docker-socket-proxy is running.
# ---------------------------------------------------------------------------
PROXY_EXISTS=$(docker ps -a --filter "name=^/${PROXY_NAME}$" --format '{{.Names}}')
PROXY_RUNNING=$(docker ps --filter "name=^/${PROXY_NAME}$" --format '{{.Names}}')

if [ -z "$PROXY_EXISTS" ]; then
  # Container does not exist at all — create and start it.
  echo "Starting docker-socket-proxy ($PROXY_NAME)..."
  docker run -d \
    --name "$PROXY_NAME" \
    --network "$NETWORK_NAME" \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -e CONTAINERS=1 \
    -e EXEC=1 \
    -e IMAGES=1 \
    -e NETWORKS=1 \
    -e POST=1 \
    "$PROXY_IMAGE"
elif [ -z "$PROXY_RUNNING" ]; then
  # Container exists but is stopped — just start it.
  echo "Restarting stopped proxy ($PROXY_NAME)..."
  docker start "$PROXY_NAME"
else
  echo "Proxy $PROXY_NAME is already running."
fi

# Make sure it is connected to the network (handles the case where it was
# started manually without --network).
if ! docker network inspect "$NETWORK_NAME" \
    --format '{{range .Containers}}{{.Name}} {{end}}' \
    | grep -qw "$PROXY_NAME"; then
  echo "Connecting $PROXY_NAME to $NETWORK_NAME..."
  docker network connect "$NETWORK_NAME" "$PROXY_NAME"
fi

# ---------------------------------------------------------------------------
# Build the server image.
# ---------------------------------------------------------------------------
APP_PORT="${APP_PORT:-8080}"

# ---------------------------------------------------------------------------
# Build the server image.
# ---------------------------------------------------------------------------
bash scripts/build.sh

# ---------------------------------------------------------------------------
# Stop and remove any existing server container.
# ---------------------------------------------------------------------------
if docker ps -a --filter "name=^/trayline-server$" --format '{{.Names}}' | grep -q "^trayline-server$"; then
  echo "Removing existing trayline-server container..."
  docker rm -f trayline-server
fi

# ---------------------------------------------------------------------------
# Check that APP_PORT is not already in use by another process (after removing
# the old container so we don't conflict with ourselves on restart).
# ---------------------------------------------------------------------------
if ss -tlnp "sport = :${APP_PORT}" 2>/dev/null | grep -q ":${APP_PORT}" || \
   netstat -tlnp 2>/dev/null | grep -q ":${APP_PORT} "; then
  HOLDER=$(ss -tlnp "sport = :${APP_PORT}" 2>/dev/null | grep ":${APP_PORT}" || \
           netstat -tlnp 2>/dev/null | grep ":${APP_PORT} " || true)
  echo "ERROR: Port ${APP_PORT} is already in use by another process:" >&2
  echo "$HOLDER" >&2
  echo "Set a different APP_PORT in .env or stop the conflicting process." >&2
  exit 1
fi

# ---------------------------------------------------------------------------
# Start the server container.
# ---------------------------------------------------------------------------
WORKSPACE_DIR="${WORKSPACE_DIR:-/workspace}"
WORKSPACE_HOST_DIR="${WORKSPACE_HOST_DIR:?WORKSPACE_HOST_DIR must be set in .env}"
PROJECTS_DIR="${PROJECTS_DIR:?PROJECTS_DIR must be set in .env}"

# Resolve trayline home directory (pipeline definitions, env configs, etc.).
TRAYLINE_HOME_DIR="${TRAYLINE_HOME_DIR:-${HOME}/.trayline}"

# Resolve assistant data directory (same default logic as the Go server).
ASSISTANT_DATA_DIR="${ASSISTANT_DATA_DIR:-$(dirname "$PROJECTS_DIR")/.assistant}"

# ---------------------------------------------------------------------------
# Ensure workspace directory exists on the host.
# ---------------------------------------------------------------------------
if [ ! -d "$WORKSPACE_HOST_DIR" ]; then
  echo "Creating workspace directory: $WORKSPACE_HOST_DIR"
  mkdir -p "$WORKSPACE_HOST_DIR"
else
  echo "Workspace directory already exists: $WORKSPACE_HOST_DIR"
fi

# Ensure assistant data directory exists on the host.
if [ ! -d "$ASSISTANT_DATA_DIR" ]; then
  echo "Creating assistant data directory: $ASSISTANT_DATA_DIR"
  mkdir -p "$ASSISTANT_DATA_DIR"
else
  echo "Assistant data directory already exists: $ASSISTANT_DATA_DIR"
fi

# Ensure trayline home directory exists on the host.
if [ ! -d "$TRAYLINE_HOME_DIR" ]; then
  echo "Creating trayline home directory: $TRAYLINE_HOME_DIR"
  mkdir -p "$TRAYLINE_HOME_DIR"
else
  echo "Trayline home directory already exists: $TRAYLINE_HOME_DIR"
fi

# Resolve repos directory (bare git repos used as remotes by projects).
REPOS_DIR="${REPOS_DIR:-${HOME}/repos}"

# Build repos volume flag (only if directory exists)
REPOS_VOLUME=""
if [ -d "$REPOS_DIR" ]; then
  echo "Repos directory: $REPOS_DIR"
  REPOS_VOLUME="-v ${REPOS_DIR}:${REPOS_DIR}"
else
  echo "Repos directory not found ($REPOS_DIR), skipping mount."
fi

# Resolve Fly CLI (flyctl) login token/config directory (only if it exists —
# same convention as REPOS_DIR above). Passed through as an env var, not a
# volume: it isn't read by trayline-server itself, only forwarded as the mount
# source when trayline-server spins up sandbox containers (see
# remote/docker/container.go).
FLY_HOST_DIR="${FLY_HOST_DIR:-${HOME}/.fly}"
if [ -d "$FLY_HOST_DIR" ]; then
  echo "Fly directory: $FLY_HOST_DIR"
else
  echo "Fly directory not found ($FLY_HOST_DIR), skipping mount."
  FLY_HOST_DIR=""
fi

# Codex login/config/session history (~/.codex), mounted read-write into agent
# containers. Created if missing so the Docker daemon does not create it as root.
CODEX_HOST_DIR="${CODEX_HOST_DIR:-${HOME}/.codex}"
mkdir -p "$CODEX_HOST_DIR"
echo "Codex directory: $CODEX_HOST_DIR"

# User-level Codex skills (~/.agents/skills), mounted read-write into agent
# containers. Created if missing for the same reason as ~/.codex.
AGENTS_HOST_DIR="${AGENTS_HOST_DIR:-${HOME}/.agents}"
mkdir -p "$AGENTS_HOST_DIR"
echo "Agents directory: $AGENTS_HOST_DIR"

docker run -d \
  --name trayline-server \
  --network "$NETWORK_NAME" \
  --env-file "$ENV_FILE" \
  -e DOCKER_HOST="tcp://${PROXY_NAME}:2375" \
  -e TRAYLINE_HOME_DIR="${TRAYLINE_HOME_DIR}" \
  -e REPOS_DIR="${REPOS_DIR}" \
  -e FLY_HOST_DIR="${FLY_HOST_DIR}" \
  -e CODEX_HOST_DIR="${CODEX_HOST_DIR}" \
  -e AGENTS_HOST_DIR="${AGENTS_HOST_DIR}" \
  -v "${WORKSPACE_HOST_DIR}:${WORKSPACE_DIR}" \
  -v "${PROJECTS_DIR}:${PROJECTS_DIR}" \
  -v "${ASSISTANT_DATA_DIR}:${ASSISTANT_DATA_DIR}" \
  -v "${TRAYLINE_HOME_DIR}:${TRAYLINE_HOME_DIR}:ro" \
  ${REPOS_VOLUME} \
  -p "${APP_PORT}:${APP_PORT}" \
  trayline-server

echo "trayline-server started on port ${APP_PORT}."
