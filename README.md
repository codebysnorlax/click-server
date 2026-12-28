# Click Server

Click Server is a self-hosted Go HTTP backend (`v1.0.8`, API `v1`) for [Click Frontend](https://github.com/codebysnorlax/click-frontend). It handles one-time QR device pairing, SHA-256 verified photo uploads, atomic disk writes, pure-Go SQLite storage, and CLI device management.

It compiles to a single binary with zero CGo dependencies and requires no external database server.

## Quick Start

```bash
git clone https://github.com/codebysnorlax/click-server.git
cd click-server
go build -o bin/click-server ./cmd/click-server
./bin/click-server serve
```

On first run, `click-server serve` prints your LAN/Tailscale URLs, a one-time `XXXX-XXXX` pairing code, and a scannable QR code. Scan it in [Click Frontend](https://github.com/codebysnorlax/click-frontend/blob/main/docs/connecting-to-server.md) to pair your phone.

## Documentation

| Guide | What it covers |
| --- | --- |
| [Installation and Running](docs/installation.md) | Prerequisites, step-by-step build, testing, first boot, starting/stopping, and updating |
| [Deployment Guides](docs/deployment-guides.md) | **Home Server (LAN)**, **NAS**, **Tailscale**, **Cloudflare Tunnel (+ Access)**, and **VPS + Caddy** |
| [Architecture and File Structure](docs/architecture.md) | How the server works, Mermaid diagram, SQLite schema, folder layout, and annotated source tree |
| [Configuration and CLI](docs/configuration-and-cli.md) | Environment variables, CLI flags, subcommands, and interactive TTY controls |
| [API Reference](docs/api-reference.md) | All 9 HTTP endpoints, auth headers, JSON schemas, status codes, and QR payload spec |
| [Security and Troubleshooting](docs/security-and-troubleshooting.md) | Security design, reverse-proxy notes, known limitations, and common fixes |

## Related Repository

- **Mobile Client**: [Click Frontend](https://github.com/codebysnorlax/click-frontend) — Expo/React Native Android camera client with private storage and verified backup.
  - [Download Latest Android APK](https://github.com/codebysnorlax/click-frontend/releases/latest)
  - [How to Connect the Phone App to Click Server](https://github.com/codebysnorlax/click-frontend/blob/main/docs/connecting-to-server.md)
  - [Frontend Installation and APK Builds](https://github.com/codebysnorlax/click-frontend/blob/main/docs/installation.md)

## At a Glance

- **Language & DB**: Go (`go 1.26.8`), pure-Go SQLite (`modernc.org/sqlite`, WAL mode, `synchronous = NORMAL`)
- **Storage layout**: `<DATA_DIR>/photos/<DeviceName_shortId>/YYYY/MM/<timestamp>_<shortUploadId>.<ext>`
- **Transport**: Plain HTTP on `:8080` by default (use Tailscale, Cloudflare Tunnel, or Caddy for remote HTTPS)
- **License**: No `LICENSE` file is currently present in this repository; confirm licensing with the maintainer before redistributing

## Contributing

1. Branch from `main` and keep changes focused.
2. Keep the build zero-CGo.
3. Run `go test ./...` and `go vet ./...` before opening a pull request.
4. Do not commit `bin/`, `data/`, SQLite files (`*.db*`), real IPs, tokens, or credentials.
