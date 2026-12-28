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

	"click-server/internal/storage"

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
	StorageDir string
	ClientID   sql.NullString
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
		"PRAGMA synchronous = NORMAL;",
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
	storage_dir TEXT NOT NULL DEFAULT '',
	client_id TEXT,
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

	hasStorageDir, err := d.hasColumn(ctx, "devices", "storage_dir")
	if err != nil {
		return fmt.Errorf("inspect devices schema: %w", err)
	}
	if !hasStorageDir {
		if _, err := d.sql.ExecContext(ctx, `ALTER TABLE devices ADD COLUMN storage_dir TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add devices.storage_dir: %w", err)
		}
	}

	hasClientID, err := d.hasColumn(ctx, "devices", "client_id")
	if err != nil {
		return fmt.Errorf("inspect devices.client_id: %w", err)
	}
	if !hasClientID {
		if _, err := d.sql.ExecContext(ctx, `ALTER TABLE devices ADD COLUMN client_id TEXT`); err != nil {
			return fmt.Errorf("add devices.client_id: %w", err)
		}
	}

	if _, err := d.sql.ExecContext(
		ctx,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_devices_client_id ON devices(client_id) WHERE client_id IS NOT NULL AND client_id != ''`,
	); err != nil {
		return fmt.Errorf("create idx_devices_client_id: %w", err)
	}

	var existing string
	err = d.sql.QueryRowContext(ctx, `SELECT value FROM server_meta WHERE key = 'server_id'`).Scan(&existing)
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

	if err := d.migrateDeviceStorage(ctx); err != nil {
		return fmt.Errorf("migrate device folders: %w", err)
	}

	return nil
}

func (d *DB) hasColumn(ctx context.Context, tableName, colName string) (bool, error) {
	rows, err := d.sql.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", tableName))
	if err != nil {
		return false, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == colName {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (d *DB) migrateDeviceStorage(ctx context.Context) error {
	// 1. Ensure every device has a unique, safe storage_dir.
	devRows, err := d.sql.QueryContext(ctx, `SELECT id, name, storage_dir FROM devices ORDER BY created_at ASC, id ASC`)
	if err != nil {
		return err
	}

	type devEntry struct {
		id         string
		name       string
		storageDir string
	}
	var allDevs []devEntry
	taken := make(map[string]struct{})
	for devRows.Next() {
		var entry devEntry
		if err := devRows.Scan(&entry.id, &entry.name, &entry.storageDir); err != nil {
			_ = devRows.Close()
			return err
		}
		allDevs = append(allDevs, entry)
		if entry.storageDir != "" && storage.IsSafeFolderSegment(entry.storageDir) {
			taken[entry.storageDir] = struct{}{}
		}
	}
	if err := devRows.Err(); err != nil {
		_ = devRows.Close()
		return err
	}
	_ = devRows.Close()

	for _, entry := range allDevs {
		if entry.storageDir != "" && storage.IsSafeFolderSegment(entry.storageDir) {
			continue
		}
		resolved := storage.ResolveUniqueDeviceFolderName(entry.id, entry.name, taken)
		taken[resolved] = struct{}{}
		if _, err := d.sql.ExecContext(ctx, `UPDATE devices SET storage_dir = ? WHERE id = ?`, resolved, entry.id); err != nil {
			return err
		}
	}

	if strings.TrimSpace(d.dataDir) == "" {
		return nil
	}

	// 2. Migrate any existing verified uploads into photos/<storageDir>/YYYY/MM/.
	upRows, err := d.sql.QueryContext(
		ctx,
		`SELECT u.upload_id, u.captured_at, u.final_path, d.storage_dir
		 FROM uploads u
		 JOIN devices d ON d.id = u.device_id
		 WHERE u.status = 'SERVER_VERIFIED' AND u.durable = 1 AND u.final_path IS NOT NULL`,
	)
	if err != nil {
		return err
	}

	type legacyUpload struct {
		uploadID   string
		capturedAt string
		finalPath  string
		storageDir string
	}
	var candidates []legacyUpload
	for upRows.Next() {
		var (
			item      legacyUpload
			finalPath sql.NullString
		)
		if err := upRows.Scan(&item.uploadID, &item.capturedAt, &finalPath, &item.storageDir); err != nil {
			_ = upRows.Close()
			return err
		}
		if finalPath.Valid && strings.TrimSpace(finalPath.String) != "" && storage.IsSafeFolderSegment(item.storageDir) {
			item.finalPath = finalPath.String
			candidates = append(candidates, item)
		}
	}
	if err := upRows.Err(); err != nil {
		_ = upRows.Close()
		return err
	}
	_ = upRows.Close()

	if len(candidates) == 0 {
		return nil
	}

	photosRoot := filepath.Clean(filepath.Join(d.dataDir, "photos"))
	for _, item := range candidates {
		srcPath := strings.TrimSpace(item.finalPath)
		if !filepath.IsAbs(srcPath) {
			srcPath = filepath.Join(d.dataDir, srcPath)
		}
		srcPath = filepath.Clean(srcPath)

		rel, relErr := filepath.Rel(photosRoot, srcPath)
		if relErr != nil {
			continue
		}
		slashRel := filepath.ToSlash(rel)
		if strings.HasPrefix(slashRel, "..") {
			continue
		}
		if slashRel == item.storageDir || strings.HasPrefix(slashRel, item.storageDir+"/") {
			continue
		}

		yearMonthParts := strings.Split(slashRel, "/")
		var yyyy, mm string
		if len(yearMonthParts) >= 3 && len(yearMonthParts[0]) == 4 && len(yearMonthParts[1]) == 2 {
			yyyy, mm = yearMonthParts[0], yearMonthParts[1]
		} else {
			t, parseErr := time.Parse(time.RFC3339Nano, item.capturedAt)
			if parseErr != nil {
				t = time.Now().UTC()
			}
			t = t.UTC()
			yyyy, mm = t.Format("2006"), t.Format("01")
		}

		dstPath := filepath.Join(photosRoot, item.storageDir, yyyy, mm, filepath.Base(srcPath))
		if storage.FileExists(srcPath) {
			if err := storage.MoveFile(srcPath, dstPath); err != nil {
				return fmt.Errorf("move legacy photo %s: %w", item.uploadID, err)
			}
			storage.CleanupEmptyParents(photosRoot, filepath.Dir(srcPath))
			if _, err := d.sql.ExecContext(ctx, `UPDATE uploads SET final_path = ? WHERE upload_id = ?`, dstPath, item.uploadID); err != nil {
				return err
			}
		} else if storage.FileExists(dstPath) {
			if _, err := d.sql.ExecContext(ctx, `UPDATE uploads SET final_path = ? WHERE upload_id = ?`, dstPath, item.uploadID); err != nil {
				return err
			}
		}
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

// FindDeviceIDByClientID returns the existing device ID associated with clientID, if any.
func (d *DB) FindDeviceIDByClientID(ctx context.Context, clientID string) (string, bool, error) {
	trimmed := strings.TrimSpace(clientID)
	if trimmed == "" {
		return "", false, nil
	}
	var id string
	err := d.sql.QueryRowContext(ctx, `SELECT id FROM devices WHERE client_id = ?`, trimmed).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}

// BindDeviceClientID associates a clientID with deviceID if neither already has a conflicting binding.
func (d *DB) BindDeviceClientID(ctx context.Context, deviceID, clientID string) error {
	trimmed := strings.TrimSpace(clientID)
	if trimmed == "" || strings.TrimSpace(deviceID) == "" {
		return nil
	}

	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var currentClientID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT client_id FROM devices WHERE id = ?`, deviceID).Scan(&currentClientID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if currentClientID.Valid && strings.TrimSpace(currentClientID.String) != "" {
		return nil
	}

	var ownerID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM devices WHERE client_id = ?`, trimmed).Scan(&ownerID)
	if err == nil && ownerID != deviceID {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	if _, err := tx.ExecContext(ctx, `UPDATE devices SET client_id = ? WHERE id = ?`, trimmed, deviceID); err != nil {
		return err
	}
	return tx.Commit()
}

func collectTakenStorageDirsTx(ctx context.Context, tx *sql.Tx, excludeDeviceID string) (map[string]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `SELECT storage_dir FROM devices WHERE id != ? AND storage_dir != ''`, excludeDeviceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	taken := make(map[string]struct{})
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			return nil, err
		}
		taken[dir] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return taken, nil
}

func (d *DB) moveDeviceStorageTx(
	ctx context.Context,
	tx *sql.Tx,
	deviceID, oldStorageDir, newStorageDir, nowStr string,
) (movedOnDisk bool, revert func(), err error) {
	revert = func() {}
	if strings.TrimSpace(d.dataDir) == "" || oldStorageDir == "" || oldStorageDir == newStorageDir {
		return false, revert, nil
	}

	photosRoot := filepath.Clean(filepath.Join(d.dataDir, "photos"))
	if err := storage.RenameDeviceDir(photosRoot, oldStorageDir, newStorageDir); err != nil {
		return false, revert, err
	}
	revert = func() {
		_ = storage.RenameDeviceDir(photosRoot, newStorageDir, oldStorageDir)
	}

	upRows, err := tx.QueryContext(
		ctx,
		`SELECT upload_id, final_path FROM uploads WHERE device_id = ? AND final_path IS NOT NULL`,
		deviceID,
	)
	if err != nil {
		revert()
		return false, func() {}, err
	}

	type pathUpdate struct {
		uploadID  string
		finalPath string
	}
	var pathUpdates []pathUpdate
	for upRows.Next() {
		var (
			uID   string
			fPath sql.NullString
		)
		if scanErr := upRows.Scan(&uID, &fPath); scanErr != nil {
			_ = upRows.Close()
			revert()
			return false, func() {}, scanErr
		}
		if fPath.Valid && strings.TrimSpace(fPath.String) != "" {
			pathUpdates = append(pathUpdates, pathUpdate{uploadID: uID, finalPath: fPath.String})
		}
	}
	if err := upRows.Err(); err != nil {
		_ = upRows.Close()
		revert()
		return false, func() {}, err
	}
	_ = upRows.Close()

	oldDirAbs := filepath.Clean(filepath.Join(photosRoot, oldStorageDir))
	newDirAbs := filepath.Clean(filepath.Join(photosRoot, newStorageDir))
	for _, item := range pathUpdates {
		origPath := strings.TrimSpace(item.finalPath)
		isAbs := filepath.IsAbs(origPath)
		absPath := origPath
		if !isAbs {
			absPath = filepath.Join(d.dataDir, origPath)
		}
		absPath = filepath.Clean(absPath)

		rel, relErr := filepath.Rel(oldDirAbs, absPath)
		if relErr != nil {
			continue
		}
		slashRel := filepath.ToSlash(rel)
		if slashRel == "." || strings.HasPrefix(slashRel, "..") {
			continue
		}

		updatedPath := filepath.Join(newDirAbs, rel)
		if !isAbs {
			updatedPath = filepath.Join("photos", newStorageDir, rel)
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE uploads SET final_path = ?, updated_at = ? WHERE upload_id = ?`,
			updatedPath,
			nowStr,
			item.uploadID,
		); err != nil {
			revert()
			return false, func() {}, err
		}
	}

	return true, revert, nil
}

// ConsumePairingCodeAndCreateDevice atomically validates and marks a pairing code used,
// then creates a new device or reactivates the matching persistent clientID device in its same folder.
func (d *DB) ConsumePairingCodeAndCreateDevice(
	ctx context.Context,
	codeHash string,
	now time.Time,
	deviceID, deviceName, clientID, tokenHash string,
) (*Device, bool, error) {
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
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
		return nil, false, ErrInvalidPairingCode
	}
	if err != nil {
		return nil, false, err
	}

	if usedAt.Valid {
		return nil, false, ErrPairingCodeUsed
	}

	expiresAt, err := time.Parse(time.RFC3339, expiresRaw)
	if err != nil {
		return nil, false, fmt.Errorf("parse pairing expiry: %w", err)
	}
	if !now.UTC().Before(expiresAt) {
		return nil, false, ErrPairingCodeExpired
	}

	trimmedClientID := strings.TrimSpace(clientID)
	var existing Device
	reconnected := false
	if trimmedClientID != "" {
		err = tx.QueryRowContext(
			ctx,
			`SELECT id, name, storage_dir, client_id, token_hash, created_at, last_seen_at, revoked_at FROM devices WHERE client_id = ?`,
			trimmedClientID,
		).Scan(&existing.ID, &existing.Name, &existing.StorageDir, &existing.ClientID, &existing.TokenHash, &existing.CreatedAt, &existing.LastSeenAt, &existing.RevokedAt)
		if err == nil {
			reconnected = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
	}

	effectiveID := deviceID
	if reconnected {
		effectiveID = existing.ID
	}

	nowStr := now.UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(
		ctx,
		`UPDATE pairing_codes SET used_at = ?, used_by_device_id = ? WHERE id = ? AND used_at IS NULL`,
		nowStr,
		effectiveID,
		pairingID,
	)
	if err != nil {
		return nil, false, err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if rows != 1 {
		return nil, false, ErrPairingCodeUsed
	}

	if reconnected {
		takenDirs, err := collectTakenStorageDirsTx(ctx, tx, existing.ID)
		if err != nil {
			return nil, false, err
		}

		newStorageDir := existing.StorageDir
		if newStorageDir == "" || !storage.IsSafeFolderSegment(newStorageDir) || existing.Name != deviceName {
			newStorageDir = storage.ResolveUniqueDeviceFolderName(existing.ID, deviceName, takenDirs)
		}

		_, revertDiskMove, err := d.moveDeviceStorageTx(ctx, tx, existing.ID, existing.StorageDir, newStorageDir, nowStr)
		if err != nil {
			return nil, false, err
		}

		if _, err := tx.ExecContext(
			ctx,
			`UPDATE devices
			 SET name = ?, storage_dir = ?, token_hash = ?, last_seen_at = ?, revoked_at = NULL
			 WHERE id = ?`,
			deviceName,
			newStorageDir,
			tokenHash,
			nowStr,
			existing.ID,
		); err != nil {
			revertDiskMove()
			return nil, false, err
		}

		if err := tx.Commit(); err != nil {
			revertDiskMove()
			return nil, false, err
		}

		existing.Name = deviceName
		existing.StorageDir = newStorageDir
		existing.TokenHash = tokenHash
		existing.LastSeenAt = nowStr
		existing.RevokedAt = sql.NullString{}
		return &existing, true, nil
	}

	takenDirs, err := collectTakenStorageDirsTx(ctx, tx, "")
	if err != nil {
		return nil, false, err
	}
	storageDir := storage.ResolveUniqueDeviceFolderName(deviceID, deviceName, takenDirs)

	var nullClientID sql.NullString
	if trimmedClientID != "" {
		nullClientID = sql.NullString{String: trimmedClientID, Valid: true}
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO devices (id, name, storage_dir, client_id, token_hash, created_at, last_seen_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		deviceID,
		deviceName,
		storageDir,
		nullClientID,
		tokenHash,
		nowStr,
		nowStr,
	)
	if err != nil {
		return nil, false, err
	}

	if err := tx.Commit(); err != nil {
		return nil, false, err
	}

	return &Device{
		ID:         deviceID,
		Name:       deviceName,
		StorageDir: storageDir,
		ClientID:   nullClientID,
		TokenHash:  tokenHash,
		CreatedAt:  nowStr,
		LastSeenAt: nowStr,
	}, false, nil
}

const lastSeenUpdateInterval = 30 * time.Second

func shouldUpdateLastSeen(lastSeenRaw string, now time.Time) bool {
	trimmed := strings.TrimSpace(lastSeenRaw)
	if trimmed == "" {
		return true
	}
	parsed, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return true
	}
	return now.Sub(parsed) > lastSeenUpdateInterval
}

// AuthenticateDevice looks up an active device by token_hash and updates last_seen_at
// at most once per 30 seconds to avoid unnecessary SQLite writes on frequent pings.
func (d *DB) AuthenticateDevice(ctx context.Context, tokenHash string, now time.Time) (*Device, error) {
	var dev Device
	err := d.sql.QueryRowContext(
		ctx,
		`SELECT id, name, storage_dir, client_id, token_hash, created_at, last_seen_at, revoked_at FROM devices WHERE token_hash = ? AND revoked_at IS NULL`,
		tokenHash,
	).Scan(&dev.ID, &dev.Name, &dev.StorageDir, &dev.ClientID, &dev.TokenHash, &dev.CreatedAt, &dev.LastSeenAt, &dev.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	if err != nil {
		return nil, err
	}

	if !shouldUpdateLastSeen(dev.LastSeenAt, now) {
		return &dev, nil
	}

	nowStr := now.UTC().Format(time.RFC3339)
	_, err = d.sql.ExecContext(ctx, `UPDATE devices SET last_seen_at = ? WHERE id = ?`, nowStr, dev.ID)
	if err != nil {
		return nil, err
	}
	dev.LastSeenAt = nowStr
	return &dev, nil
}

// GetDeviceByID fetches a device record by ID.
func (d *DB) GetDeviceByID(ctx context.Context, deviceID string) (*Device, error) {
	var dev Device
	err := d.sql.QueryRowContext(
		ctx,
		`SELECT id, name, storage_dir, client_id, token_hash, created_at, last_seen_at, revoked_at FROM devices WHERE id = ?`,
		deviceID,
	).Scan(&dev.ID, &dev.Name, &dev.StorageDir, &dev.ClientID, &dev.TokenHash, &dev.CreatedAt, &dev.LastSeenAt, &dev.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDeviceNotFound
	}
	if err != nil {
		return nil, err
	}
	return &dev, nil
}

// RenameDevice updates a device's display name and safely renames its per-device photo directory
// and stored upload final_path records in a serialized SQLite transaction.
func (d *DB) RenameDevice(
	ctx context.Context,
	deviceID, newName string,
	allowRevoked bool,
	now time.Time,
) (*Device, string, error) {
	trimmedName := strings.TrimSpace(newName)
	if trimmedName == "" {
		return nil, "", errors.New("device name cannot be empty")
	}

	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	defer func() {
		_ = tx.Rollback()
	}()

	var dev Device
	err = tx.QueryRowContext(
		ctx,
		`SELECT id, name, storage_dir, client_id, token_hash, created_at, last_seen_at, revoked_at FROM devices WHERE id = ?`,
		deviceID,
	).Scan(&dev.ID, &dev.Name, &dev.StorageDir, &dev.ClientID, &dev.TokenHash, &dev.CreatedAt, &dev.LastSeenAt, &dev.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrDeviceNotFound
	}
	if err != nil {
		return nil, "", err
	}
	if !allowRevoked && dev.RevokedAt.Valid {
		return nil, "", ErrDeviceNotFound
	}

	takenDirs, err := collectTakenStorageDirsTx(ctx, tx, deviceID)
	if err != nil {
		return nil, "", err
	}

	oldStorageDir := dev.StorageDir
	newStorageDir := storage.ResolveUniqueDeviceFolderName(dev.ID, trimmedName, takenDirs)
	nowStr := now.UTC().Format(time.RFC3339)

	_, revertDiskMove, err := d.moveDeviceStorageTx(ctx, tx, deviceID, oldStorageDir, newStorageDir, nowStr)
	if err != nil {
		return nil, "", err
	}

	nextLastSeen := dev.LastSeenAt
	if !dev.RevokedAt.Valid {
		nextLastSeen = nowStr
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE devices SET name = ?, storage_dir = ?, last_seen_at = ? WHERE id = ?`,
		trimmedName,
		newStorageDir,
		nextLastSeen,
		deviceID,
	); err != nil {
		revertDiskMove()
		return nil, "", err
	}

	if err := tx.Commit(); err != nil {
		revertDiskMove()
		return nil, "", err
	}

	dev.Name = trimmedName
	dev.StorageDir = newStorageDir
	dev.LastSeenAt = nextLastSeen
	return &dev, oldStorageDir, nil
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
			d.storage_dir,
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
		 GROUP BY d.id, d.name, d.storage_dir, d.token_hash, d.created_at, d.last_seen_at, d.revoked_at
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
			&dev.StorageDir,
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
