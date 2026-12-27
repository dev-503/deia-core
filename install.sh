#!/usr/bin/env bash
# Chatbot Linux Installer — Native Go binary + systemd service on port 3310
# Usage: sudo bash install.sh
set -euo pipefail
cd "$(dirname "$0")"

RED=$'\033[0;31m'; GREEN=$'\033[0;32m'; YELLOW=$'\033[1;33m'; NC=$'\033[0m'
ok()   { echo "${GREEN}[OK]${NC} $*"; }
warn() { echo "${YELLOW}[WARN]${NC} $*"; }
fail() { echo "${RED}[ERROR]${NC} $*"; exit 1; }

INSTALL_DIR="/opt/chatbot"
SERVICE_NAME="chatbot"
APP_USER="chatbot"
PORT="3310"

echo
echo "============================================================"
echo "  Chatbot Linux Installer (Go binary on port ${PORT})"
echo "============================================================"
echo

if [ "$(id -u)" -ne 0 ]; then
  fail "Please run as root: sudo bash install.sh"
fi

command -v systemctl >/dev/null 2>&1 || fail "systemd is required."
command -v curl >/dev/null 2>&1 || fail "curl is required."

# ── 1. Resolve or build Linux binary ────────────────────────────
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) GOARCH="amd64" ;;
  aarch64|arm64) GOARCH="arm64" ;;
  *) fail "Unsupported architecture: $ARCH" ;;
esac

BIN_SRC=""
if [ "$GOARCH" = "amd64" ] && [ -f "./chatbot-linux-amd64" ]; then
  BIN_SRC="./chatbot-linux-amd64"
  ok "Using prebuilt static binary: chatbot-linux-amd64"
elif command -v go >/dev/null 2>&1; then
  echo "Building Go binary for linux/${GOARCH} ..."
  (cd go && CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build -trimpath -ldflags="-s -w" -o ../chatbot-linux-build .)
  BIN_SRC="./chatbot-linux-build"
  ok "Built Go binary for linux/${GOARCH}"
else
  fail "No prebuilt binary for ${ARCH} and Go is not installed. Install Go 1.22+ or run build-linux.sh on a build machine."
fi

# ── 2. Service user & directories ───────────────────────────────
if ! id -u "$APP_USER" >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin "$APP_USER"
  ok "Created system user: $APP_USER"
fi

mkdir -p "$INSTALL_DIR/data"
install -m 0755 "$BIN_SRC" "$INSTALL_DIR/chatbot"
[ "$BIN_SRC" = "./chatbot-linux-build" ] && rm -f "$BIN_SRC"

for f in index.html Arad-VF.woff2 Arad-VF.ttf; do
  [ -f "./$f" ] || fail "Missing required asset: $f"
  install -m 0644 "./$f" "$INSTALL_DIR/$f"
done
ok "Installed binary and static assets to $INSTALL_DIR"

# ── 3. Environment file (.env) ──────────────────────────────────
ENV_FILE="$INSTALL_DIR/.env"
GENERATED_PW=""
if [ -f "$ENV_FILE" ]; then
  ok "Existing $ENV_FILE preserved."
elif [ -f "./.env" ]; then
  install -m 0600 "./.env" "$ENV_FILE"
  ok "Copied local .env to $ENV_FILE"
else
  GENERATED_PW=$(head -c 24 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 24)
  [ ${#GENERATED_PW} -ge 12 ] || GENERATED_PW="ChangeMe-Long-Random-Password-123"
  cat > "$ENV_FILE" <<EOF
ADMIN_USERNAME=admin
ADMIN_PASSWORD=${GENERATED_PW}

# 1 = require HTTPS for admin/CSRF cookies (recommended behind Nginx/Caddy SSL)
# 0 = allow plain HTTP (only for local testing without SSL)
COOKIE_SECURE=1

# Listen on port ${PORT}. Set HOST=127.0.0.1 to restrict direct external access once reverse proxy is active.
HOST=0.0.0.0
PORT=${PORT}
DB_PATH=${INSTALL_DIR}/data/chatbot.db
EOF
  chmod 0600 "$ENV_FILE"
  ok "Created $ENV_FILE"
fi

chown -R "$APP_USER:$APP_USER" "$INSTALL_DIR/data"
chown root:"$APP_USER" "$ENV_FILE"
chmod 0640 "$ENV_FILE"

# ── 4. Systemd unit ─────────────────────────────────────────────
cat > "/etc/systemd/system/${SERVICE_NAME}.service" <<EOF
[Unit]
Description=Chatbot Go Service
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=${APP_USER}
Group=${APP_USER}
WorkingDirectory=${INSTALL_DIR}
EnvironmentFile=${ENV_FILE}
ExecStart=${INSTALL_DIR}/chatbot
Restart=always
RestartSec=3
LimitNOFILE=65536

# Security hardening
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=${INSTALL_DIR}/data

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable "$SERVICE_NAME" >/dev/null
systemctl restart "$SERVICE_NAME"
ok "Enabled and started ${SERVICE_NAME}.service"

# ── 5. Health check ─────────────────────────────────────────────
sleep 2
LISTEN_PORT=$(grep -E '^PORT=' "$ENV_FILE" | head -1 | cut -d= -f2- | tr -d '[:space:]')
LISTEN_PORT="${LISTEN_PORT:-$PORT}"

if curl -fsS --max-time 5 "http://127.0.0.1:${LISTEN_PORT}/healthz" | grep -q '"status":"ok"'; then
  ok "Health check passed: http://127.0.0.1:${LISTEN_PORT}/healthz"
else
  warn "Health check did not pass yet. Check logs: journalctl -u ${SERVICE_NAME} -n 50 --no-pager"
fi

echo
echo "============================================================"
echo "  Installation Complete!"
echo "============================================================"
echo "  Service : systemctl status ${SERVICE_NAME}"
echo "  Logs    : journalctl -u ${SERVICE_NAME} -f"
echo "  Backend : http://127.0.0.1:${LISTEN_PORT}"
echo "  Config  : ${ENV_FILE}"
if [ -n "$GENERATED_PW" ]; then
  echo "  Admin   : admin / ${GENERATED_PW}"
  echo "  (Save this password! You can change it in ${ENV_FILE})"
fi
echo
echo "  Next step — point your web server (e.g. Nginx) to 127.0.0.1:${LISTEN_PORT}"
echo "  and enable SSL (e.g. certbot --nginx -d yourdomain.com)."
echo "============================================================"
