package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"click-server/internal/auth"
	"click-server/internal/cliui"
	"click-server/internal/config"
	"click-server/internal/db"
	"click-server/internal/httpapi"
	"click-server/internal/storage"
)

type testEnv struct {
	dataDir string
	db      *db.DB
	store   *storage.Store
	srv     *httpapi.Server
	handler http.Handler
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dataDir := t.TempDir()
	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	store, err := storage.NewStore(dataDir)
	if err != nil {
		t.Fatalf("storage.NewStore: %v", err)
	}

	serverID, err := database.GetServerID(context.Background())
	if err != nil {
		t.Fatalf("GetServerID: %v", err)
	}

	cfg := config.Config{
		Addr:        ":0",
		DataDir:     dataDir,
		ServerName:  "Test Click Server",
		MaxUploadMB: 10,
	}
	ui := cliui.New()
	srv := httpapi.NewServer(cfg, database, store, ui, io.Discard, serverID)

	return &testEnv{
		dataDir: dataDir,
		db:      database,
		store:   store,
		srv:     srv,
		handler: srv.Handler(),
	}
}

func (e *testEnv) createPairingCode(t *testing.T, ttl time.Duration) string {
	t.Helper()
	display, normalized, err := auth.GeneratePairingCode()
	if err != nil {
		t.Fatalf("GeneratePairingCode: %v", err)
	}
	pairID, err := auth.GeneratePairingID()
	if err != nil {
		t.Fatalf("GeneratePairingID: %v", err)
	}
	now := time.Now().UTC()
	if err := e.db.CreatePairingCode(context.Background(), pairID, auth.SHA256Hex(normalized), now, now.Add(ttl)); err != nil {
		t.Fatalf("CreatePairingCode: %v", err)
	}
	return display
}

func (e *testEnv) doJSON(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("json.Marshal: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	req.RemoteAddr = "192.168.1.50:12345"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func (e *testEnv) pairTestDevice(t *testing.T, name string) (deviceID, token string) {
	t.Helper()
	code := e.createPairingCode(t, 10*time.Minute)
	rec := e.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
		"pairingCode": code,
		"deviceName":  name,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("pair failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		DeviceID    string `json:"deviceId"`
		DeviceToken string `json:"deviceToken"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal pair response: %v", err)
	}
	return resp.DeviceID, resp.DeviceToken
}

func TestPairingLifecycleAndRateLimit(t *testing.T) {
	env := newTestEnv(t)

	// 1. Pairing code creation & normalization (both XXXX-XXXX and lowercase without hyphen)
	code := env.createPairingCode(t, 10*time.Minute)
	noHyphenLower := strings.ToLower(strings.ReplaceAll(code, "-", ""))

	rec := env.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
		"pairingCode": " " + noHyphenLower + " ",
		"deviceName":  "Pixel 9",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid normalized code, got %d: %s", rec.Code, rec.Body.String())
	}

	var pairResp struct {
		DeviceID    string `json:"deviceId"`
		ServerID    string `json:"serverId"`
		DeviceToken string `json:"deviceToken"`
		ServerName  string `json:"serverName"`
		APIVersion  string `json:"apiVersion"`
		PairedAt    string `json:"pairedAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pairResp); err != nil {
		t.Fatalf("unmarshal pairResp: %v", err)
	}
	if !strings.HasPrefix(pairResp.DeviceID, "dev_") || len(pairResp.DeviceToken) != 64 {
		t.Fatalf("unexpected deviceId/token: %+v", pairResp)
	}

	// 2. Single-use rejection
	reuseRec := env.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
		"pairingCode": code,
		"deviceName":  "Pixel 9",
	})
	if reuseRec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on reused code, got %d: %s", reuseRec.Code, reuseRec.Body.String())
	}

	// 3. Expired code rejection
	expiredCode := env.createPairingCode(t, -1*time.Minute)
	expRec := env.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
		"pairingCode": expiredCode,
		"deviceName":  "Pixel 9",
	})
	if expRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on expired code, got %d: %s", expRec.Code, expRec.Body.String())
	}

	// 4. Rate limiting on /api/v1/devices/pair (10 attempts / 5 min per IP; 3 already made from 192.168.1.50)
	for i := 0; i < 7; i++ {
		r := env.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
			"pairingCode": "ZZZZ-ZZZZ",
			"deviceName":  "Brute",
		})
		if r.Code == http.StatusTooManyRequests {
			t.Fatalf("rate limited too early at attempt %d", i+4)
		}
	}
	limitedRec := env.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
		"pairingCode": "ZZZZ-ZZZZ",
		"deviceName":  "Brute",
	})
	if limitedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 11th attempt, got %d: %s", limitedRec.Code, limitedRec.Body.String())
	}
}

func TestDeviceMeValidInvalidAndRevoked(t *testing.T) {
	env := newTestEnv(t)
	deviceID, token := env.pairTestDevice(t, "Galaxy S24")

	// Valid token
	rec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for valid token, got %d: %s", rec.Code, rec.Body.String())
	}
	var meResp struct {
		DeviceID      string `json:"deviceId"`
		DeviceName    string `json:"deviceName"`
		Registered    bool   `json:"registered"`
		ServerVersion string `json:"serverVersion"`
		APIVersion    string `json:"apiVersion"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &meResp); err != nil {
		t.Fatalf("unmarshal me: %v", err)
	}
	if meResp.DeviceID != deviceID || meResp.DeviceName != "Galaxy S24" || !meResp.Registered || meResp.ServerVersion != config.Version || meResp.APIVersion != config.APIVersion {
		t.Fatalf("unexpected /devices/me response: %+v", meResp)
	}

	// Invalid token
	badRec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", strings.Repeat("a", 64), nil)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token, got %d", badRec.Code)
	}

	// Revoke device -> token must fail with 401
	revoked, err := env.db.RevokeDevice(context.Background(), deviceID, time.Now().UTC())
	if err != nil || !revoked {
		t.Fatalf("RevokeDevice failed: revoked=%v err=%v", revoked, err)
	}
	revokedRec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", token, nil)
	if revokedRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked device token, got %d", revokedRec.Code)
	}
}

func TestRotateDeviceToken(t *testing.T) {
	env := newTestEnv(t)
	_, oldToken := env.pairTestDevice(t, "OnePlus 12")

	rotRec := env.doJSON(t, http.MethodPost, "/api/v1/devices/rotate-token", oldToken, nil)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("rotate-token failed: %d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotResp struct {
		DeviceToken string `json:"deviceToken"`
		RotatedAt   string `json:"rotatedAt"`
	}
	if err := json.Unmarshal(rotRec.Body.Bytes(), &rotResp); err != nil {
		t.Fatalf("unmarshal rotate: %v", err)
	}
	if len(rotResp.DeviceToken) != 64 || rotResp.DeviceToken == oldToken {
		t.Fatalf("expected new 64-char token, got %q", rotResp.DeviceToken)
	}

	// Old token immediately returns 401
	oldRec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", oldToken, nil)
	if oldRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for old token after rotation, got %d", oldRec.Code)
	}

	// New token succeeds
	newRec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", rotResp.DeviceToken, nil)
	if newRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for new token, got %d: %s", newRec.Code, newRec.Body.String())
	}
}

func TestFullUploadFlowAndIdempotency(t *testing.T) {
	env := newTestEnv(t)
	_, token := env.pairTestDevice(t, "Pixel 8 Pro")

	photoBytes := []byte("FAKE_JPEG_HEADER_0123456789_LOSSLESS_PAYLOAD_TEST")
	sum := sha256.Sum256(photoBytes)
	expectedSHA := hex.EncodeToString(sum[:])

	initPayload := map[string]any{
		"clientPhotoId": "photo_001",
		"sha256":        expectedSHA,
		"sizeBytes":     len(photoBytes),
		"contentType":   "image/jpeg",
		"capturedAt":    "2026-12-28T09:15:30Z",
	}

	// 1. Initiate upload -> 201
	initRec := env.doJSON(t, http.MethodPost, "/api/v1/uploads/initiate", token, initPayload)
	if initRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 on initiate, got %d: %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		UploadID string `json:"uploadId"`
		Status   string `json:"status"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initiate: %v", err)
	}
	if !strings.HasPrefix(initResp.UploadID, "upl_") || initResp.Status != "INITIATED" {
		t.Fatalf("unexpected initiate response: %+v", initResp)
	}

	// Idempotent initiate -> 200 with same uploadId
	initAgain := env.doJSON(t, http.MethodPost, "/api/v1/uploads/initiate", token, initPayload)
	if initAgain.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent initiate, got %d", initAgain.Code)
	}

	// 2. PUT /content
	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(photoBytes))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "image/jpeg")
	putReq.Header.Set("X-Content-SHA256", expectedSHA)
	putRec := httptest.NewRecorder()
	env.handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on PUT content, got %d: %s", putRec.Code, putRec.Body.String())
	}
	var putResp struct {
		UploadID       string `json:"uploadId"`
		Status         string `json:"status"`
		VerifiedSHA256 string `json:"verifiedSha256"`
		Durable        bool   `json:"durable"`
	}
	if err := json.Unmarshal(putRec.Body.Bytes(), &putResp); err != nil {
		t.Fatalf("unmarshal PUT response: %v", err)
	}
	if putResp.Status != "SERVER_VERIFIED" || !putResp.Durable || putResp.VerifiedSHA256 != expectedSHA {
		t.Fatalf("unexpected PUT response: %+v", putResp)
	}

	// 3. Verify byte-for-byte file on disk under photos/2026/12/
	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 stored photo in photos/2026/12/, got %v (err=%v)", matches, err)
	}
	storedBytes, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !bytes.Equal(storedBytes, photoBytes) {
		t.Fatalf("stored bytes do not match original bytes")
	}

	// 4. Idempotent retry of PUT /content
	retryReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(photoBytes))
	retryReq.Header.Set("Authorization", "Bearer "+token)
	retryReq.Header.Set("Content-Type", "image/jpeg")
	retryReq.Header.Set("X-Content-SHA256", expectedSHA)
	retryRec := httptest.NewRecorder()
	env.handler.ServeHTTP(retryRec, retryReq)
	if retryRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent PUT retry, got %d: %s", retryRec.Code, retryRec.Body.String())
	}

	// 5. GET /api/v1/uploads/{uploadId}
	getRec := env.doJSON(t, http.MethodGet, "/api/v1/uploads/"+initResp.UploadID, token, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET upload, got %d: %s", getRec.Code, getRec.Body.String())
	}
	var getResp struct {
		UploadID       string `json:"uploadId"`
		Status         string `json:"status"`
		VerifiedSHA256 string `json:"verifiedSha256"`
		Durable        bool   `json:"durable"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("unmarshal GET upload: %v", err)
	}
	if getResp.Status != "SERVER_VERIFIED" || !getResp.Durable || getResp.VerifiedSHA256 != expectedSHA {
		t.Fatalf("unexpected GET upload response: %+v", getResp)
	}
}

func TestChecksumMismatchCleansStagingAndLeavesPhotosEmpty(t *testing.T) {
	env := newTestEnv(t)
	_, token := env.pairTestDevice(t, "Pixel 8")

	expectedBytes := []byte("ORIGINAL_PHOTO_DATA_12345")
	corruptedBytes := []byte("CORRUPTED_PHOTO_DATA_1234")
	sum := sha256.Sum256(expectedBytes)
	expectedSHA := hex.EncodeToString(sum[:])

	initRec := env.doJSON(t, http.MethodPost, "/api/v1/uploads/initiate", token, map[string]any{
		"clientPhotoId": "photo_corrupt",
		"sha256":        expectedSHA,
		"sizeBytes":     len(expectedBytes),
		"contentType":   "image/jpeg",
		"capturedAt":    "2026-12-28T10:00:00Z",
	})
	if initRec.Code != http.StatusCreated {
		t.Fatalf("initiate failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initiate: %v", err)
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(corruptedBytes))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "image/jpeg")
	putReq.Header.Set("X-Content-SHA256", expectedSHA)
	putRec := httptest.NewRecorder()
	env.handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("expected 422 on checksum mismatch, got %d: %s", putRec.Code, putRec.Body.String())
	}

	// Ensure .staging is empty
	stagingEntries, err := os.ReadDir(filepath.Join(env.dataDir, ".staging"))
	if err != nil {
		t.Fatalf("ReadDir .staging: %v", err)
	}
	if len(stagingEntries) != 0 {
		t.Fatalf("expected .staging to be empty after mismatch, found %d entries", len(stagingEntries))
	}

	// Ensure photos/ has nothing written
	photoEntries, err := os.ReadDir(filepath.Join(env.dataDir, "photos"))
	if err != nil {
		t.Fatalf("ReadDir photos: %v", err)
	}
	if len(photoEntries) != 0 {
		t.Fatalf("expected photos/ to be empty after mismatch, found %d entries", len(photoEntries))
	}

	// Status should be REJECTED
	getRec := env.doJSON(t, http.MethodGet, "/api/v1/uploads/"+initResp.UploadID, token, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET upload, got %d", getRec.Code)
	}
	var getResp struct {
		Status  string `json:"status"`
		Durable bool   `json:"durable"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("unmarshal GET upload: %v", err)
	}
	if getResp.Status != "REJECTED" || getResp.Durable || getResp.Error == "" {
		t.Fatalf("expected REJECTED upload status, got %+v", getResp)
	}
}

func TestUnpairDevicePreservesPhotos(t *testing.T) {
	env := newTestEnv(t)
	deviceID, token := env.pairTestDevice(t, "Pixel 9 Pro")

	photoBytes := []byte("UNPAIR_PRESERVE_TEST_BYTES_1234567890")
	sum := sha256.Sum256(photoBytes)
	expectedSHA := hex.EncodeToString(sum[:])

	initRec := env.doJSON(t, http.MethodPost, "/api/v1/uploads/initiate", token, map[string]any{
		"clientPhotoId": "photo_unpair_001",
		"sha256":        expectedSHA,
		"sizeBytes":     len(photoBytes),
		"contentType":   "image/jpeg",
		"capturedAt":    "2026-12-28T11:20:00Z",
	})
	if initRec.Code != http.StatusCreated {
		t.Fatalf("initiate failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initiate: %v", err)
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(photoBytes))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "image/jpeg")
	putReq.Header.Set("X-Content-SHA256", expectedSHA)
	putRec := httptest.NewRecorder()
	env.handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT content failed: %d %s", putRec.Code, putRec.Body.String())
	}

	// Verify per-device and server stats before unpair.
	devicesBefore, err := env.db.ListDevices(context.Background())
	if err != nil || len(devicesBefore) != 1 {
		t.Fatalf("ListDevices before unpair: len=%d err=%v", len(devicesBefore), err)
	}
	if devicesBefore[0].PhotoCount != 1 || devicesBefore[0].TotalBytes != int64(len(photoBytes)) {
		t.Fatalf("unexpected device stats before unpair: %+v", devicesBefore[0])
	}

	// Call POST /api/v1/devices/unpair.
	unpairRec := env.doJSON(t, http.MethodPost, "/api/v1/devices/unpair", token, nil)
	if unpairRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on unpair, got %d: %s", unpairRec.Code, unpairRec.Body.String())
	}
	var unpairResp struct {
		Unpaired bool   `json:"unpaired"`
		DeviceID string `json:"deviceId"`
	}
	if err := json.Unmarshal(unpairRec.Body.Bytes(), &unpairResp); err != nil {
		t.Fatalf("unmarshal unpair response: %v", err)
	}
	if !unpairResp.Unpaired || unpairResp.DeviceID != deviceID {
		t.Fatalf("unexpected unpair response: %+v", unpairResp)
	}

	// Subsequent authenticated calls must immediately fail with 401.
	meRec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", token, nil)
	if meRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after unpair, got %d", meRec.Code)
	}

	// Stored file and server stats remain intact.
	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 preserved photo on disk, got %v (err=%v)", matches, err)
	}
	stats, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats: %v", err)
	}
	if stats.ActiveDevices != 0 || stats.RevokedDevices != 1 || stats.TotalPhotos != 1 || stats.TotalStoredBytes != int64(len(photoBytes)) {
		t.Fatalf("unexpected stats after unpair: %+v", stats)
	}
}

func TestManualFileDeleteUpdatesStatsAndDevices(t *testing.T) {
	env := newTestEnv(t)
	_, token := env.pairTestDevice(t, "Pixel 9")

	photoBytes := []byte("MANUAL_DELETE_RECONCILE_BYTES_123456789")
	sum := sha256.Sum256(photoBytes)
	expectedSHA := hex.EncodeToString(sum[:])

	initRec := env.doJSON(t, http.MethodPost, "/api/v1/uploads/initiate", token, map[string]any{
		"clientPhotoId": "photo_manual_delete_001",
		"sha256":        expectedSHA,
		"sizeBytes":     len(photoBytes),
		"contentType":   "image/jpeg",
		"capturedAt":    "2026-12-28T14:00:00Z",
	})
	if initRec.Code != http.StatusCreated {
		t.Fatalf("initiate failed: %d %s", initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initiate: %v", err)
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(photoBytes))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "image/jpeg")
	putReq.Header.Set("X-Content-SHA256", expectedSHA)
	putRec := httptest.NewRecorder()
	env.handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT content failed: %d %s", putRec.Code, putRec.Body.String())
	}

	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 stored photo on disk, got %v (err=%v)", matches, err)
	}

	// Manually delete the stored photo from disk.
	if err := os.Remove(matches[0]); err != nil {
		t.Fatalf("remove stored photo: %v", err)
	}

	// Both GetServerStats and ListDevices should immediately reflect 0 stored photos and 0 bytes.
	stats, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats after file delete: %v", err)
	}
	if stats.TotalPhotos != 0 || stats.TotalStoredBytes != 0 {
		t.Fatalf("expected 0 photos and 0 bytes after delete, got %+v", stats)
	}

	devices, err := env.db.ListDevices(context.Background())
	if err != nil || len(devices) != 1 {
		t.Fatalf("ListDevices after file delete: len=%d err=%v", len(devices), err)
	}
	if devices[0].PhotoCount != 0 || devices[0].TotalBytes != 0 {
		t.Fatalf("expected device counts 0 after delete, got %+v", devices[0])
	}

	// GET /uploads/{id} should report non-durable DELETED status rather than stale SERVER_VERIFIED.
	getRec := env.doJSON(t, http.MethodGet, "/api/v1/uploads/"+initResp.UploadID, token, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET upload, got %d", getRec.Code)
	}
	var getResp struct {
		Status  string `json:"status"`
		Durable bool   `json:"durable"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("unmarshal GET upload: %v", err)
	}
	if getResp.Status != "DELETED" || getResp.Durable {
		t.Fatalf("expected DELETED non-durable status after file delete, got %+v", getResp)
	}

	// Re-uploading the same photo restores it on disk and updates counts back to 1.
	rePutReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(photoBytes))
	rePutReq.Header.Set("Authorization", "Bearer "+token)
	rePutReq.Header.Set("Content-Type", "image/jpeg")
	rePutReq.Header.Set("X-Content-SHA256", expectedSHA)
	rePutRec := httptest.NewRecorder()
	env.handler.ServeHTTP(rePutRec, rePutReq)
	if rePutRec.Code != http.StatusOK {
		t.Fatalf("re-upload PUT content failed: %d %s", rePutRec.Code, rePutRec.Body.String())
	}

	statsAfter, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats after re-upload: %v", err)
	}
	if statsAfter.TotalPhotos != 1 || statsAfter.TotalStoredBytes != int64(len(photoBytes)) {
		t.Fatalf("expected 1 photo restored after re-upload, got %+v", statsAfter)
	}
}
