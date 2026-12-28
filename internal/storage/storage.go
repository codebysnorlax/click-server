package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrSizeMismatch     = errors.New("uploaded size does not match expected size")
	ErrChecksumMismatch = errors.New("uploaded checksum does not match expected sha256")
	ErrPayloadTooLarge  = errors.New("upload exceeds maximum allowed size")
)

// Store manages durable, lossless photo storage on disk.
type Store struct {
	dataDir    string
	stagingDir string
	photosDir  string
}

// NewStore initializes the storage directories under dataDir.
func NewStore(dataDir string) (*Store, error) {
	stagingDir := filepath.Join(dataDir, ".staging")
	photosDir := filepath.Join(dataDir, "photos")

	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		return nil, fmt.Errorf("create staging dir: %w", err)
	}
	if err := os.MkdirAll(photosDir, 0o755); err != nil {
		return nil, fmt.Errorf("create photos dir: %w", err)
	}

	return &Store{
		dataDir:    dataDir,
		stagingDir: stagingDir,
		photosDir:  photosDir,
	}, nil
}

// WriteResult holds the verified output of a durable write.
type WriteResult struct {
	FinalPath   string
	RelPath     string
	SHA256Hex   string
	SizeBytes   int64
}

// SanitizeDeviceSlug normalizes a device name into a safe, single-segment ASCII folder prefix.
func SanitizeDeviceSlug(name string) string {
	var b strings.Builder
	lastUnderscore := false
	for _, r := range strings.TrimSpace(name) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if isAlnum || r == '-' || r == '_' {
			if b.Len() >= 40 {
				break
			}
			b.WriteRune(r)
			lastUnderscore = (r == '_')
			continue
		}
		if !lastUnderscore && b.Len() > 0 && b.Len() < 40 {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}

	slug := strings.Trim(b.String(), "_-")
	if slug == "" || slug == "." || slug == ".." {
		return "Device"
	}
	return slug
}

// ShortDeviceID extracts a safe, compact identifier suffix from deviceID.
func ShortDeviceID(deviceID string) string {
	raw := strings.TrimPrefix(strings.TrimSpace(deviceID), "dev_")
	var b strings.Builder
	for _, r := range raw {
		isAllowed := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
		if isAllowed {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Trim(b.String(), "_-")
	if cleaned == "" {
		return "00000000"
	}
	if len(cleaned) > 8 {
		return cleaned[:8]
	}
	return cleaned
}

func fullSanitizedDeviceID(deviceID string) string {
	raw := strings.TrimPrefix(strings.TrimSpace(deviceID), "dev_")
	var b strings.Builder
	for _, r := range raw {
		isAllowed := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_'
		if isAllowed {
			b.WriteRune(r)
		}
	}
	cleaned := strings.Trim(b.String(), "_-")
	if cleaned == "" {
		return "00000000"
	}
	return cleaned
}

// ResolveUniqueDeviceFolderName builds a human-readable, collision-free folder name
// formatted as <SanitizedName>_<shortDeviceId>, disambiguating if taken already contains it.
func ResolveUniqueDeviceFolderName(deviceID, deviceName string, taken map[string]struct{}) string {
	slug := SanitizeDeviceSlug(deviceName)
	candidate := slug + "_" + ShortDeviceID(deviceID)
	if taken == nil {
		return candidate
	}
	if _, exists := taken[candidate]; !exists {
		return candidate
	}

	fullCandidate := slug + "_" + fullSanitizedDeviceID(deviceID)
	if _, exists := taken[fullCandidate]; !exists {
		return fullCandidate
	}

	for n := 2; ; n++ {
		numbered := fmt.Sprintf("%s_%d", fullCandidate, n)
		if _, exists := taken[numbered]; !exists {
			return numbered
		}
	}
}

// IsSafeFolderSegment verifies that seg is a non-empty single path segment without traversal.
func IsSafeFolderSegment(seg string) bool {
	if seg == "" || seg == "." || seg == ".." {
		return false
	}
	if strings.ContainsAny(seg, `/\`) || strings.Contains(seg, "..") {
		return false
	}
	return filepath.Base(seg) == seg
}

// SaveVerified streams body into a staging file, verifies size and SHA-256,
// fsyncs the file, atomically renames it into photos/<deviceDir>/YYYY/MM/, and fsyncs the parent dir.
func (s *Store) SaveVerified(
	deviceDir string,
	uploadID string,
	body io.Reader,
	expectedSize int64,
	expectedSHA256 string,
	maxBytes int64,
	contentType string,
	capturedAt time.Time,
) (*WriteResult, error) {
	if !IsSafeFolderSegment(deviceDir) {
		return nil, fmt.Errorf("invalid device storage folder %q", deviceDir)
	}

	partPath := filepath.Join(s.stagingDir, uploadID+".part")
	_ = os.Remove(partPath)

	partFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open staging file: %w", err)
	}

	cleanupPart := true
	defer func() {
		if partFile != nil {
			_ = partFile.Close()
		}
		if cleanupPart {
			_ = os.Remove(partPath)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(body, maxBytes+1)
	written, err := io.Copy(io.MultiWriter(partFile, hasher), limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, ErrPayloadTooLarge
		}
		return nil, fmt.Errorf("stream to staging: %w", err)
	}

	if written > maxBytes {
		return nil, ErrPayloadTooLarge
	}
	if written != expectedSize {
		return nil, ErrSizeMismatch
	}

	computedSHA := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(computedSHA, expectedSHA256) {
		return nil, ErrChecksumMismatch
	}

	if err := partFile.Sync(); err != nil {
		return nil, fmt.Errorf("fsync staging file: %w", err)
	}
	if err := partFile.Close(); err != nil {
		partFile = nil
		return nil, fmt.Errorf("close staging file: %w", err)
	}
	partFile = nil

	utcTime := capturedAt.UTC()
	destDir := filepath.Join(s.photosDir, deviceDir, utcTime.Format("2006"), utcTime.Format("01"))
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, fmt.Errorf("create photo dest dir: %w", err)
	}

	shortID := strings.TrimPrefix(uploadID, "upl_")
	if len(shortID) > 12 {
		shortID = shortID[:12]
	}
	ext := extensionForContentType(contentType)
	fileName := fmt.Sprintf("%s_%s%s", utcTime.Format("20060102_150405"), shortID, ext)
	finalPath := filepath.Join(destDir, fileName)

	if err := os.Rename(partPath, finalPath); err != nil {
		return nil, fmt.Errorf("atomic rename to final path: %w", err)
	}
	cleanupPart = false

	if err := syncDir(destDir); err != nil {
		return nil, fmt.Errorf("fsync destination dir: %w", err)
	}

	relPath, err := filepath.Rel(s.dataDir, finalPath)
	if err != nil {
		relPath = finalPath
	}

	return &WriteResult{
		FinalPath: finalPath,
		RelPath:   filepath.ToSlash(relPath),
		SHA256Hex: computedSHA,
		SizeBytes: written,
	}, nil
}

// FileExists reports whether a regular file exists at path.
func FileExists(path string) bool {
	if path == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// MoveFile moves src to dst, creating parent directories and falling back to copy+fsync+rename across filesystems.
func MoveFile(src, dst string) error {
	if filepath.Clean(src) == filepath.Clean(dst) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("create destination dir: %w", err)
	}
	if err := os.Rename(src, dst); err == nil {
		_ = syncDir(filepath.Dir(dst))
		return nil
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmpDst := dst + ".moving"
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	cleanupTmp := true
	defer func() {
		if out != nil {
			_ = out.Close()
		}
		if cleanupTmp {
			_ = os.Remove(tmpDst)
		}
	}()

	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		out = nil
		return err
	}
	out = nil

	if err := os.Rename(tmpDst, dst); err != nil {
		return err
	}
	cleanupTmp = false
	_ = syncDir(filepath.Dir(dst))
	_ = os.Remove(src)
	return nil
}

// RenameDeviceDir renames photos/<oldFolder> to photos/<newFolder> safely.
// If oldFolder does not exist yet on disk, it returns nil. If newFolder already exists,
// files under oldFolder are merged into newFolder and empty source dirs are removed.
func RenameDeviceDir(photosRoot, oldFolder, newFolder string) error {
	if !IsSafeFolderSegment(oldFolder) || !IsSafeFolderSegment(newFolder) {
		return fmt.Errorf("invalid device folder name: old=%q new=%q", oldFolder, newFolder)
	}
	if oldFolder == newFolder {
		return nil
	}
	if err := os.MkdirAll(photosRoot, 0o755); err != nil {
		return err
	}

	oldPath := filepath.Join(photosRoot, oldFolder)
	newPath := filepath.Join(photosRoot, newFolder)

	oldInfo, err := os.Stat(oldPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat old device dir: %w", err)
	}
	if !oldInfo.IsDir() {
		return fmt.Errorf("old device path %q is not a directory", oldPath)
	}

	if _, err := os.Stat(newPath); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(oldPath, newPath); err == nil {
			_ = syncDir(photosRoot)
			return nil
		}
	}

	// Fallback merge when target dir already exists or Rename failed across mounts.
	var dirs []string
	err = filepath.WalkDir(oldPath, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		rel, relErr := filepath.Rel(oldPath, p)
		if relErr != nil {
			return relErr
		}
		return MoveFile(p, filepath.Join(newPath, rel))
	})
	if err != nil {
		return fmt.Errorf("merge device dir: %w", err)
	}

	for i := len(dirs) - 1; i >= 0; i-- {
		_ = os.Remove(dirs[i])
	}
	_ = syncDir(photosRoot)
	return nil
}

// CleanupEmptyParents removes empty directories from dir upward, stopping before stopAtDir.
func CleanupEmptyParents(stopAtDir, dir string) {
	cleanStop := filepath.Clean(stopAtDir)
	cur := filepath.Clean(dir)
	for cur != cleanStop && cur != "." && cur != string(filepath.Separator) {
		rel, err := filepath.Rel(cleanStop, cur)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		cur = filepath.Dir(cur)
	}
}

func syncDir(dirPath string) error {
	dir, err := os.Open(dirPath)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func extensionForContentType(ct string) string {
	base := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
	switch base {
	case "image/jpeg", "image/jpg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/webp":
		return ".webp"
	case "image/heic":
		return ".heic"
	case "image/heif":
		return ".heif"
	case "image/dng", "image/x-adobe-dng":
		return ".dng"
	case "image/gif":
		return ".gif"
	default:
		return ".jpg"
	}
}
