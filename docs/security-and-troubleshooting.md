# Security, Limitations, and Troubleshooting

[← Back to README](../README.md) · Previous: [API Reference](api-reference.md)

For mobile app errors, see [Click Frontend Troubleshooting](https://github.com/codebysnorlax/click-frontend/blob/main/docs/troubleshooting.md).

## Security Design

- **Hashed credentials**: Raw bearer tokens (256-bit random) and one-time pairing codes are never stored in SQLite; only SHA-256 hex digests are saved.
- **One-time pairing codes**: 8 characters drawn from an unambiguous 31-character alphabet (`23456789ABCDEFGHJKMNPQRSTUVWXYZ`), 10-minute default TTL, atomically marked used inside a SQLite transaction.
- **Pairing rate limiting**: `POST /api/v1/devices/pair` permits 10 attempts per 5 minutes per source IP (`r.RemoteAddr`).
- **Path traversal protection**: Folder names are sanitized and validated with `IsSafeFolderSegment()` before writing or renaming directories.
- **Systemd hardening**: [deploy/click-server.service](../deploy/click-server.service) applies `NoNewPrivileges=true`, `PrivateTmp=true`, `ProtectSystem=strict`, `ProtectHome=true`, and restricts writes to `ReadWritePaths=/var/lib/click`.
- **File permissions**: Keep `<DATA_DIR>` readable only by the service user (`0750`).
- **Encryption in transit**: Click Server serves plain HTTP only. Always use Tailscale, Cloudflare Tunnel, or Caddy/Nginx for HTTPS outside a trusted LAN.

> [!WARNING]
> Because `auth.ClientIP()` reads `r.RemoteAddr` directly and ignores `X-Forwarded-For` / `CF-Connecting-IP` / `X-Real-IP`, all clients behind a reverse proxy or Cloudflare Tunnel on `127.0.0.1` share a single pairing rate-limit bucket (10 attempts per 5 minutes).

## Known Limitations

- **No built-in TLS**: Requires Caddy, Nginx, Cloudflare Tunnel, or `tailscale serve` for HTTPS.
- **Upload-only API**: No HTTP endpoints exist yet to list, browse, download, or delete backed-up photos.
- **Single directory for DB and photos**: `click.db` and `photos/` share `CLICK_DATA_DIR`, so NFS/SMB mounts are discouraged for `CLICK_DATA_DIR` (see [NAS Setup](deployment-guides.md#2-nas-setup)).
- **In-memory rate limiter**: Resets on process restart and does not read proxy forwarding headers.
- **Single SQLite writer**: `SetMaxOpenConns(1)` suits personal/family backup workloads rather than high-concurrency multi-tenant hosting.
- **No boot-time `.staging/` sweep**: Leftover `.part` files from hard crashes (`SIGKILL` / power loss) remain in `.staging/` until manually removed or overwritten.
- **No `LICENSE` file**: Currently absent in the repository.

## Troubleshooting

### `bind: address already in use`
- **Possible cause**: Another process or existing `click-server` instance already uses port `8080`.
- **Solution**: Run `ss -tulpn | grep 8080`, stop the existing process, or pass `--addr :8081`.
- **Verification**: `click-server serve` prints `[ONLINE]` and `curl -s http://127.0.0.1:<port>/health` returns HTTP `200`.

### Phone cannot reach LAN URL
- **Possible cause**: Firewall (`ufw`) blocks TCP `8080`, server is bound to `127.0.0.1:8080`, or phone is on a different subnet / guest Wi-Fi with client isolation.
- **Solution**: Bind `--addr :8080` for LAN access, allow TCP `8080` in `ufw`, and place both devices on the same non-isolated Wi-Fi/LAN.
- **Verification**: Phone browser loads `http://<server-lan-ip>:8080/health` and returns `"status":"ok"`.

### `invalid public url` on startup
- **Possible cause**: `CLICK_PUBLIC_URL` or `--public-url` lacks `http://` or `https://`, or has no hostname.
- **Solution**: Supply a complete URL such as `https://photos.example.com`.
- **Verification**: Server starts cleanly and prints `Public URL` in the startup banner.

### `429 Too many pairing attempts`
- **Possible cause**: More than 10 pairing requests within 5 minutes from the same IP (or reverse-proxy IP).
- **Solution**: Wait 5 minutes for the sliding window to reset and confirm the pairing code before retrying.
- **Verification**: Pairing succeeds with HTTP `200`.

### `Photos Stored` count drops after manual file cleanup
- **Possible cause**: Expected reconciliation behavior — `status`, `devices list`, duplicate `initiate`, and `GET /api/v1/uploads/{uploadId}` mark missing verified files as `DELETED`.
- **Solution**: Use `click-server devices rename` or rename from Click Frontend instead of renaming directories manually on disk.
- **Verification**: Run `./bin/click-server status --data-dir <DATA_DIR>` and compare with files on disk.

### `permission denied` under `systemd`
- **Possible cause**: Running CLI commands with `sudo` instead of `sudo -u click` created `root`-owned SQLite `-wal`/`-shm` files inside `<DATA_DIR>`.
- **Solution**: Restore ownership with `sudo chown -R click:click /var/lib/click` and always run admin commands as `sudo -u click`.
- **Verification**: `sudo systemctl restart click-server` stays `active (running)` with no errors in `journalctl -u click-server -n 50`.
