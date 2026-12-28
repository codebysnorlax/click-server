# Installation and Running

[← Back to README](../README.md) · Next: [Deployment Guides](deployment-guides.md)

This guide covers installing, verifying, building, starting, stopping, and updating Click Server.

## Prerequisites

### Required

- **Go `1.26.8`** (or a compatible newer Go toolchain) to build from source.
- **Operating system**: Linux is the primary target (Ubuntu server/desktop, Debian, NAS Linux hosts, VPS). Any platform supported by `modernc.org/sqlite` can also compile the Go binary.
- **No C compiler (`gcc`) or external database** is required — SQLite is compiled in pure Go.

### Optional (depending on deployment)

- `systemd` (for running as a background service using [deploy/click-server.service](../deploy/click-server.service))
- `ufw` (for firewall rules on LAN)
- Tailscale, `cloudflared` (Cloudflare Tunnel), or Caddy/Nginx for remote HTTPS access — see [Deployment Guides](deployment-guides.md)

---

## Step-by-Step Setup

### 1. Clone the repository (Required)

- **What**: Downloads the Click Server source code.
- **Why**: You need the Go module locally to run tests and build the binary.

```bash
git clone https://github.com/codebysnorlax/click-server.git
cd click-server
```

- **Verify**: Run `ls` and confirm `go.mod`, `cmd/`, `internal/`, and `deploy/` are present.

### 2. Run the test suite (Optional, recommended)

- **What**: Runs unit and HTTP API integration tests against temporary SQLite databases.
- **Why**: Verifies your Go toolchain works and pairing/upload/storage logic passes before deployment.

```bash
go test ./...
```

- **Verify**: Confirm `ok  click-server/internal/cliui` and `ok  click-server/internal/httpapi` print with exit code `0`.

### 3. Build the single binary (Required)

- **What**: Compiles the standalone `click-server` executable into `bin/click-server`.
- **Why**: Running a compiled binary avoids recompiling on every startup and is required for `systemd` deployment.

```bash
go build -o bin/click-server ./cmd/click-server
```

- **Verify**:

```bash
./bin/click-server --help
```

Confirm it prints `CLICK SERVER (v1.0.8)` and lists the available commands and environment variables.

### 4. Start the server (Required)

- **What**: Creates `<DATA_DIR>/click.db`, `.staging/`, and `photos/`, starts listening on `:8080`, and prints detected LAN/Tailscale URLs. On first boot (zero paired devices), it generates a one-time pairing code (`XXXX-XXXX`, 10-minute TTL) and QR code.
- **Why**: Makes the HTTP API live so Click Frontend can pair and upload photos.

```bash
./bin/click-server serve
```

- **Verify** (from a second terminal on the same machine):

```bash
curl -s http://127.0.0.1:8080/health
```

Confirm the JSON response contains `"status":"ok"`, `"serverVersion":"v1.0.8"`, and `"apiVersion":"v1"`.

---

## Development vs. Production Execution

- **Development**: Run directly without compiling a binary:

```bash
go run ./cmd/click-server serve --addr :8080 --data-dir ./data
```

- **Production**: Run the compiled binary under `systemd` (or inside a supervisor) with a dedicated non-root user and persistent data directory (such as `/var/lib/click/data`). Non-TTY stdout automatically disables ANSI colors and inline heartbeat control codes.

See [Deployment Guides](deployment-guides.md) for Home Server, NAS, Tailscale, Cloudflare Tunnel, and VPS/Caddy recipes.

## Stopping the Server

- **Interactive terminal**: Type `q` and press Enter, or press `Ctrl+C`.
- **Background process / `systemd`**: Send `SIGTERM` (`sudo systemctl stop click-server`).

Click Server grants in-flight HTTP requests up to **10 seconds** to complete before shutting down cleanly.

## Updating to a Newer Version

1. Pull the latest code:

```bash
git pull origin main
```

2. Rebuild the binary and run tests:

```bash
go test ./...
go build -o bin/click-server ./cmd/click-server
```

3. If running under `systemd`, install the new binary and restart (database migrations run automatically on startup):

```bash
sudo install -m 0755 bin/click-server /usr/local/bin/click-server
sudo systemctl restart click-server
```

4. **Verify**: Run `curl -s http://127.0.0.1:8080/health` and check `serverVersion`.

> [!TIP]
> Back up `<DATA_DIR>/click.db` (or copy it while the server is stopped) before major upgrades. Photos under `<DATA_DIR>/photos/` are untouched by migrations except when organizing legacy flat paths into per-device folders.

## Next Step

Choose your hosting setup in [Deployment Guides](deployment-guides.md), then connect your phone with [Click Frontend — Connecting to Click Server](https://github.com/codebysnorlax/click-frontend/blob/main/docs/connecting-to-server.md).
