# Click Server (v1.0.0)

Self-hosted Go/Ubuntu photo backup backend for **Click** (`click-frontend` v1.1.5+).

## Features
- Pure-Go SQLite (`modernc.org/sqlite`) with WAL mode, foreign keys, and `synchronous = FULL`
- Zero-CGo single binary deployment
- Lossless original-byte photo storage organized per device under `<DATA_DIR>/photos/<DeviceName>_<shortDeviceId>/YYYY/MM/`
- Atomic staged writes (`.staging/<uploadId>.part`), streaming SHA-256 verification, and `fsync` on file + destination directory
- 256-bit opaque device bearer tokens (stored only as SHA-256 hashes) with instant token rotation and revocation
- One-time pairing codes (`XXXX-XXXX`, unambiguous alphabet, 10m default TTL) with per-IP rate limiting

## Build & Run

```bash
go build -o bin/click-server ./cmd/click-server
./bin/click-server serve
```

On first boot (when 0 active devices are paired), `click-server serve` automatically generates a one-time pairing code and prints your LAN / Tailscale URLs in the startup panel.

### Configuration

| Env Var | Flag | Default | Description |
| --- | --- | --- | --- |
| `CLICK_ADDR` | `--addr` | `:8080` | HTTP listen address |
| `CLICK_DATA_DIR` | `--data-dir` | `./data` | SQLite DB & photo storage directory |
| `CLICK_SERVER_NAME` | - | `Click Ubuntu Server` | Server display name |
| `CLICK_MAX_UPLOAD_MB` | - | `50` | Maximum upload size in MiB |

### CLI Commands

```bash
# Start server (pass --pair to force a new pairing code on startup)
click-server serve --addr :8080 --data-dir ./data

# Generate a new one-time pairing code
click-server pair-code --ttl 10m

# List paired devices and their storage folders
click-server devices list

# Rename a device and move its storage folder cleanly
click-server devices rename <deviceId> "<New Name>"

# Revoke a paired device immediately
click-server devices revoke <deviceId>
```

## LAN Phone Pairing

1. Start `click-server serve` on your Ubuntu machine.
2. Ensure TCP port `8080` is reachable on your LAN (e.g. `sudo ufw allow 8080/tcp`).
3. On your phone, open **Click -> Settings -> Pair Server**.
4. Enter the **LAN URL** (e.g. `http://192.168.1.42:8080`) and the one-time **Pairing Code** (`XXXX-XXXX`).

## VPS / Remote HTTPS Setup

### Option A: Tailscale (Zero-Config Private Mesh)
1. Install Tailscale on your Ubuntu server and your phone.
2. `click-server serve` automatically detects your `100.64.0.0/10` Tailscale IP and displays the **Tailscale URL** on startup.
3. Pair your phone using that Tailscale URL (or use `tailscale serve` for automatic HTTPS).

### Option B: Caddy Reverse Proxy (Public Domain + Automatic HTTPS)
1. Point your domain (e.g. `photos.example.com`) to your VPS IP.
2. Install Caddy and configure `/etc/caddy/Caddyfile`:

```caddy
photos.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

3. Run `click-server serve --addr 127.0.0.1:8080 --data-dir /var/lib/click/data` (see `deploy/click-server.service`).
4. Pair your phone using `https://photos.example.com`.
