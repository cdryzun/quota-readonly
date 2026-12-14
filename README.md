# quota-readonly

A lightweight, **zero-dependency** Go read-only quota and usage dashboard for Magpie LLM gateways.

Expose daily token consumption, Prompt Cache hit rate, model/agent cost breakdown, and quota windows to yourself or a small team **without ever exposing your Magpie admin UI, upstream API keys, or write permissions**.

## Why quota-readonly?

LLM gateway admin dashboards hold upstream provider keys, routing rules, and destructive write controls. `quota-readonly` separates day-to-day observability from administration:

- **Zero third-party dependencies**: Pure Go standard library (`net/http`, `crypto/hmac`, `crypto/subtle`, `embed`). Compiles to a single static binary.
- **Strict read-only boundary**: Holds a server-side read-only Magpie gateway key; exposes zero write routes and zero model-invocation endpoints.
- **Account anonymization**: Upstream account identifiers and emails are re-emitted as stable `HMAC-SHA256` salted hashes (`HASH_SALT`) so raw account identities never leave the server.
- **Safe authentication**: Constant-time token verification (`subtle.ConstantTimeCompare`) supporting `Authorization: Bearer <READONLY_TOKEN>` headers (preferred for API/CLI calls to keep tokens out of access logs) as well as `?token=` for browser bookmarks.
- **Accurate Prompt Cache metrics & fixed-timezone ledger**: Computes real cache hit rate as `CacheRead / (Input + CacheRead)` on a fixed reporting timezone, independent of host locale.
- **Resilient snapshot cache**: Refreshes snapshots in the background (minimum `5m` interval) and surfaces `generated_at`, `next_refresh_at`, and `stale` flags so the dashboard stays instant even during brief upstream blips.

## Quick Start

### 1. Build & Test

Requires Go 1.22+:

```sh
git clone https://github.com/cdryzun/quota-readonly.git
cd quota-readonly
go test -v ./...
go build -trimpath -ldflags="-s -w" -o quota-readonly .
```

### 2. Configure Environment

Create an environment file with `0600` permissions:

```sh
install -d -m 750 /etc/quota-readonly
cat > /etc/quota-readonly/quota-readonly.env << EOF
LISTEN=127.0.0.1:18090
MAGPIE_URL=http://127.0.0.1:3425
MAGPIE_KEY=<your-magpie-readonly-gateway-key>
READONLY_TOKEN=$(openssl rand -hex 32)
HASH_SALT=$(openssl rand -hex 32)
REFRESH_INTERVAL=5m
EOF
chmod 600 /etc/quota-readonly/quota-readonly.env
```

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `LISTEN` | No | `127.0.0.1:18090` | Local bind address |
| `MAGPIE_URL` | No | `http://127.0.0.1:3425` | Upstream Magpie base URL |
| `MAGPIE_KEY` | Yes | — | Server-side read-only Magpie gateway key |
| `READONLY_TOKEN` | Yes | — | Viewer authentication token |
| `HASH_SALT` | Yes | — | Secret salt for HMAC-SHA256 account anonymization |
| `REFRESH_INTERVAL` | No | `5m` | Background snapshot refresh interval (minimum `5m`) |

### 3. Deploy with systemd

```sh
install -d -m 755 /opt/quota-readonly
install -m 755 quota-readonly /opt/quota-readonly/quota-readonly
cp deploy/quota-readonly.service /etc/systemd/system/quota-readonly.service
systemctl daemon-reload
systemctl enable --now quota-readonly
```

### 4. Verify

```sh
curl -sS http://127.0.0.1:18090/api/dashboard \
  -H "Authorization: Bearer ${READONLY_TOKEN}" | head -c 300
```

## Reverse Proxy Example (Nginx / OpenResty)

```nginx
server {
    listen 443 ssl http2;
    server_name quota.example.com;

    location / {
        proxy_pass http://127.0.0.1:18090;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

## License

MIT
