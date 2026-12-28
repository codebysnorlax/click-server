package cliui

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"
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
