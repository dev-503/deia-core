#!/usr/bin/env bash
# Deia Core Linux Updater — pulls latest from GitHub, replaces binary/assets, restarts service
# Usage: sudo bash update.sh
set -euo pipefail

REPO_DIR="$(cd "$(dirname "$0")" && pwd)"
INSTALL_DIR="/opt/chatbot"
SERVICE_NAME="chatbot"
BRANCH="${BRANCH:-main}"

RED=$'\033[0;31m'; GREEN=$'\033[0;32m'; YELLOW=$'\033[1;33m'; NC=$'\033[0m'
ok()   { echo "${GREEN}[OK]${NC} $*"; }
warn() { echo "${YELLOW}[WARN]${NC} $*"; }
fail() { echo "${RED}[ERROR]${NC} $*"; exit 1; }

if [ "$(id -u)" -ne 0 ]; then
  fail "Please run as root: sudo bash update.sh"
fi

command -v git >/dev/null 2>&1 || fail "git is required."
command -v systemctl >/dev/null 2>&1 || fail "systemctl is required."
command -v curl >/dev/null 2>&1 || fail "curl is required."

cd "$REPO_DIR"
git rev-parse --is-inside-work-tree >/dev/null 2>&1 || fail "$REPO_DIR is not a git repository."
[ -d "$INSTALL_DIR" ] || fail "$INSTALL_DIR not found. Run install.sh first."

OLD_REV="$(git rev-parse --short HEAD)"
echo "Updating from GitHub (origin/${BRANCH}) ..."
git fetch origin "$BRANCH"
git reset --hard "origin/${BRANCH}"
NEW_REV="$(git rev-parse --short HEAD)"

if [ "$OLD_REV" = "$NEW_REV" ]; then
  ok "Already at latest commit ($NEW_REV). Re-syncing binary and assets..."
else
  ok "Updated repository: ${OLD_REV} -> ${NEW_REV}"
fi

ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) GOARCH="amd64" ;;
  aarch64|arm64) GOARCH="arm64" ;;
  *) fail "Unsupported architecture: $ARCH" ;;
esac

BIN_SRC=""
if [ "$GOARCH" = "amd64" ] && [ -f "./chatbot-linux-amd64" ]; then
  BIN_SRC="./chatbot-linux-amd64"
  ok "Using prebuilt binary: chatbot-linux-amd64"
elif command -v go >/dev/null 2>&1; then
  echo "Building Go binary for linux/${GOARCH} ..."
  (cd go && CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build -trimpath -ldflags="-s -w" -o ../chatbot-linux-build .)
  BIN_SRC="./chatbot-linux-build"
  ok "Built Go binary for linux/${GOARCH}"
else
  fail "No prebuilt binary for ${ARCH} and Go is not installed."
fi

# Replace binary atomically; keep .env and data/ untouched
install -m 0755 "$BIN_SRC" "${INSTALL_DIR}/chatbot.new"
mv -f "${INSTALL_DIR}/chatbot.new" "${INSTALL_DIR}/chatbot"
[ "$BIN_SRC" = "./chatbot-linux-build" ] && rm -f "$BIN_SRC"

for f in index.html Arad-VF.woff2 Arad-VF.ttf; do
  [ -f "./$f" ] || fail "Missing required asset: $f"
  install -m 0644 "./$f" "${INSTALL_DIR}/$f"
done
ok "Updated binary and static assets in ${INSTALL_DIR}"

systemctl restart "$SERVICE_NAME"
ok "Restarted ${SERVICE_NAME}.service"

sleep 2
LISTEN_PORT="3310"
if [ -f "${INSTALL_DIR}/.env" ]; then
  P=$(grep -E '^PORT=' "${INSTALL_DIR}/.env" | head -1 | cut -d= -f2- | tr -d '[:space:]' || true)
  [ -n "$P" ] && LISTEN_PORT="$P"
fi

if curl -fsS --max-time 5 "http://127.0.0.1:${LISTEN_PORT}/healthz" | grep -q '"status":"ok"'; then
  ok "Health check passed on port ${LISTEN_PORT} (commit ${NEW_REV})"
else
  warn "Health check failed. Check logs: journalctl -u ${SERVICE_NAME} -n 50 --no-pager"
  exit 1
fi
