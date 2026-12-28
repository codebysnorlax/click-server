package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrInvalidPairingCode = errors.New("invalid pairing code")
	ErrPairingCodeUsed    = errors.New("pairing code has already been used")
	ErrPairingCodeExpired = errors.New("pairing code has expired")
	ErrUploadConflict     = errors.New("upload already exists with a different checksum")
	ErrUploadNotFound     = errors.New("upload not found")
	ErrDeviceNotFound     = errors.New("device not found")
)

// Device represents a paired client device and its verified backup usage.
type Device struct {
	ID         string
	Name       string
	TokenHash  string
	CreatedAt  string
	LastSeenAt string
	RevokedAt  sql.NullString
	PhotoCount int64
	TotalBytes int64
}

// ServerStats holds server-wide paired device and verified backup storage counters.
type ServerStats struct {
	ActiveDevices    int
	RevokedDevices   int
	TotalPhotos      int64
	TotalStoredBytes int64
}

// Upload represents a photo upload lifecycle record.
type Upload struct {
	UploadID          string
	DeviceID          string
	ClientPhotoID     string
	ExpectedSHA256    string
	VerifiedSHA256    sql.NullString
	ExpectedSizeBytes int64
	ActualSizeBytes   sql.NullInt64
	ContentType       string
	CapturedAt        string
	Status            string
	Durable           bool
	FinalPath         sql.NullString
	ErrorMessage      sql.NullString
	CreatedAt         string
	UpdatedAt         string
}

// DB wraps the SQLite database connection.
type DB struct {
	sql     *sql.DB
	dataDir string
}

// Open opens (or creates) the SQLite database at <dataDir>/click.db and runs migrations.
func Open(dataDir string) (*DB, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}

	dbPath := filepath.Join(dataDir, "click.db")
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Single writer connection prevents SQLITE_BUSY under concurrent HTTP requests.
	sqlDB.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA foreign_keys = ON;",
		"PRAGMA synchronous = FULL;",
		"PRAGMA busy_timeout = 5000;",
	}
	for _, p := range pragmas {
		if _, err := sqlDB.Exec(p); err != nil {
			_ = sqlDB.Close()
			return nil, fmt.Errorf("exec %q: %w", p, err)
		}
	}

	d := &DB{sql: sqlDB, dataDir: dataDir}
	if err := d.migrate(context.Background()); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}

	return d, nil
}

// Close closes the underlying SQLite connection.
func (d *DB) Close() error {
	if d == nil || d.sql == nil {
		return nil
	}
	return d.sql.Close()
}

func (d *DB) migrate(ctx context.Context) error {
	schema := `
CREATE TABLE IF NOT EXISTS server_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS pairing_codes (
	id TEXT PRIMARY KEY,
	code_hash TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used_at TEXT,
	used_by_device_id TEXT
);

CREATE TABLE IF NOT EXISTS devices (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	created_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	revoked_at TEXT
);

CREATE TABLE IF NOT EXISTS uploads (
	upload_id TEXT PRIMARY KEY,
	device_id TEXT NOT NULL REFERENCES devices(id),
	client_photo_id TEXT NOT NULL,
	expected_sha256 TEXT NOT NULL,
	verified_sha256 TEXT,
	expected_size_bytes INTEGER NOT NULL,
	actual_size_bytes INTEGER,
	content_type TEXT NOT NULL,
	captured_at TEXT NOT NULL,
	status TEXT NOT NULL,
	durable INTEGER NOT NULL DEFAULT 0,
	final_path TEXT,
	error_message TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	UNIQUE(device_id, client_photo_id)
);
`
	if _, err := d.sql.ExecContext(ctx, schema); err != nil {
		return err
	}

	var existing string
	err := d.sql.QueryRowContext(ctx, `SELECT value FROM server_meta WHERE key = 'server_id'`).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		buf := make([]byte, 8)
		if _, rerr := rand.Read(buf); rerr != nil {
			return fmt.Errorf("generate server_id: %w", rerr)
		}
		serverID := "srv_" + hex.EncodeToString(buf)
		if _, ierr := d.sql.ExecContext(ctx, `INSERT OR IGNORE INTO server_meta (key, value) VALUES ('server_id', ?)`, serverID); ierr != nil {
			return fmt.Errorf("insert server_id: %w", ierr)
		}
	} else if err != nil {
		return fmt.Errorf("query server_id: %w", err)
	}

	return nil
}

// GetServerID returns the persistent server_id from server_meta.
func (d *DB) GetServerID(ctx context.Context) (string, error) {
	var id string
	err := d.sql.QueryRowContext(ctx, `SELECT value FROM server_meta WHERE key = 'server_id'`).Scan(&id)
	return id, err
}

// CountActiveDevices returns the number of non-revoked paired devices.
func (d *DB) CountActiveDevices(ctx context.Context) (int, error) {
	var count int
	err := d.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices WHERE revoked_at IS NULL`).Scan(&count)
	return count, err
}

// CreatePairingCode inserts a new one-time pairing code hash.
func (d *DB) CreatePairingCode(ctx context.Context, id, codeHash string, createdAt, expiresAt time.Time) error {
	_, err := d.sql.ExecContext(
		ctx,
		`INSERT INTO pairing_codes (id, code_hash, created_at, expires_at) VALUES (?, ?, ?, ?)`,
		id,
		codeHash,
		createdAt.UTC().Format(time.RFC3339),
		expiresAt.UTC().Format(time.RFC3339),
	)
	return err
}

// ConsumePairingCodeAndCreateDevice atomically validates and marks a pairing code used, then creates the device.
func (d *DB) ConsumePairingCodeAndCreateDevice(
	ctx context.Context,
	codeHash string,
	now time.Time,
	deviceID, deviceName, tokenHash string,
) error {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var (
		pairingID  string
		expiresRaw string
		usedAt     sql.NullString
	)
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, expires_at, used_at FROM pairing_codes WHERE code_hash = ?`,
		codeHash,
	).Scan(&pairingID, &expiresRaw, &usedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidPairingCode
	}
	if err != nil {
		return err
	}

	if usedAt.Valid {
		return ErrPairingCodeUsed
	}

	expiresAt, err := time.Parse(time.RFC3339, expiresRaw)
	if err != nil {
		return fmt.Errorf("parse pairing expiry: %w", err)
	}
	if !now.UTC().Before(expiresAt) {
		return ErrPairingCodeExpired
	}

	nowStr := now.UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE pairing_codes SET used_at = ?, used_by_device_id = ? WHERE id = ? AND used_at IS NULL`,
		nowStr,
		deviceID,
		pairingID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrPairingCodeUsed
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO devices (id, name, token_hash, created_at, last_seen_at) VALUES (?, ?, ?, ?, ?)`,
		deviceID,
		deviceName,
		tokenHash,
		nowStr,
		nowStr,
	)
	if err != nil {
		return err
	}

	return tx.Commit()
}

// AuthenticateDevice looks up an active device by token_hash and updates last_seen_at.
func (d *DB) AuthenticateDevice(ctx context.Context, tokenHash string, now time.Time) (*Device, error) {
	var dev Device
	err := d.sql.QueryRowContext(
		ctx,
		`SELECT id, name, token_hash, created_at, last_seen_at, revoked_at FROM devices WHERE token_hash = ? AND revoked_at IS NULL`,
		tokenHash,
	).Scan(&dev.ID, &dev.Name, &dev.TokenHash, &dev.CreatedAt, &dev.LastSeenAt, &dev.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	if err != nil {
		return nil, err
	}

	nowStr := now.UTC().Format(time.RFC3339)
	_, err = d.sql.ExecContext(ctx, `UPDATE devices SET last_seen_at = ? WHERE id = ?`, nowStr, dev.ID)
	if err != nil {
		return nil, err
	}
	dev.LastSeenAt = nowStr
	return &dev, nil
}

// RotateDeviceToken atomically replaces a device's token_hash.
func (d *DB) RotateDeviceToken(ctx context.Context, deviceID, newTokenHash string, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(
		ctx,
		`UPDATE devices SET token_hash = ?, last_seen_at = ? WHERE id = ? AND revoked_at IS NULL`,
		newTokenHash,
		nowStr,
		deviceID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrDeviceNotFound
	}
	return nil
}

func fileExistsOnDisk(dataDir, rawPath string) bool {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return false
	}
	if !filepath.IsAbs(p) && dataDir != "" {
		p = filepath.Join(dataDir, p)
	}
	info, err := os.Stat(p)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err == nil && info.IsDir() {
		return false
	}
	return true
}

// ReconcileMissingFiles marks SERVER_VERIFIED uploads whose stored photo files were
// manually removed from disk as DELETED so device/storage counts stay accurate.
func (d *DB) ReconcileMissingFiles(ctx context.Context) (int64, error) {
	rows, err := d.sql.QueryContext(
		ctx,
		`SELECT upload_id, final_path FROM uploads WHERE status = 'SERVER_VERIFIED' AND durable = 1`,
	)
	if err != nil {
		return 0, err
	}

	var missingIDs []string
	for rows.Next() {
		var (
			uploadID  string
			finalPath sql.NullString
		)
		if err := rows.Scan(&uploadID, &finalPath); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if !finalPath.Valid || !fileExistsOnDisk(d.dataDir, finalPath.String) {
			missingIDs = append(missingIDs, uploadID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()

	if len(missingIDs) == 0 {
		return 0, nil
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var updatedCount int64
	for _, id := range missingIDs {
		res, err := tx.ExecContext(
			ctx,
			`UPDATE uploads
			 SET status = 'DELETED',
			     durable = 0,
			     error_message = 'Photo file missing from server storage.',
			     updated_at = ?
			 WHERE upload_id = ? AND status = 'SERVER_VERIFIED' AND durable = 1`,
			nowStr,
			id,
		)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		updatedCount += n
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return updatedCount, nil
}

// ListDevices returns all paired devices with verified backup counts and byte totals.
func (d *DB) ListDevices(ctx context.Context) ([]Device, error) {
	if _, err := d.ReconcileMissingFiles(ctx); err != nil {
		return nil, err
	}

	rows, err := d.sql.QueryContext(
		ctx,
		`SELECT
			d.id,
			d.name,
			d.token_hash,
			d.created_at,
			d.last_seen_at,
			d.revoked_at,
			COUNT(u.upload_id) AS photo_count,
			COALESCE(SUM(COALESCE(u.actual_size_bytes, u.expected_size_bytes)), 0) AS total_bytes
		 FROM devices d
		 LEFT JOIN uploads u
		   ON u.device_id = d.id
		  AND u.status = 'SERVER_VERIFIED'
		  AND u.durable = 1
		 GROUP BY d.id, d.name, d.token_hash, d.created_at, d.last_seen_at, d.revoked_at
		 ORDER BY d.created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var dev Device
		if err := rows.Scan(
			&dev.ID,
			&dev.Name,
			&dev.TokenHash,
			&dev.CreatedAt,
			&dev.LastSeenAt,
			&dev.RevokedAt,
			&dev.PhotoCount,
			&dev.TotalBytes,
		); err != nil {
			return nil, err
		}
		devices = append(devices, dev)
	}
	return devices, rows.Err()
}

// GetServerStats returns aggregate counts of active/revoked devices and verified stored photos/bytes.
func (d *DB) GetServerStats(ctx context.Context) (ServerStats, error) {
	if _, err := d.ReconcileMissingFiles(ctx); err != nil {
		return ServerStats{}, err
	}

	var stats ServerStats
	if err := d.sql.QueryRowContext(
		ctx,
		`SELECT
			COALESCE(SUM(CASE WHEN revoked_at IS NULL THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN revoked_at IS NOT NULL THEN 1 ELSE 0 END), 0)
		 FROM devices`,
	).Scan(&stats.ActiveDevices, &stats.RevokedDevices); err != nil {
		return ServerStats{}, err
	}

	if err := d.sql.QueryRowContext(
		ctx,
		`SELECT
			COUNT(*),
			COALESCE(SUM(COALESCE(actual_size_bytes, expected_size_bytes)), 0)
		 FROM uploads
		 WHERE status = 'SERVER_VERIFIED' AND durable = 1`,
	).Scan(&stats.TotalPhotos, &stats.TotalStoredBytes); err != nil {
		return ServerStats{}, err
	}

	return stats, nil
}

// RevokeDevice marks a device as revoked. Returns true if an active device was revoked.
func (d *DB) RevokeDevice(ctx context.Context, deviceID string, now time.Time) (bool, error) {
	nowStr := now.UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(
		ctx,
		`UPDATE devices SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
		nowStr,
		deviceID,
	)
	if err != nil {
		return false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

// InitiateUploadParams holds fields for creating or deduplicating an upload record.
type InitiateUploadParams struct {
	UploadID          string
	DeviceID          string
	ClientPhotoID     string
	ExpectedSHA256    string
	ExpectedSizeBytes int64
	ContentType       string
	CapturedAt        string
	Now               time.Time
}

// InitiateUpload creates a new upload record or returns the existing one if idempotent.
func (d *DB) InitiateUpload(ctx context.Context, p InitiateUploadParams) (uploadID, status string, created bool, err error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return "", "", false, err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var (
		existingID        string
		existingSHA256    string
		existingStatus    string
		existingFinalPath sql.NullString
	)
	err = tx.QueryRowContext(
		ctx,
		`SELECT upload_id, expected_sha256, status, final_path FROM uploads WHERE device_id = ? AND client_photo_id = ?`,
		p.DeviceID,
		p.ClientPhotoID,
	).Scan(&existingID, &existingSHA256, &existingStatus, &existingFinalPath)
	if err == nil {
		if existingSHA256 != p.ExpectedSHA256 {
			return "", "", false, ErrUploadConflict
		}
		if existingStatus == "SERVER_VERIFIED" && (!existingFinalPath.Valid || !fileExistsOnDisk(d.dataDir, existingFinalPath.String)) {
			nowStr := p.Now.UTC().Format(time.RFC3339)
			_, _ = tx.ExecContext(
				ctx,
				`UPDATE uploads
				 SET status = 'DELETED',
				     durable = 0,
				     error_message = 'Photo file missing from server storage.',
				     updated_at = ?
				 WHERE upload_id = ? AND device_id = ?`,
				nowStr,
				existingID,
				p.DeviceID,
			)
			if err := tx.Commit(); err != nil {
				return "", "", false, err
			}
			return existingID, "DELETED", false, nil
		}
		return existingID, existingStatus, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", false, err
	}

	nowStr := p.Now.UTC().Format(time.RFC3339)
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO uploads (
			upload_id, device_id, client_photo_id, expected_sha256, expected_size_bytes,
			content_type, captured_at, status, durable, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'INITIATED', 0, ?, ?)`,
		p.UploadID,
		p.DeviceID,
		p.ClientPhotoID,
		p.ExpectedSHA256,
		p.ExpectedSizeBytes,
		p.ContentType,
		p.CapturedAt,
		nowStr,
		nowStr,
	)
	if err != nil {
		return "", "", false, err
	}

	if err := tx.Commit(); err != nil {
		return "", "", false, err
	}
	return p.UploadID, "INITIATED", true, nil
}

// GetUpload fetches an upload record scoped to a device.
func (d *DB) GetUpload(ctx context.Context, deviceID, uploadID string) (*Upload, error) {
	var (
		u       Upload
		durable int
	)
	err := d.sql.QueryRowContext(
		ctx,
		`SELECT upload_id, device_id, client_photo_id, expected_sha256, verified_sha256,
		        expected_size_bytes, actual_size_bytes, content_type, captured_at,
		        status, durable, final_path, error_message, created_at, updated_at
		 FROM uploads WHERE upload_id = ? AND device_id = ?`,
		uploadID,
		deviceID,
	).Scan(
		&u.UploadID,
		&u.DeviceID,
		&u.ClientPhotoID,
		&u.ExpectedSHA256,
		&u.VerifiedSHA256,
		&u.ExpectedSizeBytes,
		&u.ActualSizeBytes,
		&u.ContentType,
		&u.CapturedAt,
		&u.Status,
		&durable,
		&u.FinalPath,
		&u.ErrorMessage,
		&u.CreatedAt,
		&u.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUploadNotFound
	}
	if err != nil {
		return nil, err
	}
	u.Durable = durable != 0
	return &u, nil
}

// MarkUploadVerified updates an upload record to SERVER_VERIFIED and durable = 1.
func (d *DB) MarkUploadVerified(
	ctx context.Context,
	deviceID, uploadID, verifiedSHA256 string,
	actualSize int64,
	finalPath string,
	now time.Time,
) error {
	nowStr := now.UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(
		ctx,
		`UPDATE uploads
		 SET status = 'SERVER_VERIFIED',
		     verified_sha256 = ?,
		     actual_size_bytes = ?,
		     durable = 1,
		     final_path = ?,
		     error_message = NULL,
		     updated_at = ?
		 WHERE upload_id = ? AND device_id = ?`,
		verifiedSHA256,
		actualSize,
		finalPath,
		nowStr,
		uploadID,
		deviceID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrUploadNotFound
	}
	return nil
}

// MarkUploadDeleted updates an upload record to DELETED when its stored file is missing on disk.
func (d *DB) MarkUploadDeleted(ctx context.Context, deviceID, uploadID string, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(
		ctx,
		`UPDATE uploads
		 SET status = 'DELETED',
		     durable = 0,
		     error_message = 'Photo file missing from server storage.',
		     updated_at = ?
		 WHERE upload_id = ? AND device_id = ?`,
		nowStr,
		uploadID,
		deviceID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrUploadNotFound
	}
	return nil
}

// MarkUploadRejected updates an upload record to REJECTED with an error message.
func (d *DB) MarkUploadRejected(ctx context.Context, deviceID, uploadID, errMsg string, now time.Time) error {
	nowStr := now.UTC().Format(time.RFC3339)
	res, err := d.sql.ExecContext(
		ctx,
		`UPDATE uploads
		 SET status = 'REJECTED',
		     durable = 0,
		     error_message = ?,
		     updated_at = ?
		 WHERE upload_id = ? AND device_id = ?`,
		errMsg,
		nowStr,
		uploadID,
		deviceID,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrUploadNotFound
	}
	return nil
}
