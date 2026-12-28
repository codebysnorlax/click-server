# Configuration and CLI Reference

[← Back to README](../README.md) · Previous: [Deployment Guides](deployment-guides.md) · Next: [Architecture](architecture.md)

## Environment Variables

All environment variables are optional. Matching CLI flags override environment variables.

| Variable | CLI Flag | Default | Description |
| --- | --- | --- | --- |
| `CLICK_ADDR` | `--addr` | `:8080` | TCP bind address and port (use `127.0.0.1:8080` behind a reverse proxy or tunnel). |
| `CLICK_DATA_DIR` | `--data-dir` | `./data` | Directory containing `click.db`, `.staging/`, and `photos/`. |
| `CLICK_SERVER_NAME` | None | `Click Ubuntu Server` | Display name returned by `/health` and device endpoints. |
| `CLICK_PUBLIC_URL` | `--public-url` | Empty | Optional `http://` or `https://` URL advertised in the startup panel and QR fallback field (`f`). Must include scheme and host or startup fails. |
| `CLICK_MAX_UPLOAD_MB` | None | `50` | Maximum upload size in MiB. Invalid or non-positive values silently fall back to `50`. |
| `NO_COLOR` | None | Empty | Disables ANSI colors and TTY styling when set to any non-empty value. |

No secrets, passwords, or database credentials are configured via environment variables.

## CLI Commands

| Command | Flags | Purpose |
| --- | --- | --- |
| `click-server serve` | `--addr`, `--data-dir`, `--public-url`, `--pair` | Start the HTTP server. `--pair` forces a new pairing code even when devices already exist. |
| `click-server pair` (alias: `pair-code`) | `--ttl` (`10m`), `--data-dir`, `--addr`, `--public-url` | Generate and print a standalone one-time pairing code and QR code. |
| `click-server status` (alias: `stats`) | `--data-dir` | Show server ID, active/revoked device counts, verified photo totals, and device table. |
| `click-server devices list` | `--data-dir` | List paired and revoked devices with photo counts, bytes stored, folder name, and timestamps. |
| `click-server devices rename <deviceId> <newName>` | `--data-dir` | Rename a device and move its folder under `photos/`, updating `uploads.final_path`. |
| `click-server devices revoke <deviceId>` (alias: `remove`) | `--data-dir` | Revoke a device token immediately while preserving backed-up photos and database records. |

> [!NOTE]
> `click-server devices remove` is an alias for `devices revoke`. It does **not** delete photo files from disk or erase the device record.

### Examples

```bash
# Start on loopback behind Caddy or Cloudflare Tunnel
./bin/click-server serve --addr 127.0.0.1:8080 --data-dir /var/lib/click/data --public-url https://photos.example.com

# Generate a pairing code valid for 30 minutes
./bin/click-server pair --ttl 30m --data-dir /var/lib/click/data

# Rename a device and its photo folder cleanly
./bin/click-server devices rename dev_0123456789abcdef "Pixel 9"

# Revoke a lost device without deleting its backed-up photos
./bin/click-server devices revoke dev_0123456789abcdef
```

## Interactive Terminal Controls

When `click-server serve` runs with an interactive TTY stdin, type a letter and press Enter:

| Key | Action |
| --- | --- |
| `p` | Generate a new one-time pairing code and QR box (10-minute TTL) |
| `d` | Show the paired devices table |
| `s` | Show server status and backup storage summary |
| `r` | Interactively choose and revoke an active device (preserves photos) |
| `c` | Clear screen and redraw the startup banner |
| `q` | Shut down gracefully (10-second timeout) |

Routine successful `GET /health` and `GET /api/v1/devices/me` heartbeats update in-place on a single terminal line in TTY mode. Non-TTY output (e.g., `systemd` / redirected logs) automatically disables ANSI escape codes and skips inline refreshes.

## Endpoint Auto-Detection

`DetectEndpoints()` in [ui.go](../internal/cliui/ui.go) collects IPv4 addresses while skipping container and virtual interfaces (`docker`, `br-`, `veth`, `virbr`, `cni`, `flannel`, `podman`, `lo`). Addresses in `100.64.0.0/10` are labeled as **Tailscale URLs**; other non-loopback IPv4 addresses are labeled as **LAN URLs**.
