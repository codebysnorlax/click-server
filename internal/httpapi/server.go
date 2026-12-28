package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"click-server/internal/auth"
	"click-server/internal/cliui"
	"click-server/internal/config"
	"click-server/internal/db"
	"click-server/internal/storage"
)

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
	}
	s.routes()
	return s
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
			line := s.ui.FormatRequestLog(start, rec.status, r.Method, r.URL.Path, time.Since(start), rec.detail)
			fmt.Fprintln(s.logOut, line)
		}
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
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

	deviceName := strings.TrimSpace(req.DeviceName)
	if deviceName == "" {
		deviceName = "Android Device"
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

	now := time.Now().UTC()
	codeHash := auth.SHA256Hex(normalizedCode)
	tokenHash := auth.SHA256Hex(deviceToken)

	err = s.db.ConsumePairingCodeAndCreateDevice(r.Context(), codeHash, now, deviceID, deviceName, tokenHash)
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
		sr.detail = fmt.Sprintf("paired %s (%s)", deviceID, deviceName)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":      deviceID,
		"serverId":      s.serverID,
		"deviceToken":   deviceToken,
		"serverName":    s.cfg.ServerName,
		"serverVersion": config.Version,
		"apiVersion":    config.APIVersion,
		"pairedAt":      now.Format(time.RFC3339),
	})
}

func (s *Server) handleDeviceMe(w http.ResponseWriter, r *http.Request) {
	dev, ok := auth.DeviceFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid or revoked device token.")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"deviceId":      dev.ID,
		"deviceName":    dev.Name,
		"serverId":      s.serverID,
		"serverName":    s.cfg.ServerName,
		"registered":    true,
		"serverVersion": config.Version,
		"apiVersion":    config.APIVersion,
		"serverTime":    time.Now().UTC().Format(time.RFC3339),
	})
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

	maxBytes := s.cfg.MaxUploadBytes()
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)

	res, err := s.store.SaveVerified(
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
