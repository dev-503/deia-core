# Deia Core (`deia-core`)

A lightweight, high-performance AI Chatbot, Multi-Agent **Roundtable**, and **Business Advisor** written in **Go** with an embedded SQLite (`WAL`) database and a single-file Persian/RTL-ready web UI.

## Features

- **Single Static Binary:** Zero runtime dependencies (`CGO_ENABLED=0`, `modernc.org/sqlite`).
- **Multi-Provider LLM Gateway:** Supports OpenRouter, 9Router, AgentRouter, Airforce, AMD, and Round-Robin mode with real-time SSE streaming and response caching.
- **Multi-Agent Roundtable & Business Advisor:** Parallel multi-round AI council with moderator synthesis, consensus scoring, and structured business analysis.
- **Web Search Integration:** OpenRouter Web plugin, Brave Search, Serper, and Keenable.
- **Admin Dashboard:** Real-time request metrics, token usage, latency, error breakdown, model registry, and custom prompt buttons.
- **Production Hardening:**
  - Pre-compressed `index.html` (`gzip`) + pooled gzip for `/api/*` + in-memory font caching
  - Per-IP rate limiting, double-submit CSRF protection, same-origin / `ALLOWED_ORIGINS` validation, `scrypt` password hashing, and 2 MB request body limit
  - Transport-level upstream timeouts (long-running SSE streams are never killed by a fixed total timeout)

---

## Production Installation (Linux, Port `3310`)

```bash
git clone https://github.com/dev-503/deia-core.git /opt/deia-core
cd /opt/deia-core
sudo bash install.sh
```

The installer:
1. Installs the static binary (`chatbot-linux-amd64`) and assets (`index.html`, fonts) to `/opt/chatbot/`.
2. Creates `/opt/chatbot/.env` with `PORT=3310` and a random admin password (printed at the end).
3. Registers and starts `chatbot.service` via `systemd` under a dedicated `chatbot` user.

### Updating an Existing Server

```bash
cd /opt/deia-core && git pull && sudo bash install.sh
```

---

## Nginx Gateway + SSL (Certbot)

Create `/etc/nginx/sites-available/deia.conf`:

```nginx
upstream deia_backend {
    server 127.0.0.1:3310;
    keepalive 32;
}

server {
    listen 80;
    server_name YOUR_DOMAIN.COM;

    client_max_body_size 2m;

    location / {
        proxy_pass http://deia_backend;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # Required for SSE streaming (chat & roundtable)
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_cache off;
        gzip off;
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
    }
}
```

Enable the site and obtain an SSL certificate:

```bash
sudo ln -s /etc/nginx/sites-available/deia.conf /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx
sudo certbot --nginx -d YOUR_DOMAIN.COM
```

Restrict the backend to localhost after Nginx is active:

```bash
sudo sed -i 's/^HOST=.*/HOST=127.0.0.1/' /opt/chatbot/.env
sudo systemctl restart chatbot
```

---

## Environment Variables (`/opt/chatbot/.env`)

| Variable | Default | Description |
|---|---|---|
| `HOST` | `0.0.0.0` | Bind address (`127.0.0.1` recommended behind Nginx) |
| `PORT` | `3310` | HTTP listen port |
| `DB_PATH` | `./data/chatbot.db` | SQLite database path |
| `ADMIN_USERNAME` | `admin` | Initial admin username |
| `ADMIN_PASSWORD` | — | Initial admin password (min 12 chars) |
| `COOKIE_SECURE` | `1` | `1` for HTTPS, `0` for plain HTTP testing |
| `ALLOWED_ORIGINS` | `""` | Optional comma-separated extra CORS origins |

---

## Service Management & Logs

```bash
sudo systemctl status chatbot
sudo systemctl restart chatbot
journalctl -u chatbot -f
```

---

## Development & Tests

```bash
# Go tests & vet
cd go && go vet ./... && go test -v ./...

# Frontend tests
node --test tests/chat.test.cjs

# Build static Linux binary
bash build-linux.sh
```
