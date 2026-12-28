package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"click-server/internal/auth"
	"click-server/internal/cliui"
	"click-server/internal/config"
	"click-server/internal/db"
	"click-server/internal/storage"
)

const maxDeviceNameRunes = 80

// InlineStatusWriter is optionally implemented by log outputs that render
// routine heartbeats in-place on a single terminal line.
type InlineStatusWriter interface {
	io.Writer
	UpdateInline(line string)
}

// Server wires HTTP routes, auth, storage, and structured request logging.
type Server struct {
	cfg         config.Config
	db          *db.DB
	store       *storage.Store
	ui          *cliui.UI
	logOut      io.Writer
	pairLimiter *auth.RateLimiter
	serverID    string
	mux         *http.ServeMux
	devMu       sync.Mutex
	devLocks    map[string]*sync.RWMutex
	healthSeq   atomic.Uint64
}

// NewServer constructs an HTTP API server.
func NewServer(
	cfg config.Config,
	database *db.DB,
	store *storage.Store,
	ui *cliui.UI,
	logOut io.Writer,
	serverID string,
) *Server {
	s := &Server{
		cfg:         cfg,
		db:          database,
		store:       store,
		ui:          ui,
		logOut:      logOut,
		pairLimiter: auth.NewRateLimiter(10, 5*time.Minute),
		serverID:    serverID,
		mux:         http.NewServeMux(),
		devLocks:    make(map[string]*sync.RWMutex),
	}
	s.routes()
	return s
}

func (s *Server) lockForDevice(deviceID string) *sync.RWMutex {
	s.devMu.Lock()
	defer s.devMu.Unlock()
	if l, ok := s.devLocks[deviceID]; ok {
		return l
	}
	l := &sync.RWMutex{}
	s.devLocks[deviceID] = l
	return l
}

// Handler returns the root HTTP handler with request logging middleware.
func (s *Server) Handler() http.Handler {
	return s.loggingMiddleware(s.mux)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)
	s.mux.HandleFunc("POST /api/v1/devices/pair", s.handlePair)

	withAuth := func(h http.HandlerFunc) http.Handler {
		return auth.BearerMiddleware(s.db, h)
	}

	s.mux.Handle("GET /api/v1/devices/me", withAuth(s.handleDeviceMe))
	s.mux.Handle("PATCH /api/v1/devices/me", withAuth(s.handleUpdateDeviceMe))
	s.mux.Handle("POST /api/v1/devices/rotate-token", withAuth(s.handleRotateToken))
	s.mux.Handle("POST /api/v1/devices/unpair", withAuth(s.handleUnpair))
	s.mux.Handle("POST /api/v1/uploads/initiate", withAuth(s.handleInitiateUpload))
	s.mux.Handle("PUT /api/v1/uploads/{uploadId}/content", withAuth(s.handleUploadContent))
	s.mux.Handle("GET /api/v1/uploads/{uploadId}", withAuth(s.handleGetUpload))
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	detail string
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{
			ResponseWriter: w,
			status:         http.StatusOK,
		}
		next.ServeHTTP(rec, r)
		if s.logOut != nil && s.ui != nil {
			isHeartbeat := r.Method == http.MethodGet &&
				(r.URL.Path == "/health" || r.URL.Path == "/api/v1/devices/me") &&
				rec.status >= 200 && rec.status < 300
			if isHeartbeat {
				if iw, ok := s.logOut.(InlineStatusWriter); ok {
					seq := s.healthSeq.Add(1)
					line := s.ui.FormatHealthTicker(start, rec.status, r.Method, r.URL.Path, time.Since(start), rec.detail, seq)
					iw.UpdateInline(line)
					return
				}
			}
			line := s.ui.FormatRequestLog(start, rec.status, r.Method, r.URL.Path, time.Since(start), rec.detail)
			fmt.Fprintln(s.logOut, line)
		}
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if sr, ok := w.(*statusRecorder); ok {
		sr.detail = "ok"
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status":        "ok",
		"serverId":      s.serverID,
		"serverName":    s.cfg.ServerName,
		"serverVersion": config.Version,
		"apiVersion":    config.APIVersion,
	})
}

type pairRequest struct {
	PairingCode string `json:"pairingCode"`
	DeviceName  string `json:"deviceName"`
	DeviceUID   string `json:"deviceUid"`
}

func (s *Server) handlePair(w http.ResponseWriter, r *http.Request) {
	ip := auth.ClientIP(r)
	if !s.pairLimiter.Allow(ip) {
		writeError(w, http.StatusTooManyRequests, "Too many pairing attempts. Try again in a few minutes.")
		return
	}

	var req pairRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON request body.")
		return
	}

	normalizedCode := auth.NormalizePairingCode(req.PairingCode)
	if normalizedCode == "" {
		writeError(w, http.StatusBadRequest, "Pairing code is required.")
		return
	}

	deviceName := normalizeDisplayDeviceName(req.DeviceName)
	if deviceName == "" {
		deviceName = "Android Device"
	}

	clientID := normalizeClientID(req.DeviceUID)
	if clientID == "" {
		clientID = normalizeClientID(r.Header.Get("X-Device-UID"))
	}

	deviceID, err := auth.GenerateDeviceID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate device identifier.")
		return
	}
	deviceToken, err := auth.GenerateDeviceToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate device token.")
		return
	}

	if clientID != "" {
		existingID, found, findErr := s.db.FindDeviceIDByClientID(r.Context(), clientID)
		if findErr != nil {
			writeError(w, http.StatusInternalServerError, "Failed to look up device identity.")
			return
		}
		if found {
			dl := s.lockForDevice(existingID)
			dl.Lock()
			defer dl.Unlock()
		}
	}

	now := time.Now().UTC()
	codeHash := auth.SHA256Hex(normalizedCode)
	tokenHash := auth.SHA256Hex(deviceToken)

	pairedDev, reconnected, err := s.db.ConsumePairingCodeAndCreateDevice(
		r.Context(),
		codeHash,
		now,
		deviceID,
		deviceName,
		clientID,
		tokenHash,
	)
	if err != nil {
		switch {
		case errors.Is(err, db.ErrInvalidPairingCode):
			writeError(w, http.StatusUnauthorized, "Invalid pairing code.")
		case errors.Is(err, db.ErrPairingCodeUsed):
			writeError(w, http.StatusConflict, "Pairing code has already been used.")
		case errors.Is(err, db.ErrPairingCodeExpired):
			writeError(w, http.StatusUnauthorized, "Pairing code has expired.")
		default:
			writeError(w, http.StatusInternalServerError, "Failed to pair device.")
		}
		return
	}

	if sr, ok := w.(*statusRecorder); ok {
		if reconnected {
			sr.detail = fmt.Sprintf("re-paired %s (%s -> photos/%s)", pairedDev.ID, pairedDev.Name, pairedDev.StorageDir)
		} else {
			sr.detail = fmt.Sprintf("paired %s (%s)", pairedDev.ID, pairedDev.Name)
		}
	}

	resp := map[string]any{
		"deviceId":      pairedDev.ID,
		"serverId":      s.serverID,
		"deviceToken":   deviceToken,
		"serverName":    s.cfg.ServerName,
		"serverVersion": config.Version,
		"apiVersion":    config.APIVersion,
		"pairedAt":      now.Format(time.RFC3339),
		"reconnected":   reconnected,
	}
	if pairedDev.StorageDir != "" {
		resp["storageDir"] = pairedDev.StorageDir
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) maybeBindDeviceClientID(r *http.Request, dev *db.Device) {
	if dev == nil || (dev.ClientID.Valid && strings.TrimSpace(dev.ClientID.String) != "") {
		return
	}
	cid := normalizeClientID(r.Header.Get("X-Device-UID"))
	if cid == "" {
		return
	}
	_ = s.db.BindDeviceClientID(r.Context(), dev.ID, cid)
}

func normalizeClientID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 8 || len(trimmed) > 128 {
		return ""
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		isValid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == ':'
		if !isValid {
			return ""
		}
	}
	return trimmed
}

func (s *Server) handleDeviceMe(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	s.maybeBindDeviceClientID(r, dev)

	if sr, ok := w.(*statusRecorder); ok {
		sr.detail = dev.Name
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":      dev.ID,
		"deviceName":    dev.Name,
		"storageDir":    dev.StorageDir,
		"serverId":      s.serverID,
		"serverName":    s.cfg.ServerName,
		"registered":    true,
		"serverVersion": config.Version,
		"apiVersion":    config.APIVersion,
		"serverTime":    time.Now().UTC().Format(time.RFC3339),
	})
}

type updateDeviceMeRequest struct {
	DeviceName string `json:"deviceName"`
}

func (s *Server) handleUpdateDeviceMe(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	s.maybeBindDeviceClientID(r, dev)

	var req updateDeviceMeRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON request body.")
		return
	}

	trimmedRaw := cleanSingleLine(req.DeviceName)
	if trimmedRaw == "" {
		writeError(w, http.StatusBadRequest, "deviceName is required.")
		return
	}
	if utf8.RuneCountInString(trimmedRaw) > maxDeviceNameRunes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("deviceName must be %d characters or fewer.", maxDeviceNameRunes))
		return
	}

	dl := s.lockForDevice(dev.ID)
	dl.Lock()
	defer dl.Unlock()

	now := time.Now().UTC()
	updatedDev, oldFolder, err := s.db.RenameDevice(r.Context(), dev.ID, trimmedRaw, false, now)
	if err != nil {
		if errors.Is(err, db.ErrDeviceNotFound) {
			writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to update device name.")
		return
	}

	if sr, ok := w.(*statusRecorder); ok {
		if oldFolder != "" && oldFolder != updatedDev.StorageDir {
			sr.detail = fmt.Sprintf("renamed %s (%s -> %s)", updatedDev.ID, oldFolder, updatedDev.StorageDir)
		} else {
			sr.detail = fmt.Sprintf("renamed %s (%s)", updatedDev.ID, updatedDev.Name)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":      updatedDev.ID,
		"deviceName":    updatedDev.Name,
		"storageDir":    updatedDev.StorageDir,
		"serverId":      s.serverID,
		"serverName":    s.cfg.ServerName,
		"registered":    true,
		"serverVersion": config.Version,
		"apiVersion":    config.APIVersion,
		"serverTime":    now.Format(time.RFC3339),
	})
}

func cleanSingleLine(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

func normalizeDisplayDeviceName(raw string) string {
	cleaned := cleanSingleLine(raw)
	if cleaned == "" {
		return ""
	}
	if utf8.RuneCountInString(cleaned) <= maxDeviceNameRunes {
		return cleaned
	}
	runes := []rune(cleaned)
	return strings.TrimSpace(string(runes[:maxDeviceNameRunes]))
}

func (s *Server) handleRotateToken(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	newToken, err := auth.GenerateDeviceToken()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to generate new device token.")
		return
	}

	now := time.Now().UTC()
	if err := s.db.RotateDeviceToken(r.Context(), dev.ID, auth.SHA256Hex(newToken), now); err != nil {
		if errors.Is(err, db.ErrDeviceNotFound) {
			writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to rotate device token.")
		return
	}

	if sr, ok := w.(*statusRecorder); ok {
		sr.detail = fmt.Sprintf("rotated token for %s", dev.ID)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deviceToken": newToken,
		"rotatedAt":   now.Format(time.RFC3339),
	})
}

func (s *Server) handleUnpair(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	revoked, err := s.db.RevokeDevice(r.Context(), dev.ID, time.Now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to unpair device.")
		return
	}
	if !revoked {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	if sr, ok := w.(*statusRecorder); ok {
		sr.detail = fmt.Sprintf("unpaired %s (%s)", dev.ID, dev.Name)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"unpaired": true,
		"deviceId": dev.ID,
	})
}

type initiateUploadRequest struct {
	ClientPhotoID string `json:"clientPhotoId"`
	SHA256        string `json:"sha256"`
	SizeBytes     int64  `json:"sizeBytes"`
	ContentType   string `json:"contentType"`
	CapturedAt    string `json:"capturedAt"`
}

func (s *Server) handleInitiateUpload(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	var req initiateUploadRequest
	if err := decodeJSONBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON request body.")
		return
	}

	clientPhotoID := strings.TrimSpace(req.ClientPhotoID)
	if clientPhotoID == "" {
		writeError(w, http.StatusBadRequest, "clientPhotoId is required.")
		return
	}

	expectedSHA := strings.ToLower(strings.TrimSpace(req.SHA256))
	if !auth.IsValidSHA256Hex(expectedSHA) {
		writeError(w, http.StatusBadRequest, "sha256 must be a 64-character hex string.")
		return
	}

	maxBytes := s.cfg.MaxUploadBytes()
	if req.SizeBytes <= 0 || req.SizeBytes > maxBytes {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("sizeBytes must be between 1 and %d bytes.", maxBytes))
		return
	}

	contentType := strings.TrimSpace(req.ContentType)
	if !strings.HasPrefix(strings.ToLower(contentType), "image/") {
		writeError(w, http.StatusBadRequest, "contentType must start with image/.")
		return
	}

	capturedAtStr := strings.TrimSpace(req.CapturedAt)
	if capturedAtStr == "" {
		writeError(w, http.StatusBadRequest, "capturedAt is required in RFC3339 format.")
		return
	}
	capturedTime, err := time.Parse(time.RFC3339Nano, capturedAtStr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "capturedAt must be a valid RFC3339 timestamp.")
		return
	}

	newUploadID, err := auth.GenerateUploadID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to allocate upload identifier.")
		return
	}

	uploadID, status, created, err := s.db.InitiateUpload(r.Context(), db.InitiateUploadParams{
		UploadID:          newUploadID,
		DeviceID:          dev.ID,
		ClientPhotoID:     clientPhotoID,
		ExpectedSHA256:    expectedSHA,
		ExpectedSizeBytes: req.SizeBytes,
		ContentType:       contentType,
		CapturedAt:        capturedTime.UTC().Format(time.RFC3339Nano),
		Now:               time.Now().UTC(),
	})
	if err != nil {
		if errors.Is(err, db.ErrUploadConflict) {
			writeError(w, http.StatusConflict, "Photo ID already initiated with a different checksum.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to initiate upload.")
		return
	}

	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, map[string]any{
		"uploadId": uploadID,
		"status":   status,
	})
}

func (s *Server) handleUploadContent(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	uploadID := strings.TrimSpace(r.PathValue("uploadId"))
	if uploadID == "" {
		writeError(w, http.StatusNotFound, "Upload not found.")
		return
	}

	dl := s.lockForDevice(dev.ID)
	dl.RLock()
	defer dl.RUnlock()

	u, err := s.db.GetUpload(r.Context(), dev.ID, uploadID)
	if err != nil {
		if errors.Is(err, db.ErrUploadNotFound) {
			writeError(w, http.StatusNotFound, "Upload not found.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load upload record.")
		return
	}

	// Idempotent retry: already verified and present on disk.
	if u.Status == "SERVER_VERIFIED" && u.Durable && u.FinalPath.Valid && storage.FileExists(u.FinalPath.String) {
		if sr, ok := w.(*statusRecorder); ok {
			sr.detail = "idempotent retry (already verified)"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"uploadId":       u.UploadID,
			"status":         u.Status,
			"verifiedSha256": u.VerifiedSHA256.String,
			"durable":        true,
		})
		return
	}

	headerSHA := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-SHA256")))
	if !auth.IsValidSHA256Hex(headerSHA) || headerSHA != strings.ToLower(u.ExpectedSHA256) {
		writeError(w, http.StatusBadRequest, "X-Content-SHA256 header is missing or does not match expected checksum.")
		return
	}

	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if contentType == "" {
		contentType = u.ContentType
	}
	if contentType == "" {
		contentType = "image/jpeg"
	}

	capturedAt, err := time.Parse(time.RFC3339Nano, u.CapturedAt)
	if err != nil {
		capturedAt = time.Now().UTC()
	}

	freshDev, err := s.db.GetDeviceByID(r.Context(), dev.ID)
	if err != nil || freshDev.RevokedAt.Valid {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	deviceDir := freshDev.StorageDir
	if !storage.IsSafeFolderSegment(deviceDir) {
		deviceDir = dev.StorageDir
	}

	maxBytes := s.cfg.MaxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	res, err := s.store.SaveVerified(
		deviceDir,
		u.UploadID,
		r.Body,
		u.ExpectedSizeBytes,
		u.ExpectedSHA256,
		maxBytes,
		contentType,
		capturedAt,
	)
	if err != nil {
		now := time.Now().UTC()
		switch {
		case errors.Is(err, storage.ErrPayloadTooLarge):
			_ = s.db.MarkUploadRejected(r.Context(), dev.ID, u.UploadID, "Upload exceeds maximum allowed size.", now)
			writeError(w, http.StatusRequestEntityTooLarge, "Upload exceeds maximum allowed size.")
		case errors.Is(err, storage.ErrSizeMismatch), errors.Is(err, storage.ErrChecksumMismatch):
			_ = s.db.MarkUploadRejected(r.Context(), dev.ID, u.UploadID, "Checksum verification failed.", now)
			writeError(w, http.StatusUnprocessableEntity, "Checksum verification failed.")
		default:
			_ = s.db.MarkUploadRejected(r.Context(), dev.ID, u.UploadID, "Failed to store uploaded file.", now)
			writeError(w, http.StatusInternalServerError, "Failed to store uploaded file.")
		}
		return
	}

	now := time.Now().UTC()
	if err := s.db.MarkUploadVerified(r.Context(), dev.ID, u.UploadID, res.SHA256Hex, res.SizeBytes, res.FinalPath, now); err != nil {
		writeError(w, http.StatusInternalServerError, "Failed to finalize upload record.")
		return
	}

	if sr, ok := w.(*statusRecorder); ok {
		sr.detail = fmt.Sprintf("verified %s -> %s", formatSize(res.SizeBytes), res.RelPath)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"uploadId":       u.UploadID,
		"status":         "SERVER_VERIFIED",
		"verifiedSha256": res.SHA256Hex,
		"durable":        true,
	})
}

func (s *Server) handleGetUpload(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	uploadID := strings.TrimSpace(r.PathValue("uploadId"))
	if uploadID == "" {
		writeError(w, http.StatusNotFound, "Upload not found.")
		return
	}

	dl := s.lockForDevice(dev.ID)
	dl.RLock()
	defer dl.RUnlock()

	u, err := s.db.GetUpload(r.Context(), dev.ID, uploadID)
	if err != nil {
		if errors.Is(err, db.ErrUploadNotFound) {
			writeError(w, http.StatusNotFound, "Upload not found.")
			return
		}
		writeError(w, http.StatusInternalServerError, "Failed to load upload record.")
		return
	}

	errMsg := ""
	if u.ErrorMessage.Valid {
		errMsg = u.ErrorMessage.String
	}

	if u.Status == "SERVER_VERIFIED" && (!u.FinalPath.Valid || !storage.FileExists(u.FinalPath.String)) {
		now := time.Now().UTC()
		_ = s.db.MarkUploadDeleted(r.Context(), dev.ID, u.UploadID, now)
		u.Status = "DELETED"
		u.Durable = false
		errMsg = "Photo file missing from server storage."
	}

	resp := map[string]any{
		"uploadId": u.UploadID,
		"status":   u.Status,
		"durable":  u.Durable,
	}
	if u.VerifiedSHA256.Valid && u.VerifiedSHA256.String != "" {
		resp["verifiedSha256"] = u.VerifiedSHA256.String
	}
	if errMsg != "" {
		resp["error"] = errMsg
	}

	writeJSON(w, http.StatusOK, resp)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1 MiB max for JSON metadata payloads
	dec := json.NewDecoder(r.Body)
	return dec.Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{
		"error": message,
	})
}

func formatSize(bytes int64) string {
	const mb = 1024 * 1024
	const kb = 1024
	if bytes >= mb {
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(mb))
	}
	if bytes >= kb {
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
	}
	return fmt.Sprintf("%d B", bytes)
}
