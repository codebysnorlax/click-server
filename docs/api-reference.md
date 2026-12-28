# API Reference

[← Back to README](../README.md) · Previous: [Architecture](architecture.md) · Next: [Security & Troubleshooting](security-and-troubleshooting.md)

All endpoints except `GET /health` and `POST /api/v1/devices/pair` require:

```text
Authorization: Bearer <deviceToken>
```

Error responses return JSON: `{"error": "<message>"}`. JSON request bodies are capped at `1 MiB`.

## Route Summary

| Method | Path | Auth | Purpose |
| --- | --- | --- | --- |
| `GET` | `/health` | None | Server health and version info |
| `POST` | `/api/v1/devices/pair` | None (rate limited) | Redeem one-time pairing code and issue bearer token |
| `GET` | `/api/v1/devices/me` | Bearer | Verify token, health ping, optional `X-Device-UID` binding |
| `PATCH` | `/api/v1/devices/me` | Bearer | Rename device (1-80 runes) and its storage folder |
| `POST` | `/api/v1/devices/rotate-token` | Bearer | Replace device token immediately |
| `POST` | `/api/v1/devices/unpair` | Bearer | Revoke caller's token (preserves photos) |
| `POST` | `/api/v1/uploads/initiate` | Bearer | Create or idempotently fetch an upload record |
| `PUT` | `/api/v1/uploads/{uploadId}/content` | Bearer | Stream photo bytes, verify size & SHA-256, commit to disk |
| `GET` | `/api/v1/uploads/{uploadId}` | Bearer | Inspect upload status and reconcile missing files |

## Pairing QR Payload Schema

Encoded into terminal QR codes (version `1`, up to 3 candidate URLs):

```json
{
  "v": 1,
  "u": ["http://<server-lan-ip>:8080", "http://<tailscale-ip>:8080"],
  "c": "XXXX-XXXX",
  "f": "https://photos.example.com"
}
```

- `v`: Schema version (`1`).
- `u`: Ordered candidate URLs (LAN first, then Tailscale; reserves one slot for `CLICK_PUBLIC_URL` when set).
- `c`: One-time pairing code (`XXXX-XXXX`).
- `f`: Optional fallback public URL (omitted if `CLICK_PUBLIC_URL` is unset).

Click Frontend probes all URLs in `u` against `GET /health` in parallel (`2.5s` timeout) and pairs with the highest-priority responding URL.

## Endpoint Details

### `GET /health`
Returns `200 OK`:
```json
{
  "status": "ok",
  "serverId": "srv_...",
  "serverName": "Click Ubuntu Server",
  "serverVersion": "v1.0.8",
  "apiVersion": "v1"
}
```

### `POST /api/v1/devices/pair`
Rate-limited to **10 attempts per 5 minutes per source IP** (`r.RemoteAddr`). Accepts optional `X-Device-UID` header if `deviceUid` is omitted (8-128 characters: alphanumeric, `-`, `_`, `.`, `:`).

Request:
```json
{
  "pairingCode": "XXXX-XXXX",
  "deviceName": "My Android Phone",
  "deviceUid": "and_..."
}
```
Responses:
- `200 OK`: `{ deviceId, serverId, deviceToken, serverName, serverVersion, apiVersion, pairedAt, reconnected, storageDir }`
- `400 Bad Request`: Invalid JSON or missing pairing code
- `401 Unauthorized`: Invalid or expired pairing code
- `409 Conflict`: Code already used
- `429 Too Many Requests`: Rate limit exceeded

### `GET /api/v1/devices/me`
Used by Click Frontend for live health pings and name sync. If the device has no `client_id` yet and `X-Device-UID` is provided, it binds automatically.

Responses:
- `200 OK`: `{ deviceId, deviceName, storageDir, serverId, serverName, registered: true, serverVersion, apiVersion, serverTime }`
- `401 Unauthorized`: Missing, invalid, or revoked token

### `PATCH /api/v1/devices/me`
Request: `{"deviceName": "New Name"}` (single-line cleaned, max 80 Unicode runes). Renames the device folder on disk and updates `uploads.final_path` atomically.

Responses: `200 OK` (same payload shape as `GET /api/v1/devices/me`), `400 Bad Request`, `401 Unauthorized`.

### `POST /api/v1/devices/rotate-token`
Responses: `200 OK` (`{ deviceToken, rotatedAt }`), or `401 Unauthorized`.

### `POST /api/v1/devices/unpair`
Responses: `200 OK` (`{ unpaired: true, deviceId }`), or `401 Unauthorized`.

### `POST /api/v1/uploads/initiate`
Request:
```json
{
  "clientPhotoId": "uuid",
  "sha256": "<64-char-hex>",
  "sizeBytes": 2457600,
  "contentType": "image/jpeg",
  "capturedAt": "2026-12-28T10:00:00.000Z"
}
```
Responses:
- `201 Created`: New upload (`{ uploadId: "upl_...", status: "INITIATED" }`)
- `200 OK`: Idempotent retry with matching `clientPhotoId` and `sha256` (returns current status, or `DELETED` if verified file is missing on disk)
- `400 Bad Request`: Invalid fields, SHA-256, non-`image/*` content type, timestamp, or `sizeBytes` outside `1..CLICK_MAX_UPLOAD_MB MiB`
- `409 Conflict`: `clientPhotoId` already initiated with a different `sha256`

### `PUT /api/v1/uploads/{uploadId}/content`
Required header: `X-Content-SHA256: <64-char-hex>` matching `expected_sha256`.
Optional header: `Content-Type: image/jpeg`.
Body: Raw binary image bytes.

Responses:
- `200 OK`: `{ uploadId, status: "SERVER_VERIFIED", verifiedSha256, durable: true }` (also idempotent if already verified and present on disk)
- `400 Bad Request`: Missing or mismatched `X-Content-SHA256`
- `401 Unauthorized`: Invalid or revoked token
- `404 Not Found`: Upload ID not found for this device
- `413 Request Entity Too Large`: Body exceeds `CLICK_MAX_UPLOAD_MB` MiB
- `422 Unprocessable Entity`: Size or SHA-256 mismatch (staging file deleted, row marked `REJECTED`)

### `GET /api/v1/uploads/{uploadId}`
Responses:
- `200 OK`: `{ uploadId, status, durable, verifiedSha256?, error? }`
- `401 Unauthorized`: Invalid or revoked token
- `404 Not Found`: Upload ID not found for this device
