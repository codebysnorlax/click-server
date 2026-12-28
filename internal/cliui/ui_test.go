package cliui

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"click-server/internal/db"
)

func TestExcludedInterfaces(t *testing.T) {
	excluded := []string{"docker0", "br-a1b2c3", "veth9f2d", "virbr0", "cni0", "flannel.1", "podman0", "lo", "DOCKER1"}
	for _, name := range excluded {
		if !isExcludedInterface(name) {
			t.Fatalf("expected interface %q to be excluded", name)
		}
	}

	allowed := []string{"eth0", "wlan0", "enp3s0", "wlp2s0", "tailscale0"}
	for _, name := range allowed {
		if isExcludedInterface(name) {
			t.Fatalf("expected interface %q not to be excluded", name)
		}
	}
}

func TestCandidateURLsOrderingAndCap(t *testing.T) {
	e := Endpoints{
		LANURLs:       []string{"http://192.168.1.10:8080", "http://192.168.2.20:8080", "http://10.0.0.5:8080"},
		TailscaleURLs: []string{"http://100.64.0.9:8080"},
		PublicURL:     "https://photos.example.com",
		LocalURL:      "http://127.0.0.1:8080",
	}

	got := e.CandidateURLs()
	if len(got) != 3 {
		t.Fatalf("expected 3 candidate URLs, got %d (%v)", len(got), got)
	}
	if got[0] != "http://192.168.1.10:8080" {
		t.Fatalf("expected primary LAN URL first, got %q", got[0])
	}
	if got[2] != "https://photos.example.com" {
		t.Fatalf("expected public URL in candidates, got %v", got)
	}

	localOnly := Endpoints{LocalURL: "http://127.0.0.1:8080"}
	gotLocal := localOnly.CandidateURLs()
	if len(gotLocal) != 1 || gotLocal[0] != "http://127.0.0.1:8080" {
		t.Fatalf("expected local fallback URL, got %v", gotLocal)
	}
}

func TestBuildPairingQRPayloadAndRenderMatrix(t *testing.T) {
	e := Endpoints{
		LANURLs:   []string{"http://192.168.1.42:8080"},
		PublicURL: "https://photos.example.com",
		LocalURL:  "http://127.0.0.1:8080",
	}

	raw, err := BuildPairingQRPayload("A7K9-M4P2", e)
	if err != nil {
		t.Fatalf("BuildPairingQRPayload error: %v", err)
	}

	var parsed PairingQRPayload
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		t.Fatalf("unmarshal QR payload: %v", err)
	}
	if parsed.Version != 1 {
		t.Fatalf("expected version 1, got %d", parsed.Version)
	}
	if parsed.Code != "A7K9-M4P2" {
		t.Fatalf("expected code A7K9-M4P2, got %q", parsed.Code)
	}
	if parsed.Fallback != "https://photos.example.com" {
		t.Fatalf("expected fallback URL, got %q", parsed.Fallback)
	}
	if len(parsed.URLs) == 0 || parsed.URLs[0] != "http://192.168.1.42:8080" {
		t.Fatalf("expected primary LAN URL first in u, got %v", parsed.URLs)
	}

	rows, err := RenderQRMatrix(raw)
	if err != nil {
		t.Fatalf("RenderQRMatrix error: %v", err)
	}
	if len(rows) == 0 || len(rows) > 30 {
		t.Fatalf("unexpected QR height %d rows", len(rows))
	}

	expectedCols := utf8.RuneCountInString(rows[0])
	if expectedCols < 23 || expectedCols >= 80 {
		t.Fatalf("unexpected QR width %d columns", expectedCols)
	}

	allowedRunes := map[rune]bool{'█': true, '▀': true, '▄': true, ' ': true}
	for i, row := range rows {
		if utf8.RuneCountInString(row) != expectedCols {
			t.Fatalf("row %d width mismatch: got %d want %d", i, utf8.RuneCountInString(row), expectedCols)
		}
		for _, ch := range row {
			if !allowedRunes[ch] {
				t.Fatalf("unexpected rune %q in QR output", ch)
			}
		}
		// 1-module quiet zone on left and right edges must be blank (' ').
		runes := []rune(row)
		if runes[0] != ' ' || runes[len(runes)-1] != ' ' {
			t.Fatalf("row %d missing 1-module left/right quiet zone", i)
		}
	}

	// Top row combines 1-module white top border (top=false) with QR row 0 (bottom=true/false),
	// so it can only contain ' ' or '▄'.
	if strings.ContainsAny(rows[0], "█▀") {
		t.Fatalf("top row violated 1-module top quiet zone: %q", rows[0])
	}
}

func TestFormatBytesAndStatusUI(t *testing.T) {
	if got := FormatBytes(0); got != "0 B" {
		t.Fatalf("FormatBytes(0) = %q", got)
	}
	if got := FormatBytes(1536); got != "1.5 KB" {
		t.Fatalf("FormatBytes(1536) = %q", got)
	}
	if got := FormatBytes(4 * 1024 * 1024); got != "4.0 MB" {
		t.Fatalf("FormatBytes(4MB) = %q", got)
	}

	u := &UI{isTTY: false}
	devices := []db.Device{
		{
			ID:         "dev_abc123",
			Name:       "Pixel 9",
			StorageDir: "Pixel_9_abc123",
			CreatedAt:  "2026-12-28T10:00:00Z",
			LastSeenAt: "2026-12-28T10:05:00Z",
			PhotoCount: 12,
			TotalBytes: 25 * 1024 * 1024,
		},
		{
			ID:         "dev_old999",
			Name:       "Old Phone",
			StorageDir: "Old_Phone_old999",
			CreatedAt:  "2026-12-20T10:00:00Z",
			LastSeenAt: "2026-12-21T10:00:00Z",
			RevokedAt:  sql.NullString{String: "2026-12-22T00:00:00Z", Valid: true},
			PhotoCount: 3,
			TotalBytes: 6 * 1024 * 1024,
		},
	}

	report := u.RenderStatusReport(StatusSummary{
		Version:    "v1.0.4",
		APIVersion: "v1",
		ServerName: "Test Server",
		ServerID:   "srv_test",
		DataDir:    "/tmp/data",
		Stats: db.ServerStats{
			ActiveDevices:    1,
			RevokedDevices:   1,
			TotalPhotos:      15,
			TotalStoredBytes: 31 * 1024 * 1024,
		},
	}, devices)

	for _, want := range []string{"PHOTOS", "STORAGE", "FOLDER", "Pixel 9", "Pixel_9_abc123", "25.0 MB", "REVOKED", "Photos Stored   : 15", "31.0 MB"} {
		if !strings.Contains(report, want) {
			t.Fatalf("expected status report to contain %q, got:\n%s", want, report)
		}
	}

	controls := u.RenderControlsBar()
	if !strings.Contains(controls, "[p] New Pair QR") || !strings.Contains(controls, "[q] Quit") {
		t.Fatalf("unexpected controls bar: %q", controls)
	}
}

func TestLiveWriterAndHealthTicker(t *testing.T) {
	u := &UI{isTTY: false}
	t1 := time.Date(2026, 12, 28, 21, 5, 12, 0, time.UTC)
	line1 := u.FormatHealthTicker(t1, 200, "GET", "/api/v1/devices/me", 412*time.Microsecond, "Very Long Device Name Pixel", 1)
	line2 := u.FormatHealthTicker(t1, 200, "GET", "/health", 2*time.Millisecond, "", 2)

	if strings.Contains(line1, "\n") || !strings.Contains(line1, "#1") || !strings.Contains(line1, "/api/v1/devices/me") {
		t.Fatalf("unexpected formatted health ticker 1: %q", line1)
	}
	if !strings.Contains(line2, "#2") || !strings.Contains(line2, "ok") {
		t.Fatalf("unexpected formatted health ticker 2: %q", line2)
	}

	// TTY mode writes inline carriage return clear + re-pins after newline logs + respects pause/resume.
	var ttyBuf bytes.Buffer
	ttyW := NewLiveWriter(&ttyBuf, true)
	ttyW.UpdateInline("HEALTH | #1")
	if strings.Contains(ttyBuf.String(), "\n") {
		t.Fatalf("inline update must not emit newline, got %q", ttyBuf.String())
	}
	ttyW.Println("UPLOAD OK")
	if !strings.HasSuffix(ttyBuf.String(), "UPLOAD OK\n\r\033[2KHEALTH | #1") {
		t.Fatalf("expected Println to repin inline ticker neatly after newline, got %q", ttyBuf.String())
	}

	ttyW.PauseInline()
	beforePauseLen := ttyBuf.Len()
	ttyW.UpdateInline("HEALTH / #2")
	if ttyBuf.Len() != beforePauseLen {
		t.Fatalf("paused LiveWriter must not write inline updates")
	}
	ttyW.ResumeInline()
	if !strings.HasSuffix(ttyBuf.String(), "\r\033[2KHEALTH / #2") {
		t.Fatalf("expected ResumeInline to paint latest inline status, got %q", ttyBuf.String())
	}

	// Non-TTY mode never writes ANSI control codes or inline spam.
	var plainBuf bytes.Buffer
	plainW := NewLiveWriter(&plainBuf, false)
	plainW.UpdateInline("HEALTH | #1")
	if plainBuf.Len() != 0 {
		t.Fatalf("expected non-TTY UpdateInline to produce 0 bytes, got %q", plainBuf.String())
	}
	plainW.Println("UPLOAD OK")
	if plainBuf.String() != "UPLOAD OK\n" {
		t.Fatalf("unexpected non-TTY Println output: %q", plainBuf.String())
	}
}
