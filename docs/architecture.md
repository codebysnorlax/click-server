# Architecture and File Structure

[← Back to README](../README.md) · Previous: [Configuration & CLI](configuration-and-cli.md) · Next: [API Reference](api-reference.md)

## System Architecture

```mermaid
flowchart LR
  subgraph Phone["Android Device (Click Frontend)"]
    App["Click App\n(SQLite queue + Keystore)"]
  end

  subgraph Edge["Optional Remote Layer"]
    Remote["Tailscale / Cloudflare Tunnel\n/ Caddy (HTTPS)"]
  end

  subgraph Host["Server Host (Click Server)"]
    Mux["http.ServeMux\n+ loggingMiddleware"]
    Auth["BearerMiddleware\n+ Pair RateLimiter"]
    DB["SQLite (click.db)\nWAL, synchronous=NORMAL"]
    Stage[".staging/<uploadId>.part"]
    Photos["photos/<DeviceName_shortId>/YYYY/MM/"]
  end

  App -- "LAN HTTP (:8080)" --> Mux
  App -. "Remote HTTPS / Mesh" .-> Remote
  Remote -. "HTTP 127.0.0.1:8080" .-> Mux
  Mux --> Auth
  Auth --> DB
  Mux --> Stage
  Stage -- "SHA-256 OK + fsync + rename" --> Photos
```

## Upload Request Lifecycle

1. **Initiate** (`POST /api/v1/uploads/initiate`): Authenticated device registers `clientPhotoId`, expected `sha256`, `sizeBytes`, `contentType`, and RFC3339 `capturedAt`. Creates an `INITIATED` row (`201`) or returns the existing row idempotently (`200`). Mismatched checksums for the same `(device_id, client_photo_id)` return `409 Conflict`.
2. **Stream & Verify** (`PUT /api/v1/uploads/{uploadId}/content`): Client streams raw image bytes with `X-Content-SHA256`. Server writes to `<DATA_DIR>/.staging/<uploadId>.part`, checks `CLICK_MAX_UPLOAD_MB`, exact size, and streaming SHA-256.
   - **On failure**: Staging file is deleted and row is marked `REJECTED`.
   - **On success**: Staging file is `fsync`ed, atomically renamed into `<DATA_DIR>/photos/<storageDir>/YYYY/MM/<YYYYMMDD_HHMMSS>_<shortUploadId>.<ext>`, destination directory is `fsync`ed, and row is marked `SERVER_VERIFIED` with `durable = 1`.
3. **Status / Reconciliation** (`GET /api/v1/uploads/{uploadId}`): Returns current status. If a verified file was deleted manually from disk, it is marked `DELETED` (`durable = false`).

Per-device `sync.RWMutex` locks prevent concurrent uploads and device renames from racing on folder paths. If a database commit fails during rename, the directory rename is rolled back.

## SQLite Database (`<DATA_DIR>/click.db`)

Opened and migrated automatically by [db.go](../internal/db/db.go) on every startup:

- **Connection pool**: `SetMaxOpenConns(1)` (prevents `SQLITE_BUSY` write contention)
- **Pragmas**: `journal_mode = WAL`, `foreign_keys = ON`, `synchronous = NORMAL`, `busy_timeout = 5000`
- **Write throttling**: `AuthenticateDevice` updates `devices.last_seen_at` at most once every 30 seconds

### Tables

| Table | Purpose |
| --- | --- |
| `server_meta` | Persistent `server_id` (`srv_<16hex>`) |
| `pairing_codes` | SHA-256 hashes of one-time pairing codes, creation/expiry timestamps, redemption record |
| `devices` | `id` (`dev_<16hex>`), display `name`, `storage_dir`, unique `client_id` (`deviceUid`), SHA-256 `token_hash`, timestamps, nullable `revoked_at` |
| `uploads` | `upload_id` (`upl_<24hex>`), `device_id`, `client_photo_id` (unique per device), expected/verified SHA-256 and byte sizes, `content_type`, `captured_at`, `status` (`INITIATED`, `SERVER_VERIFIED`, `REJECTED`, `DELETED`), `durable`, `final_path`, `error_message` |

### Migrations and reconciliation

- Legacy databases automatically receive `storage_dir` and `client_id` columns and migrate flat photo paths into `photos/<storageDir>/YYYY/MM/`.
- Re-pairing a revoked device with the same persistent `client_id` (`deviceUid`) reactivates the existing row and reuses its folder.
- `ListDevices`, `GetServerStats`, duplicate `InitiateUpload`, and `GetUpload` check file existence on disk and mark missing verified files as `DELETED`.

## On-Disk Storage Layout

```text
<DATA_DIR>/
├── click.db
├── click.db-wal
├── click.db-shm
├── .staging/
│   └── <uploadId>.part                  # Temporary during upload; removed on completion/failure
└── photos/
    └── <SanitizedName>_<shortDeviceId>/
        └── YYYY/
            └── MM/
                └── <YYYYMMDD_HHMMSS>_<shortUploadId>.<ext>
```

- Folder names sanitize the device name to up to 40 ASCII characters + `_` + first 8 characters of `deviceId` (without `dev_`). Collisions fall back to full ID or `_2`, `_3`, etc.
- Extensions derive from `Content-Type`: `.jpg`, `.png`, `.webp`, `.heic`, `.heif`, `.dng`, `.gif` (default `.jpg`).

## Technology Stack

- **Language**: Go (`go 1.26.8`)
- **HTTP**: Standard library `net/http` (`http.ServeMux`)
- **Database**: `modernc.org/sqlite` (`v1.64.0`, pure-Go SQLite)
- **CLI UI**: `github.com/charmbracelet/lipgloss` (`v1.1.1`), `github.com/muesli/termenv` (`v0.16.0`)
- **QR codes**: `github.com/skip2/go-qrcode`

## Annotated File Structure

```text
click-server/
├── cmd/click-server/
│   └── main.go                     # CLI subcommands, startup banner, interactive controls, graceful shutdown
├── deploy/
│   └── click-server.service        # Hardened systemd unit template for Linux deployment
├── go.mod                          # Go module definition (click-server, go 1.26.8)
├── go.sum
└── internal/
    ├── auth/
    │   └── auth.go                 # Token/ID/code generation, SHA-256, per-IP RateLimiter, BearerMiddleware
    ├── cliui/
    │   ├── ui.go                   # LAN/Tailscale IP detection, QR payload/matrix, tables, LiveWriter ticker
    │   └── ui_test.go              # Unit tests for URL selection, QR payload, formatting, LiveWriter
    ├── config/
    │   └── config.go               # Version constants, env var loading, PublicURL validation
    ├── db/
    │   └── db.go                   # SQLite open/pragmas, migrations, device/pairing/upload queries, reconciliation
    ├── httpapi/
    │   ├── server.go               # HTTP routes, handlers, per-device locking, request logging middleware
    │   └── server_test.go          # End-to-end API tests (pairing, uploads, renames, revocation, throttling)
    └── storage/
        └── storage.go              # Atomic staged writes, fsync, path sanitization, folder rename/merge
```

See the client counterpart in [Click Frontend Architecture](https://github.com/codebysnorlax/click-frontend/blob/main/docs/architecture.md).
