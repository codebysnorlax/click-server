package httpapi_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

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
	deviceID, token := env.pairTestDevice(t, "Pixel 8 Pro")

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

	// 3. Verify byte-for-byte file on disk under photos/<deviceFolder>/2026/12/
	expectedFolder := "Pixel_8_Pro_" + storage.ShortDeviceID(deviceID)
	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", expectedFolder, "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 stored photo in photos/%s/2026/12/, got %v (err=%v)", expectedFolder, matches, err)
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

	// Stored file and server stats remain intact under the device folder.
	expectedFolder := "Pixel_9_Pro_" + storage.ShortDeviceID(deviceID)
	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", expectedFolder, "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 preserved photo on disk in %s, got %v (err=%v)", expectedFolder, matches, err)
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
	deviceID, token := env.pairTestDevice(t, "Pixel 9")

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

	expectedFolder := "Pixel_9_" + storage.ShortDeviceID(deviceID)
	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", expectedFolder, "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected 1 stored photo on disk in %s, got %v (err=%v)", expectedFolder, matches, err)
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

func (e *testEnv) uploadTestPhoto(t *testing.T, token, clientPhotoID, capturedAt string, payload []byte) string {
	t.Helper()
	sum := sha256.Sum256(payload)
	expectedSHA := hex.EncodeToString(sum[:])

	initRec := e.doJSON(t, http.MethodPost, "/api/v1/uploads/initiate", token, map[string]any{
		"clientPhotoId": clientPhotoID,
		"sha256":        expectedSHA,
		"sizeBytes":     len(payload),
		"contentType":   "image/jpeg",
		"capturedAt":    capturedAt,
	})
	if initRec.Code != http.StatusCreated && initRec.Code != http.StatusOK {
		t.Fatalf("initiate %s failed: %d %s", clientPhotoID, initRec.Code, initRec.Body.String())
	}
	var initResp struct {
		UploadID string `json:"uploadId"`
	}
	if err := json.Unmarshal(initRec.Body.Bytes(), &initResp); err != nil {
		t.Fatalf("unmarshal initiate: %v", err)
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+initResp.UploadID+"/content", bytes.NewReader(payload))
	putReq.Header.Set("Authorization", "Bearer "+token)
	putReq.Header.Set("Content-Type", "image/jpeg")
	putReq.Header.Set("X-Content-SHA256", expectedSHA)
	putRec := httptest.NewRecorder()
	e.handler.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT content %s failed: %d %s", clientPhotoID, putRec.Code, putRec.Body.String())
	}
	return initResp.UploadID
}

func TestSameDeviceNameSeparateFolders(t *testing.T) {
	env := newTestEnv(t)

	devA, tokenA := env.pairTestDevice(t, "Pixel 8")
	devB, tokenB := env.pairTestDevice(t, "Pixel 8")
	if devA == devB {
		t.Fatalf("expected distinct device IDs, both got %s", devA)
	}

	bytesA := []byte("USER_A_PIXEL_8_PHOTO_PAYLOAD_001")
	bytesB := []byte("USER_B_PIXEL_8_PHOTO_PAYLOAD_002")

	env.uploadTestPhoto(t, tokenA, "same_name_photo", "2026-12-28T15:00:00Z", bytesA)
	env.uploadTestPhoto(t, tokenB, "same_name_photo", "2026-12-28T15:00:00Z", bytesB)

	folderA := "Pixel_8_" + storage.ShortDeviceID(devA)
	folderB := "Pixel_8_" + storage.ShortDeviceID(devB)
	if folderA == folderB {
		t.Fatalf("expected distinct folders for same-named devices, both got %s", folderA)
	}

	matchesA, err := filepath.Glob(filepath.Join(env.dataDir, "photos", folderA, "2026", "12", "*.jpg"))
	if err != nil || len(matchesA) != 1 {
		t.Fatalf("expected 1 photo in folderA %s, got %v (err=%v)", folderA, matchesA, err)
	}
	matchesB, err := filepath.Glob(filepath.Join(env.dataDir, "photos", folderB, "2026", "12", "*.jpg"))
	if err != nil || len(matchesB) != 1 {
		t.Fatalf("expected 1 photo in folderB %s, got %v (err=%v)", folderB, matchesB, err)
	}

	gotA, _ := os.ReadFile(matchesA[0])
	gotB, _ := os.ReadFile(matchesB[0])
	if !bytes.Equal(gotA, bytesA) || !bytes.Equal(gotB, bytesB) {
		t.Fatalf("photo contents mismatched or cross-contaminated between device folders")
	}

	// Shared legacy path photos/2026/ must not exist.
	if _, err := os.Stat(filepath.Join(env.dataDir, "photos", "2026")); !os.IsNotExist(err) {
		t.Fatalf("expected no flat photos/2026/ directory")
	}

	stats, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats: %v", err)
	}
	if stats.ActiveDevices != 2 || stats.TotalPhotos != 2 {
		t.Fatalf("expected 2 active devices and 2 total photos, got %+v", stats)
	}
}

func TestDeviceRenameSanitizationCollisionAndPathSync(t *testing.T) {
	env := newTestEnv(t)

	// 1. Unsafe characters / path traversal in initial device name are safely sanitized.
	dev1, token1 := env.pairTestDevice(t, "../../evil/My:Phone*?")
	dev2, token2 := env.pairTestDevice(t, "Second Phone")

	// Rename dev2 BEFORE any photos exist on disk (missing old dir case).
	emptyRenameRec := env.doJSON(t, http.MethodPatch, "/api/v1/devices/me", token2, map[string]string{
		"deviceName": "   ",
	})
	if emptyRenameRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty deviceName, got %d", emptyRenameRec.Code)
	}

	preUploadRename := env.doJSON(t, http.MethodPatch, "/api/v1/devices/me", token2, map[string]string{
		"deviceName": "Backup Tablet",
	})
	if preUploadRename.Code != http.StatusOK {
		t.Fatalf("expected 200 on pre-upload rename, got %d: %s", preUploadRename.Code, preUploadRename.Body.String())
	}

	// 2. Upload photo from dev1 -> lands in sanitized folder under photos/.
	photo1 := []byte("RENAME_FLOW_PHOTO_1_BYTES_AABBCCDD")
	uploadID1 := env.uploadTestPhoto(t, token1, "rename_p1", "2026-12-28T16:10:00Z", photo1)

	oldFolder1 := "evil_My_Phone_" + storage.ShortDeviceID(dev1)
	oldMatches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", oldFolder1, "2026", "12", "*.jpg"))
	if err != nil || len(oldMatches) != 1 {
		t.Fatalf("expected photo in sanitized folder %s, got %v (err=%v)", oldFolder1, oldMatches, err)
	}

	// 3. Rename dev1 to "Backup Tablet" (same display name as dev2!) -> folders stay separate.
	renameRec := env.doJSON(t, http.MethodPatch, "/api/v1/devices/me", token1, map[string]string{
		"deviceName": "Backup Tablet",
	})
	if renameRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on PATCH /devices/me, got %d: %s", renameRec.Code, renameRec.Body.String())
	}
	var renameResp struct {
		DeviceName string `json:"deviceName"`
		StorageDir string `json:"storageDir"`
	}
	if err := json.Unmarshal(renameRec.Body.Bytes(), &renameResp); err != nil {
		t.Fatalf("unmarshal rename response: %v", err)
	}
	expectedNewFolder1 := "Backup_Tablet_" + storage.ShortDeviceID(dev1)
	if renameResp.DeviceName != "Backup Tablet" || renameResp.StorageDir != expectedNewFolder1 {
		t.Fatalf("unexpected rename response: %+v", renameResp)
	}

	// Old folder must be removed; photo must exist at new folder; idempotent PUT + GET must still succeed.
	if _, err := os.Stat(filepath.Join(env.dataDir, "photos", oldFolder1)); !os.IsNotExist(err) {
		t.Fatalf("expected old folder %s to be moved away", oldFolder1)
	}
	newMatches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", expectedNewFolder1, "2026", "12", "*.jpg"))
	if err != nil || len(newMatches) != 1 {
		t.Fatalf("expected moved photo in %s, got %v (err=%v)", expectedNewFolder1, newMatches, err)
	}
	movedBytes, _ := os.ReadFile(newMatches[0])
	if !bytes.Equal(movedBytes, photo1) {
		t.Fatalf("moved photo bytes corrupted")
	}

	// Upload from dev2 (also "Backup Tablet") goes to its own separate folder.
	photo2 := []byte("RENAME_FLOW_PHOTO_2_BYTES_EEFF0011")
	env.uploadTestPhoto(t, token2, "rename_p2", "2026-12-28T16:15:00Z", photo2)
	expectedFolder2 := "Backup_Tablet_" + storage.ShortDeviceID(dev2)
	dev2Matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", expectedFolder2, "2026", "12", "*.jpg"))
	if err != nil || len(dev2Matches) != 1 {
		t.Fatalf("expected dev2 photo in %s, got %v (err=%v)", expectedFolder2, dev2Matches, err)
	}

	// Subsequent upload from dev1 goes directly into the new folder, and stats stay 2.
	env.uploadTestPhoto(t, token1, "rename_p1_second", "2026-12-28T16:20:00Z", []byte("SECOND_PHOTO_AFTER_RENAME"))
	dev1AfterMatches, _ := filepath.Glob(filepath.Join(env.dataDir, "photos", expectedNewFolder1, "2026", "12", "*.jpg"))
	if len(dev1AfterMatches) != 2 {
		t.Fatalf("expected 2 photos in renamed dev1 folder %s, got %d", expectedNewFolder1, len(dev1AfterMatches))
	}

	// GET /uploads/{id} on the moved photo remains SERVER_VERIFIED + durable.
	getRec := env.doJSON(t, http.MethodGet, "/api/v1/uploads/"+uploadID1, token1, nil)
	if getRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on GET moved upload, got %d", getRec.Code)
	}
	var getResp struct {
		Status  string `json:"status"`
		Durable bool   `json:"durable"`
	}
	_ = json.Unmarshal(getRec.Body.Bytes(), &getResp)
	if getResp.Status != "SERVER_VERIFIED" || !getResp.Durable {
		t.Fatalf("expected SERVER_VERIFIED durable after rename, got %+v", getResp)
	}

	stats, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats: %v", err)
	}
	if stats.TotalPhotos != 3 {
		t.Fatalf("expected 3 total photos across both renamed devices, got %+v", stats)
	}
}

func TestLegacyPhotosAutoMigrateOnStartup(t *testing.T) {
	dataDir := t.TempDir()
	legacyDir := filepath.Join(dataDir, "photos", "2026", "11")
	if err := os.MkdirAll(legacyDir, 0o755); err != nil {
		t.Fatalf("MkdirAll legacy dir: %v", err)
	}

	legacyFileA := filepath.Join(legacyDir, "20261105_120000_aaaaaaaaaaaa.jpg")
	legacyFileB := filepath.Join(legacyDir, "20261105_120001_bbbbbbbbbbbb.jpg")
	bytesA := []byte("LEGACY_PHOTO_DEVICE_A_DATA")
	bytesB := []byte("LEGACY_PHOTO_DEVICE_B_DATA")
	if err := os.WriteFile(legacyFileA, bytesA, 0o644); err != nil {
		t.Fatalf("write legacyFileA: %v", err)
	}
	if err := os.WriteFile(legacyFileB, bytesB, 0o644); err != nil {
		t.Fatalf("write legacyFileB: %v", err)
	}

	// Build a pre-storage_dir SQLite database matching v1.0.5 schema.
	rawDB, err := sql.Open("sqlite", filepath.Join(dataDir, "click.db"))
	if err != nil {
		t.Fatalf("sql.Open raw sqlite: %v", err)
	}
	legacySchema := `
CREATE TABLE server_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE pairing_codes (id TEXT PRIMARY KEY, code_hash TEXT NOT NULL UNIQUE, created_at TEXT NOT NULL, expires_at TEXT NOT NULL, used_at TEXT, used_by_device_id TEXT);
CREATE TABLE devices (id TEXT PRIMARY KEY, name TEXT NOT NULL, token_hash TEXT NOT NULL UNIQUE, created_at TEXT NOT NULL, last_seen_at TEXT NOT NULL, revoked_at TEXT);
CREATE TABLE uploads (upload_id TEXT PRIMARY KEY, device_id TEXT NOT NULL REFERENCES devices(id), client_photo_id TEXT NOT NULL, expected_sha256 TEXT NOT NULL, verified_sha256 TEXT, expected_size_bytes INTEGER NOT NULL, actual_size_bytes INTEGER, content_type TEXT NOT NULL, captured_at TEXT NOT NULL, status TEXT NOT NULL, durable INTEGER NOT NULL DEFAULT 0, final_path TEXT, error_message TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL, UNIQUE(device_id, client_photo_id));
INSERT INTO server_meta (key, value) VALUES ('server_id', 'srv_legacy1234567890');
INSERT INTO devices (id, name, token_hash, created_at, last_seen_at) VALUES
  ('dev_1111222233334444', 'Shared Name', 'tokhash_a', '2026-11-05T10:00:00Z', '2026-11-05T10:00:00Z'),
  ('dev_5555666677778888', 'Shared Name', 'tokhash_b', '2026-11-05T10:01:00Z', '2026-11-05T10:01:00Z');
`
	if _, err := rawDB.Exec(legacySchema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("exec legacy schema: %v", err)
	}
	sumA := sha256.Sum256(bytesA)
	sumB := sha256.Sum256(bytesB)
	_, err = rawDB.Exec(
		`INSERT INTO uploads (upload_id, device_id, client_photo_id, expected_sha256, verified_sha256, expected_size_bytes, actual_size_bytes, content_type, captured_at, status, durable, final_path, created_at, updated_at) VALUES
		 ('upl_aaaaaaaaaaaaaaaaaaaaaaaa', 'dev_1111222233334444', 'c1', ?, ?, ?, ?, 'image/jpeg', '2026-11-05T12:00:00Z', 'SERVER_VERIFIED', 1, ?, '2026-11-05T12:00:00Z', '2026-11-05T12:00:00Z'),
		 ('upl_bbbbbbbbbbbbbbbbbbbbbbbb', 'dev_5555666677778888', 'c2', ?, ?, ?, ?, 'image/jpeg', '2026-11-05T12:00:01Z', 'SERVER_VERIFIED', 1, ?, '2026-11-05T12:00:01Z', '2026-11-05T12:00:01Z')`,
		hex.EncodeToString(sumA[:]), hex.EncodeToString(sumA[:]), len(bytesA), len(bytesA), legacyFileA,
		hex.EncodeToString(sumB[:]), hex.EncodeToString(sumB[:]), len(bytesB), len(bytesB), legacyFileB,
	)
	_ = rawDB.Close()
	if err != nil {
		t.Fatalf("insert legacy uploads: %v", err)
	}

	// Opening via db.Open must auto-migrate devices.storage_dir and move legacy photos cleanly.
	migratedDB, err := db.Open(dataDir)
	if err != nil {
		t.Fatalf("db.Open migrate: %v", err)
	}
	defer migratedDB.Close()

	// Empty legacy tree photos/2026 should have been cleaned up.
	if _, err := os.Stat(filepath.Join(dataDir, "photos", "2026")); !os.IsNotExist(err) {
		t.Fatalf("expected legacy photos/2026 tree to be cleaned up after migration")
	}

	wantFileA := filepath.Join(dataDir, "photos", "Shared_Name_11112222", "2026", "11", filepath.Base(legacyFileA))
	wantFileB := filepath.Join(dataDir, "photos", "Shared_Name_55556666", "2026", "11", filepath.Base(legacyFileB))
	gotA, err := os.ReadFile(wantFileA)
	if err != nil || !bytes.Equal(gotA, bytesA) {
		t.Fatalf("expected migrated file A at %s: err=%v", wantFileA, err)
	}
	gotB, err := os.ReadFile(wantFileB)
	if err != nil || !bytes.Equal(gotB, bytesB) {
		t.Fatalf("expected migrated file B at %s: err=%v", wantFileB, err)
	}

	stats, err := migratedDB.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats after migration: %v", err)
	}
	if stats.TotalPhotos != 2 || stats.TotalStoredBytes != int64(len(bytesA)+len(bytesB)) {
		t.Fatalf("expected 2 migrated photos intact in stats, got %+v", stats)
	}

	devs, err := migratedDB.ListDevices(context.Background())
	if err != nil || len(devs) != 2 {
		t.Fatalf("ListDevices after migration: len=%d err=%v", len(devs), err)
	}
	for _, d := range devs {
		if d.PhotoCount != 1 || !strings.HasPrefix(d.StorageDir, "Shared_Name_") {
			t.Fatalf("unexpected migrated device row: %+v", d)
		}
	}
}

func TestConcurrentUploadsAndDeviceRename(t *testing.T) {
	env := newTestEnv(t)
	deviceID, token := env.pairTestDevice(t, "Concurrent Phone")

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			payload := []byte("CONCURRENT_UPLOAD_TEST_" + strings.Repeat(string(rune('A'+idx)), 128))
			sum := sha256.Sum256(payload)
			sha := hex.EncodeToString(sum[:])
			cid := "conc_" + string(rune('0'+idx))

			reqBody, _ := json.Marshal(map[string]any{
				"clientPhotoId": cid,
				"sha256":        sha,
				"sizeBytes":     len(payload),
				"contentType":   "image/jpeg",
				"capturedAt":    "2026-12-28T17:00:00Z",
			})
			initReq := httptest.NewRequest(http.MethodPost, "/api/v1/uploads/initiate", bytes.NewReader(reqBody))
			initReq.Header.Set("Authorization", "Bearer "+token)
			initReq.Header.Set("Content-Type", "application/json")
			initRec := httptest.NewRecorder()
			env.handler.ServeHTTP(initRec, initReq)
			if initRec.Code != http.StatusCreated {
				t.Errorf("concurrent initiate %d failed: %d %s", idx, initRec.Code, initRec.Body.String())
				return
			}
			var ir struct {
				UploadID string `json:"uploadId"`
			}
			_ = json.Unmarshal(initRec.Body.Bytes(), &ir)

			putReq := httptest.NewRequest(http.MethodPut, "/api/v1/uploads/"+ir.UploadID+"/content", bytes.NewReader(payload))
			putReq.Header.Set("Authorization", "Bearer "+token)
			putReq.Header.Set("Content-Type", "image/jpeg")
			putReq.Header.Set("X-Content-SHA256", sha)
			putRec := httptest.NewRecorder()
			env.handler.ServeHTTP(putRec, putReq)
			if putRec.Code != http.StatusOK {
				t.Errorf("concurrent PUT %d failed: %d %s", idx, putRec.Code, putRec.Body.String())
			}
		}()
	}

	// Rename midway concurrently with uploads.
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(2 * time.Millisecond)
		body, _ := json.Marshal(map[string]string{"deviceName": "Renamed Concurrent"})
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/devices/me", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("concurrent PATCH /devices/me failed: %d %s", rec.Code, rec.Body.String())
		}
	}()

	wg.Wait()

	finalFolder := "Renamed_Concurrent_" + storage.ShortDeviceID(deviceID)
	matches, err := filepath.Glob(filepath.Join(env.dataDir, "photos", finalFolder, "2026", "12", "*.jpg"))
	if err != nil || len(matches) != 6 {
		t.Fatalf("expected all 6 concurrent photos in final folder %s, got %d (%v, err=%v)", finalFolder, len(matches), matches, err)
	}

	oldFolder := "Concurrent_Phone_" + storage.ShortDeviceID(deviceID)
	if _, err := os.Stat(filepath.Join(env.dataDir, "photos", oldFolder)); !os.IsNotExist(err) {
		t.Fatalf("expected old folder %s not to exist after concurrent rename", oldFolder)
	}

	stats, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats: %v", err)
	}
	if stats.TotalPhotos != 6 {
		t.Fatalf("expected 6 verified photos in DB, got %+v", stats)
	}
}

func TestHeartbeatRequestsUseInlineUpdaterAndErrorsLogNormally(t *testing.T) {
	dataDir := t.TempDir()
	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	defer database.Close()

	store, err := storage.NewStore(dataDir)
	if err != nil {
		t.Fatalf("storage.NewStore: %v", err)
	}
	serverID, err := database.GetServerID(context.Background())
	if err != nil {
		t.Fatalf("GetServerID: %v", err)
	}

	var logBuf bytes.Buffer
	liveOut := cliui.NewLiveWriter(&logBuf, true)
	ui := &cliui.UI{}
	cfg := config.Config{
		Addr:        ":0",
		DataDir:     dataDir,
		ServerName:  "Inline Log Server",
		MaxUploadMB: 10,
	}
	srv := httpapi.NewServer(cfg, database, store, ui, liveOut, serverID)
	handler := srv.Handler()

	// Pair a test device (logged as a normal line).
	codeDisplay, codeNorm, _ := auth.GeneratePairingCode()
	pairID, _ := auth.GeneratePairingID()
	now := time.Now().UTC()
	_ = database.CreatePairingCode(context.Background(), pairID, auth.SHA256Hex(codeNorm), now, now.Add(10*time.Minute))

	pairBody, _ := json.Marshal(map[string]string{
		"pairingCode": codeDisplay,
		"deviceName":  "Pixel 9",
	})
	pairReq := httptest.NewRequest(http.MethodPost, "/api/v1/devices/pair", bytes.NewReader(pairBody))
	pairReq.RemoteAddr = "192.168.1.99:5555"
	pairRec := httptest.NewRecorder()
	handler.ServeHTTP(pairRec, pairReq)
	if pairRec.Code != http.StatusOK {
		t.Fatalf("pair failed: %d", pairRec.Code)
	}
	var pairResp struct {
		DeviceToken string `json:"deviceToken"`
	}
	_ = json.Unmarshal(pairRec.Body.Bytes(), &pairResp)

	// Send repeated 200 heartbeats (/health and /api/v1/devices/me).
	newlinesBefore := strings.Count(logBuf.String(), "\n")
	for i := 0; i < 3; i++ {
		hReq := httptest.NewRequest(http.MethodGet, "/health", nil)
		hRec := httptest.NewRecorder()
		handler.ServeHTTP(hRec, hReq)
		if hRec.Code != http.StatusOK {
			t.Fatalf("health failed: %d", hRec.Code)
		}

		meReq := httptest.NewRequest(http.MethodGet, "/api/v1/devices/me", nil)
		meReq.Header.Set("Authorization", "Bearer "+pairResp.DeviceToken)
		meRec := httptest.NewRecorder()
		handler.ServeHTTP(meRec, meReq)
		if meRec.Code != http.StatusOK {
			t.Fatalf("devices/me failed: %d", meRec.Code)
		}
	}

	outAfterHeartbeats := logBuf.String()
	if strings.Count(outAfterHeartbeats, "\n") != newlinesBefore {
		t.Fatalf("expected 0 extra newlines for 200 heartbeat requests, got output:\n%q", outAfterHeartbeats)
	}
	if !strings.Contains(outAfterHeartbeats, "\r\033[2K") || !strings.Contains(outAfterHeartbeats, "Pixel 9") || !strings.Contains(outAfterHeartbeats, "#6") {
		t.Fatalf("expected inline health ticker output with device name and seq #6, got:\n%q", outAfterHeartbeats)
	}

	// An unauthorized GET /api/v1/devices/me (401) must still scroll into the log normally.
	badReq := httptest.NewRequest(http.MethodGet, "/api/v1/devices/me", nil)
	badReq.Header.Set("Authorization", "Bearer "+strings.Repeat("0", 64))
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad token, got %d", badRec.Code)
	}

	outAfterErr := logBuf.String()
	if strings.Count(outAfterErr, "\n") != newlinesBefore+1 {
		t.Fatalf("expected 401 error to append 1 scrolling log line, got:\n%q", outAfterErr)
	}
	if !strings.Contains(outAfterErr, "401") {
		t.Fatalf("expected 401 status in log output, got:\n%q", outAfterErr)
	}
}

func (e *testEnv) pairTestDeviceWithUID(t *testing.T, name, deviceUID string) (deviceID, token, storageDir string, reconnected bool) {
	t.Helper()
	code := e.createPairingCode(t, 10*time.Minute)
	rec := e.doJSON(t, http.MethodPost, "/api/v1/devices/pair", "", map[string]string{
		"pairingCode": code,
		"deviceName":  name,
		"deviceUid":   deviceUID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("pair with UID failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		DeviceID    string `json:"deviceId"`
		DeviceToken string `json:"deviceToken"`
		StorageDir  string `json:"storageDir"`
		Reconnected bool   `json:"reconnected"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal pairWithUID response: %v", err)
	}
	return resp.DeviceID, resp.DeviceToken, resp.StorageDir, resp.Reconnected
}

func TestSameDeviceRevokeAndReconnectReusesSameFolder(t *testing.T) {
	env := newTestEnv(t)

	const uidAlpha = "and_alpha_1111222233334444"
	const uidBeta = "and_beta_5555666677778888"

	dev1, token1, folder1, re1 := env.pairTestDeviceWithUID(t, "Pixel 8", uidAlpha)
	if re1 {
		t.Fatalf("expected initial pair reconnected=false")
	}
	env.uploadTestPhoto(t, token1, "p1", "2026-12-28T20:00:00Z", []byte("DEV1_PHOTO_BEFORE_REVOKE"))

	// Different device with the exact same display name must get a different folder.
	dev2, token2, folder2, _ := env.pairTestDeviceWithUID(t, "Pixel 8", uidBeta)
	if dev1 == dev2 || folder1 == folder2 {
		t.Fatalf("expected distinct device IDs and folders for different devices: dev1=%s(%s), dev2=%s(%s)", dev1, folder1, dev2, folder2)
	}
	env.uploadTestPhoto(t, token2, "p1", "2026-12-28T20:01:00Z", []byte("DEV2_PHOTO_ISOLATED"))

	// Revoke Device 1 on the server.
	revoked, err := env.db.RevokeDevice(context.Background(), dev1, time.Now().UTC())
	if err != nil || !revoked {
		t.Fatalf("RevokeDevice failed: revoked=%v err=%v", revoked, err)
	}
	if rec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", token1, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for revoked token1, got %d", rec.Code)
	}

	// Same physical Device 1 re-pairs -> MUST reuse exact same deviceId & folder, with new token.
	reDev1, newToken1, reFolder1, re2 := env.pairTestDeviceWithUID(t, "Pixel 8", uidAlpha)
	if !re2 || reDev1 != dev1 || reFolder1 != folder1 {
		t.Fatalf("expected re-pair to reuse dev=%s folder=%s reconnected=true, got dev=%s folder=%s reconnected=%v",
			dev1, folder1, reDev1, reFolder1, re2)
	}
	if newToken1 == token1 {
		t.Fatalf("expected brand-new deviceToken on reconnect")
	}
	if rec := env.doJSON(t, http.MethodGet, "/api/v1/devices/me", token1, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old token1 must stay rejected after reconnect, got %d", rec.Code)
	}

	// New upload from re-paired Device 1 lands in the exact same folder alongside p1.
	env.uploadTestPhoto(t, newToken1, "p2", "2026-12-28T20:05:00Z", []byte("DEV1_PHOTO_AFTER_REVOKE"))

	dev1Photos, err := filepath.Glob(filepath.Join(env.dataDir, "photos", folder1, "2026", "12", "*.jpg"))
	if err != nil || len(dev1Photos) != 2 {
		t.Fatalf("expected 2 photos in same folder %s, got %d (%v, err=%v)", folder1, len(dev1Photos), dev1Photos, err)
	}
	dev2Photos, err := filepath.Glob(filepath.Join(env.dataDir, "photos", folder2, "2026", "12", "*.jpg"))
	if err != nil || len(dev2Photos) != 1 {
		t.Fatalf("expected 1 photo in folder2 %s, got %d (%v, err=%v)", folder2, len(dev2Photos), dev2Photos, err)
	}

	// Only 2 top-level device folders inside photos/ (zero extra folder created).
	photoDirs, err := os.ReadDir(filepath.Join(env.dataDir, "photos"))
	if err != nil || len(photoDirs) != 2 {
		t.Fatalf("expected exactly 2 folders in photos/, got %d", len(photoDirs))
	}

	// ListDevices shows 2 clean active entries (no duplicate revoked row for dev1).
	devs, err := env.db.ListDevices(context.Background())
	if err != nil || len(devs) != 2 {
		t.Fatalf("expected 2 device rows total, got %d (err=%v)", len(devs), err)
	}
	for _, d := range devs {
		if d.RevokedAt.Valid {
			t.Fatalf("expected zero revoked rows after dev1 reconnected, got %+v", d)
		}
	}

	// Device 1 unpairs itself and re-pairs with a changed name -> still stays one unified folder (no split).
	unpairRec := env.doJSON(t, http.MethodPost, "/api/v1/devices/unpair", newToken1, nil)
	if unpairRec.Code != http.StatusOK {
		t.Fatalf("unpair failed: %d %s", unpairRec.Code, unpairRec.Body.String())
	}
	reDev1Renamed, tok3, renamedFolder1, re3 := env.pairTestDeviceWithUID(t, "Pixel 8 Renamed", uidAlpha)
	if !re3 || reDev1Renamed != dev1 {
		t.Fatalf("expected same deviceId %s on rename reconnect, got %s (re=%v)", dev1, reDev1Renamed, re3)
	}
	env.uploadTestPhoto(t, tok3, "p3", "2026-12-28T20:10:00Z", []byte("DEV1_PHOTO_AFTER_UNPAIR_RENAME"))

	if _, err := os.Stat(filepath.Join(env.dataDir, "photos", folder1)); !os.IsNotExist(err) {
		t.Fatalf("expected old folder %s to be replaced by %s", folder1, renamedFolder1)
	}
	unifiedPhotos, err := filepath.Glob(filepath.Join(env.dataDir, "photos", renamedFolder1, "2026", "12", "*.jpg"))
	if err != nil || len(unifiedPhotos) != 3 {
		t.Fatalf("expected all 3 dev1 photos unified in %s, got %d (err=%v)", renamedFolder1, len(unifiedPhotos), err)
	}

	stats, err := env.db.GetServerStats(context.Background())
	if err != nil {
		t.Fatalf("GetServerStats: %v", err)
	}
	if stats.ActiveDevices != 2 || stats.RevokedDevices != 0 || stats.TotalPhotos != 4 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
}

func TestPreUpgradeDeviceBindsClientIDOnMePingAndReusesFolder(t *testing.T) {
	env := newTestEnv(t)

	// Initial legacy pair without deviceUid.
	devID, oldToken := env.pairTestDevice(t, "Legacy Pixel")
	env.uploadTestPhoto(t, oldToken, "legacy_p1", "2026-12-28T21:00:00Z", []byte("PRE_UPGRADE_PHOTO"))

	// Upgraded frontend sends X-Device-UID header on GET /api/v1/devices/me.
	const uid = "and_preupgrade_bound_9999"
	meReq := httptest.NewRequest(http.MethodGet, "/api/v1/devices/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+oldToken)
	meReq.Header.Set("X-Device-UID", uid)
	meRec := httptest.NewRecorder()
	env.handler.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /devices/me failed: %d", meRec.Code)
	}

	// Revoke then re-pair with deviceUid -> must map straight back to devID and its existing folder.
	revoked, err := env.db.RevokeDevice(context.Background(), devID, time.Now().UTC())
	if err != nil || !revoked {
		t.Fatalf("RevokeDevice failed: revoked=%v err=%v", revoked, err)
	}

	reDevID, newToken, storageDir, reconnected := env.pairTestDeviceWithUID(t, "Legacy Pixel", uid)
	if !reconnected || reDevID != devID {
		t.Fatalf("expected pre-upgrade bound device %s to reconnect, got %s (re=%v)", devID, reDevID, reconnected)
	}

	env.uploadTestPhoto(t, newToken, "post_p2", "2026-12-28T21:05:00Z", []byte("POST_UPGRADE_PHOTO"))
	photos, err := filepath.Glob(filepath.Join(env.dataDir, "photos", storageDir, "2026", "12", "*.jpg"))
	if err != nil || len(photos) != 2 {
		t.Fatalf("expected 2 photos unified in %s, got %d (err=%v)", storageDir, len(photos), err)
	}
}

func TestAuthenticateDeviceThrottlesLastSeenAndChecksRevocationLive(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	devID, rawToken := env.pairTestDevice(t, "Throttle Test Pixel")
	tokenHash := auth.SHA256Hex(rawToken)

	initialDev, err := env.db.GetDeviceByID(ctx, devID)
	if err != nil {
		t.Fatalf("GetDeviceByID: %v", err)
	}
	baseTime, err := time.Parse(time.RFC3339, initialDev.LastSeenAt)
	if err != nil {
		t.Fatalf("parse initial LastSeenAt %q: %v", initialDev.LastSeenAt, err)
	}

	// Within 30s: auth succeeds, but last_seen_at stays unchanged (no SQLite write).
	withinWindow := baseTime.Add(15 * time.Second)
	auth1, err := env.db.AuthenticateDevice(ctx, tokenHash, withinWindow)
	if err != nil {
		t.Fatalf("AuthenticateDevice within window: %v", err)
	}
	if auth1.LastSeenAt != initialDev.LastSeenAt {
		t.Fatalf("expected LastSeenAt to stay %q within 30s, got %q", initialDev.LastSeenAt, auth1.LastSeenAt)
	}

	// Stored DB row also still holds initial LastSeenAt.
	after1, err := env.db.GetDeviceByID(ctx, devID)
	if err != nil {
		t.Fatalf("GetDeviceByID after withinWindow: %v", err)
	}
	if after1.LastSeenAt != initialDev.LastSeenAt {
		t.Fatalf("expected DB LastSeenAt unchanged at %q, got %q", initialDev.LastSeenAt, after1.LastSeenAt)
	}

	// Older than 30s: last_seen_at is updated cleanly.
	pastWindow := baseTime.Add(31 * time.Second)
	auth2, err := env.db.AuthenticateDevice(ctx, tokenHash, pastWindow)
	if err != nil {
		t.Fatalf("AuthenticateDevice past window: %v", err)
	}
	expectedUpdated := pastWindow.UTC().Format(time.RFC3339)
	if auth2.LastSeenAt != expectedUpdated {
		t.Fatalf("expected LastSeenAt updated to %q, got %q", expectedUpdated, auth2.LastSeenAt)
	}

	// Revocation takes effect immediately even within the 30s window.
	revoked, err := env.db.RevokeDevice(ctx, devID, pastWindow.Add(1*time.Second))
	if err != nil || !revoked {
		t.Fatalf("RevokeDevice failed: revoked=%v err=%v", revoked, err)
	}
	if _, err := env.db.AuthenticateDevice(ctx, tokenHash, pastWindow.Add(2*time.Second)); !errors.Is(err, db.ErrDeviceNotFound) {
		t.Fatalf("expected ErrDeviceNotFound immediately after revoke, got %v", err)
	}
}
