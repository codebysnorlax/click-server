# Deployment Guides

[← Back to README](../README.md) · Previous: [Installation](installation.md) · Next: [Configuration & CLI](configuration-and-cli.md)

Click Server speaks **plain HTTP** on port `8080` by default. How you deploy it depends on where you want your photos stored and whether you need access outside your home Wi-Fi.

## Which Setup Should You Pick?

| Setup | Remote access | Router port forwarding | TLS / HTTPS | Best for |
| --- | --- | --- | --- | --- |
| [1. Home Server / Ubuntu PC (LAN)](#1-home-server--ubuntu-pc-lan) | Home Wi-Fi only | No | No (trusted LAN HTTP) | Simplest home setup |
| [2. NAS](#2-nas-setup) | LAN (pair with Tailscale/Tunnel for remote) | No | Via proxy/Tailscale | Large persistent storage |
| [3. Tailscale](#3-tailscale-private-mesh) | Anywhere (private mesh) | No | Optional (`tailscale serve`) | Easiest private remote access |
| [4. Cloudflare Tunnel](#4-cloudflare-tunnel-cloudflared) | Anywhere (public domain) | No | Automatic | Behind CGNAT or strict router, optional Zero Trust auth |
| [5. VPS + Caddy](#5-vps-with-caddy-reverse-proxy) | Anywhere (public domain) | Standard 80/443 on VPS | Automatic (Let's Encrypt) | Always-on cloud server |

> [!TIP]
> **Best everyday combo**: Run Click Server on a Home Server or NAS over LAN as your **primary URL** (fast Wi-Fi uploads), and add Tailscale, Cloudflare Tunnel, or a VPS URL as your **Fallback Server URL** in [Click Frontend](https://github.com/codebysnorlax/click-frontend/blob/main/docs/connecting-to-server.md#5-fallback-url-home-wi-fi--remote-access).

---

## 1. Home Server / Ubuntu PC (LAN)

Best when your phone and Linux PC/mini-PC share the same home Wi-Fi network.

### Firewall rules for LAN

Allow TCP port `8080` so your phone can reach the server. Restrict to your local subnet for tighter security (find your subnet with `ip route`):

```bash
# Replace <lan-subnet-cidr> with your local subnet from `ip route`
sudo ufw allow from <lan-subnet-cidr> to any port 8080 proto tcp
```

Or allow `8080/tcp` on a trusted home network:

```bash
sudo ufw allow 8080/tcp
```

### Run as a background `systemd` service

1. Create a dedicated user and data directory:

```bash
sudo useradd --system --home-dir /var/lib/click --shell /usr/sbin/nologin click
sudo install -d -o click -g click -m 0750 /var/lib/click /var/lib/click/data
```

2. Install the binary and service file ([deploy/click-server.service](../deploy/click-server.service)):

```bash
sudo install -m 0755 bin/click-server /usr/local/bin/click-server
sudo install -m 0644 deploy/click-server.service /etc/systemd/system/click-server.service
```

3. Enable and start the service:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now click-server
```

4. Generate a pairing code and QR code:

```bash
sudo -u click /usr/local/bin/click-server pair --data-dir /var/lib/click/data
```

5. **Verify**:
   - Check service status: `sudo systemctl status click-server`
   - Open `http://<server-lan-ip>:8080/health` in your phone's browser and confirm `"status":"ok"`.
   - Note: Your router may change the server's LAN IP via DHCP. Set a **static IP / DHCP reservation** for your server host in your router settings so the URL stays valid.

---

## 2. NAS Setup

Click Server works well on Linux-based NAS systems (TrueNAS SCALE, OpenMediaVault, Unraid, Synology/QNAP via Linux VM or shell, or a Raspberry Pi with attached USB/RAID storage) because it is a single zero-CGo binary with low memory use.

### Recommended architecture

Run the `click-server` binary **directly on the NAS host** (or in a VM/container on the NAS) with `--data-dir` pointing to a local filesystem path on your storage pool:

```bash
./bin/click-server serve \
  --addr :8080 \
  --data-dir /mnt/storage/click-data
```

For `systemd` deployments, update `ExecStart`, `WorkingDirectory`, and `ReadWritePaths` in `/etc/systemd/system/click-server.service` to match your NAS path (for example `/mnt/storage/click-data`), and make sure the `click` user owns or has read/write permission on that directory.

### Important note about NFS / SMB network mounts

> [!WARNING]
> Click Server stores both its SQLite database (`click.db` in **WAL mode**) and `photos/` inside the single `CLICK_DATA_DIR` directory. SQLite WAL locking is **unreliable over network filesystems** such as NFS or SMB/CIFS and can lead to `SQLITE_BUSY` errors or database corruption if multiple processes or flaky mounts access it.

If your storage is on a separate NAS box:
- **Best option**: Run `click-server` **on the NAS itself** (or a local dataset/disk exposed directly to the container/VM) so `click.db` stays on a local POSIX filesystem.
- **If you must run on a separate mini-PC**: Point `CLICK_DATA_DIR` at local SSD storage on the mini-PC, and periodically sync/mirror `<DATA_DIR>/photos/` to your NAS (e.g., via `rsync`) as a secondary backup — keeping in mind that removing files from `photos/` causes Click Server to reconcile them as `DELETED` in stats.
- Currently, Click Server does **not** have separate `CLICK_DB_PATH` and `CLICK_PHOTOS_DIR` settings; both live under `CLICK_DATA_DIR`.

### Remote access for your NAS

To reach your NAS safely from mobile data, combine this setup with **Option 3 (Tailscale)** or **Option 4 (Cloudflare Tunnel)** below instead of forwarding port `8080` on your router.

---

## 3. Tailscale (Private Mesh)

Best for private remote access from anywhere without opening router ports, buying a domain, or exposing your server to the public internet.

### Setup

1. Install Tailscale on your server host (Ubuntu PC, home server, or NAS) and on your Android phone, and sign into the same tailnet.
2. Start Click Server normally (`./bin/click-server serve` or `systemd`).
   - Click Server automatically detects `100.64.0.0/10` Tailscale IPv4 addresses and lists `Tailscale URL` in the startup banner and QR code payload.
3. **Optional HTTPS with `tailscale serve`**:
   If you want encrypted HTTPS using your Tailscale MagicDNS hostname while binding Click Server only to loopback:

```bash
# Proxy HTTPS on your tailnet to local Click Server
tailscale serve --bg http://127.0.0.1:8080
```

   Then start Click Server with:

```bash
./bin/click-server serve --addr 127.0.0.1:8080 --public-url https://<machine>.<tailnet>.ts.net
```

4. **Verify**: From your phone (with Tailscale enabled), open `http://<tailscale-ip>:8080/health` (or your `https://<machine>.<tailnet>.ts.net/health` URL) and confirm `"status":"ok"`.

---

## 4. Cloudflare Tunnel (`cloudflared`)

Best when your home server or NAS is behind CGNAT, you do not want to open router ports, and you want a public HTTPS URL (optionally protected by Cloudflare Access Zero Trust).

### Setup

1. Install `cloudflared` on the server host and authenticate with your Cloudflare account:

```bash
cloudflared tunnel login
```

2. Create a tunnel and map a subdomain (placeholder: `photos.example.com`) to it:

```bash
cloudflared tunnel create click-server
cloudflared tunnel route dns click-server photos.example.com
```

3. Configure `~/.cloudflared/config.yml` (replace placeholders with your tunnel ID and credentials file path):

```yaml
tunnel: <tunnel-id>
credentials-file: /path/to/<tunnel-id>.json

ingress:
  - hostname: photos.example.com
    service: http://127.0.0.1:8080
  - service: http_status:404
```

4. Start Click Server bound strictly to loopback with `--public-url` set to your tunnel domain:

```bash
./bin/click-server serve \
  --addr 127.0.0.1:8080 \
  --public-url https://photos.example.com
```

5. Start the tunnel (or install it as a service with `sudo cloudflared service install`):

```bash
cloudflared tunnel run click-server
```

6. **Verify**: Open `https://photos.example.com/health` from your phone on mobile data and confirm `"status":"ok"`.

### Optional: Protecting with Cloudflare Access

If you place a Cloudflare Access application in front of `photos.example.com`:

1. Create a **Service Token** in Cloudflare Zero Trust (`CF-Access-Client-Id` and `CF-Access-Client-Secret`).
2. Add a Service Auth policy allowing that token on your Click hostname.
3. In Click Frontend, open **Settings → Advanced Connection → Custom Headers** and add both headers (stored encrypted in Android Keystore).
   - See [Custom Headers in Click Frontend](https://github.com/codebysnorlax/click-frontend/blob/main/docs/connecting-to-server.md#6-custom-headers-cloudflare-access--reverse-proxy-auth).

> [!NOTE]
> Free Cloudflare plans enforce a maximum HTTP request body size (typically `100 MB`). Keep `CLICK_MAX_UPLOAD_MB` at or below your Cloudflare plan's upload limit (the default `50` MiB fits comfortably).

> [!WARNING]
> Because `auth.ClientIP()` reads `r.RemoteAddr` directly and does not parse `X-Forwarded-For` / `CF-Connecting-IP`, all requests through `cloudflared` share the `127.0.0.1` pairing rate-limit bucket (10 attempts per 5 minutes).

---

## 5. VPS with Caddy Reverse Proxy

Best for an always-on cloud server with a public domain and automatic Let's Encrypt HTTPS certificates.

### Setup

1. Point your domain's DNS `A` (and optional `AAAA`) record (placeholder: `photos.example.com`) to your VPS IP.
2. Follow the `systemd` steps in [Section 1](#run-as-a-background-systemd-service), **but edit `/etc/systemd/system/click-server.service`** so Click Server binds only to loopback (`127.0.0.1:8080`) and advertises your HTTPS URL:

```ini
ExecStart=/usr/local/bin/click-server serve --addr 127.0.0.1:8080 --data-dir /var/lib/click/data
Environment=CLICK_PUBLIC_URL=https://photos.example.com
Environment=CLICK_SERVER_NAME=Click VPS Server
Environment=CLICK_MAX_UPLOAD_MB=50
```

Reload and restart:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now click-server
```

3. Install Caddy and configure `/etc/caddy/Caddyfile`:

```caddy
photos.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

4. Allow HTTP/HTTPS (`80`/`443`) on the VPS firewall and **do not** expose port `8080`:

```bash
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo systemctl reload caddy
```

5. Generate a pairing code and QR code:

```bash
sudo -u click /usr/local/bin/click-server pair \
  --data-dir /var/lib/click/data \
  --public-url https://photos.example.com
```

6. **Verify**: Run `curl -s https://photos.example.com/health` and confirm `"status":"ok"`.

> [!WARNING]
> As with Cloudflare Tunnel, reverse-proxied requests originate from `127.0.0.1`, so all clients share one pairing rate-limit bucket (10 attempts per 5 minutes).

---

## Next Step: Connect Your Phone

Once any deployment above passes `GET /health`, follow [Click Frontend — Connecting to Click Server](https://github.com/codebysnorlax/click-frontend/blob/main/docs/connecting-to-server.md) to scan the QR code or enter the URL manually.
