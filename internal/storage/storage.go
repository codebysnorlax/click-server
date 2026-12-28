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

// SaveVerified streams body into a staging file, verifies size and SHA-256,
// fsyncs the file, atomically renames it into photos/YYYY/MM/, and fsyncs the parent dir.
func (s *Store) SaveVerified(
	uploadID string,
	body io.Reader,
	expectedSize int64,
	expectedSHA256 string,
	maxBytes int64,
	contentType string,
	capturedAt time.Time,
) (*WriteResult, error) {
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
	destDir := filepath.Join(s.photosDir, utcTime.Format("2006"), utcTime.Format("01"))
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
