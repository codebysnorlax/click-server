package cliui

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
	qrcode "github.com/skip2/go-qrcode"

	"click-server/internal/db"
)

const maxCandidateURLs = 3

var excludedInterfacePrefixes = []string{
	"docker",
	"br-",
	"veth",
	"virbr",
	"cni",
	"flannel",
	"podman",
	"lo",
}

// Endpoints holds auto-detected HTTP URLs for the server.
type Endpoints struct {
	Port          string
	LANURLs       []string
	TailscaleURLs []string
	PublicURL     string
	LocalURL      string
}

// CandidateURLs returns up to 3 candidate connection URLs ordered by priority.
func (e Endpoints) CandidateURLs() []string {
	urls := make([]string, 0, maxCandidateURLs)
	seen := make(map[string]bool)
	add := func(raw string) {
		if raw == "" || seen[raw] || len(urls) >= maxCandidateURLs {
			return
		}
		seen[raw] = true
		urls = append(urls, raw)
	}

	// Reserve one slot for explicit PublicURL if provided alongside multiple local IPs.
	localLimit := maxCandidateURLs
	if e.PublicURL != "" {
		localLimit = maxCandidateURLs - 1
	}

	for _, u := range e.LANURLs {
		if len(urls) >= localLimit {
			break
		}
		add(u)
	}
	for _, u := range e.TailscaleURLs {
		if len(urls) >= localLimit {
			break
		}
		add(u)
	}
	if e.PublicURL != "" {
		add(e.PublicURL)
	}
	// Fill any remaining slots with extra real interfaces before falling back to LocalURL.
	for _, u := range e.LANURLs {
		add(u)
	}
	for _, u := range e.TailscaleURLs {
		add(u)
	}
	if len(urls) == 0 && e.LocalURL != "" {
		add(e.LocalURL)
	}
	return urls
}

// PairingQRPayload is the compact JSON schema encoded into terminal pairing QR codes.
type PairingQRPayload struct {
	Version  int      `json:"v"`
	URLs     []string `json:"u"`
	Code     string   `json:"c"`
	Fallback string   `json:"f,omitempty"`
}

// BuildPairingQRPayload constructs the compact JSON string for pairing QR codes.
func BuildPairingQRPayload(code string, endpoints Endpoints) (string, error) {
	payload := PairingQRPayload{
		Version:  1,
		URLs:     endpoints.CandidateURLs(),
		Code:     code,
		Fallback: endpoints.PublicURL,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// StartupSummary contains all fields rendered in the startup connection panel.
type StartupSummary struct {
	Version          string
	ServerName       string
	ServerID         string
	APIVersion       string
	DataDir          string
	PairedDevices    int
	Endpoints        Endpoints
	PairingCode      string
	PairingExpiresAt time.Time
}

// UI renders styled or plain terminal output depending on TTY capability.
type UI struct {
	isTTY    bool
	renderer *lipgloss.Renderer
}

// New creates a UI instance that automatically degrades when stdout is not a TTY.
func New() *UI {
	fi, err := os.Stdout.Stat()
	isTTY := err == nil && (fi.Mode()&os.ModeCharDevice) != 0 && os.Getenv("NO_COLOR") == ""

	r := lipgloss.NewRenderer(os.Stdout)
	if !isTTY {
		r.SetColorProfile(termenv.Ascii)
	}

	return &UI{
		isTTY:    isTTY,
		renderer: r,
	}
}

// IsTTY reports whether styled interactive terminal output is enabled for stdout.
func (u *UI) IsTTY() bool {
	return u != nil && u.isTTY
}

func isExcludedInterface(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	for _, prefix := range excludedInterfacePrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func detectPrimaryOutboundIPv4() net.IP {
	conn, err := net.DialTimeout("udp4", "1.1.1.1:80", 300*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()

	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr == nil || addr.IP == nil {
		return nil
	}
	ip4 := addr.IP.To4()
	if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
		return nil
	}
	return ip4
}

// DetectEndpoints inspects local network interfaces to build LAN, Tailscale, Public, and Local URLs.
func DetectEndpoints(addr string, publicURL ...string) Endpoints {
	port := "8080"
	if _, p, err := net.SplitHostPort(addr); err == nil && p != "" {
		port = p
	} else if strings.HasPrefix(addr, ":") && len(addr) > 1 {
		port = addr[1:]
	}

	_, tailscaleCIDR, _ := net.ParseCIDR("100.64.0.0/10")

	var rawLAN []string
	var rawTS []string
	seenLAN := make(map[string]bool)
	seenTS := make(map[string]bool)

	addAddress := func(ip4 net.IP, prepend bool) {
		if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
			return
		}
		urlStr := fmt.Sprintf("http://%s:%s", ip4.String(), port)
		if tailscaleCIDR != nil && tailscaleCIDR.Contains(ip4) {
			if seenTS[urlStr] {
				if prepend {
					rawTS = moveToFront(rawTS, urlStr)
				}
				return
			}
			seenTS[urlStr] = true
			if prepend {
				rawTS = append([]string{urlStr}, rawTS...)
			} else {
				rawTS = append(rawTS, urlStr)
			}
			return
		}

		if seenLAN[urlStr] {
			if prepend {
				rawLAN = moveToFront(rawLAN, urlStr)
			}
			return
		}
		seenLAN[urlStr] = true
		if prepend {
			rawLAN = append([]string{urlStr}, rawLAN...)
		} else {
			rawLAN = append(rawLAN, urlStr)
		}
	}

	if primaryIP := detectPrimaryOutboundIPv4(); primaryIP != nil {
		addAddress(primaryIP, true)
	}

	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
				continue
			}
			if isExcludedInterface(iface.Name) {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				addAddress(ipNet.IP.To4(), false)
			}
		}
	}

	lanURLs, tsURLs := limitLANAndTailscale(rawLAN, rawTS, maxCandidateURLs)

	resolvedPublic := ""
	if len(publicURL) > 0 {
		resolvedPublic = strings.TrimRight(strings.TrimSpace(publicURL[0]), "/")
	}

	return Endpoints{
		Port:          port,
		LANURLs:       lanURLs,
		TailscaleURLs: tsURLs,
		PublicURL:     resolvedPublic,
		LocalURL:      fmt.Sprintf("http://127.0.0.1:%s", port),
	}
}

func moveToFront(items []string, target string) []string {
	out := make([]string, 0, len(items))
	out = append(out, target)
	for _, item := range items {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

func limitLANAndTailscale(lan, ts []string, maxTotal int) ([]string, []string) {
	if maxTotal <= 0 {
		return nil, nil
	}
	lanOut := make([]string, 0, minInt(len(lan), maxTotal))
	for _, u := range lan {
		if len(lanOut) >= maxTotal {
			break
		}
		lanOut = append(lanOut, u)
	}
	remaining := maxTotal - len(lanOut)
	tsOut := make([]string, 0, minInt(len(ts), remaining))
	for _, u := range ts {
		if len(tsOut) >= remaining {
			break
		}
		tsOut = append(tsOut, u)
	}
	return lanOut, tsOut
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// RenderQRMatrix encodes content into a compact QR bitmap rendered with Unicode half-blocks
// and a 1-module quiet zone.
func RenderQRMatrix(content string) ([]string, error) {
	q, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return nil, err
	}
	q.DisableBorder = true
	bits := q.Bitmap()
	n := len(bits)
	if n == 0 {
		return nil, fmt.Errorf("empty QR bitmap")
	}

	paddedSize := n + 2
	at := func(y, x int) bool {
		if y < 1 || y > n || x < 1 || x > n {
			return false
		}
		return bits[y-1][x-1]
	}

	rows := make([]string, 0, (paddedSize+1)/2)
	for y := 0; y < paddedSize; y += 2 {
		var line strings.Builder
		line.Grow(paddedSize * 3)
		for x := 0; x < paddedSize; x++ {
			top := at(y, x)
			bot := at(y+1, x)
			switch {
			case top && bot:
				line.WriteRune('█')
			case top && !bot:
				line.WriteRune('▀')
			case !top && bot:
				line.WriteRune('▄')
			default:
				line.WriteRune(' ')
			}
		}
		rows = append(rows, line.String())
	}
	return rows, nil
}

func (u *UI) renderPairingQRBlock(code string, endpoints Endpoints) string {
	payload, err := BuildPairingQRPayload(code, endpoints)
	if err != nil {
		return fmt.Sprintf("QR unavailable: %v", err)
	}
	rows, err := RenderQRMatrix(payload)
	if err != nil {
		return fmt.Sprintf("QR unavailable: %v", err)
	}

	qrStyle := u.renderer.NewStyle().
		Foreground(lipgloss.Color("#000000")).
		Background(lipgloss.Color("#FFFFFF"))

	styledRows := make([]string, len(rows))
	for i, r := range rows {
		if u.isTTY {
			styledRows[i] = qrStyle.Render(r)
		} else {
			styledRows[i] = r
		}
	}
	return strings.Join(styledRows, "\n")
}

// RenderStartupPanel renders the startup connection summary panel.
func (u *UI) RenderStartupPanel(s StartupSummary) string {
	if !u.isTTY {
		return u.renderStartupPlain(s)
	}

	titleStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("255"))
	mutedStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("244"))
	labelStyle := u.renderer.NewStyle().Width(17).Foreground(lipgloss.Color("246"))
	valStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("252"))
	urlStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("114"))
	badgeOnline := u.renderer.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("232")).
		Background(lipgloss.Color("114")).
		Padding(0, 1)
	sectionStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("110"))
	codeStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("222"))

	header := fmt.Sprintf("%s  %s  %s",
		titleStyle.Render("CLICK SERVER"),
		mutedStyle.Render(s.Version),
		badgeOnline.Render("ONLINE"),
	)

	var lines []string
	lines = append(lines, header)
	lines = append(lines, "")
	lines = append(lines, sectionStyle.Render("SERVER INFO"))
	lines = append(lines, labelStyle.Render("Server Name")+valStyle.Render(s.ServerName))
	lines = append(lines, labelStyle.Render("Server ID")+valStyle.Render(s.ServerID))
	lines = append(lines, labelStyle.Render("API Version")+valStyle.Render(s.APIVersion))
	lines = append(lines, labelStyle.Render("Data Dir")+valStyle.Render(s.DataDir))
	lines = append(lines, labelStyle.Render("Paired Devices")+valStyle.Render(fmt.Sprintf("%d", s.PairedDevices)))

	lines = append(lines, "")
	lines = append(lines, sectionStyle.Render("CONNECTION ENDPOINTS"))
	if len(s.Endpoints.LANURLs) > 0 {
		for i, urlStr := range s.Endpoints.LANURLs {
			lbl := "LAN URL"
			if i > 0 {
				lbl = fmt.Sprintf("LAN URL (%d)", i+1)
			}
			lines = append(lines, labelStyle.Render(lbl)+urlStyle.Render(urlStr))
		}
	} else {
		lines = append(lines, labelStyle.Render("LAN URL")+mutedStyle.Render("(no non-loopback IPv4 detected)"))
	}
	if len(s.Endpoints.TailscaleURLs) > 0 {
		for i, tsURL := range s.Endpoints.TailscaleURLs {
			lbl := "Tailscale URL"
			if i > 0 {
				lbl = fmt.Sprintf("Tailscale (%d)", i+1)
			}
			lines = append(lines, labelStyle.Render(lbl)+urlStyle.Render(tsURL))
		}
	}
	if s.Endpoints.PublicURL != "" {
		lines = append(lines, labelStyle.Render("Public URL")+urlStyle.Render(s.Endpoints.PublicURL))
	}
	lines = append(lines, labelStyle.Render("Local URL")+valStyle.Render(s.Endpoints.LocalURL))
	lines = append(lines, labelStyle.Render("Health Check")+valStyle.Render("GET /health"))

	if s.PairingCode != "" {
		lines = append(lines, "")
		qrBlock := u.renderPairingQRBlock(s.PairingCode, s.Endpoints)
		pairBox := u.renderer.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("222")).
			Padding(0, 1).
			Render(strings.Join([]string{
				sectionStyle.Render("PAIRING CODE (FIRST-RUN / --pair)"),
				labelStyle.Render("Code") + codeStyle.Render(s.PairingCode),
				labelStyle.Render("Expires At") + valStyle.Render(s.PairingExpiresAt.Local().Format("2006-01-02 15:04:05 MST")),
				"",
				qrBlock,
				"",
				mutedStyle.Render("Scan QR in Click -> Settings -> Pair Server -> Pair with QR"),
			}, "\n"))
		lines = append(lines, pairBox)
	} else {
		lines = append(lines, "")
		lines = append(lines, mutedStyle.Render("Run 'click-server pair' to generate a new one-time pairing code."))
	}

	outer := u.renderer.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("240")).
		Padding(1, 2).
		Render(strings.Join(lines, "\n"))

	return outer
}

func (u *UI) renderStartupPlain(s StartupSummary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== CLICK SERVER %s [ONLINE] ===\n", s.Version)
	fmt.Fprintf(&b, "Server Name    : %s\n", s.ServerName)
	fmt.Fprintf(&b, "Server ID      : %s\n", s.ServerID)
	fmt.Fprintf(&b, "API Version    : %s\n", s.APIVersion)
	fmt.Fprintf(&b, "Data Dir       : %s\n", s.DataDir)
	fmt.Fprintf(&b, "Paired Devices : %d\n", s.PairedDevices)
	if len(s.Endpoints.LANURLs) > 0 {
		for i, uStr := range s.Endpoints.LANURLs {
			if i == 0 {
				fmt.Fprintf(&b, "LAN URL        : %s\n", uStr)
			} else {
				fmt.Fprintf(&b, "LAN URL (%d)    : %s\n", i+1, uStr)
			}
		}
	} else {
		fmt.Fprintf(&b, "LAN URL        : (none detected)\n")
	}
	for i, ts := range s.Endpoints.TailscaleURLs {
		if i == 0 {
			fmt.Fprintf(&b, "Tailscale URL  : %s\n", ts)
		} else {
			fmt.Fprintf(&b, "Tailscale (%d)  : %s\n", i+1, ts)
		}
	}
	if s.Endpoints.PublicURL != "" {
		fmt.Fprintf(&b, "Public URL     : %s\n", s.Endpoints.PublicURL)
	}
	fmt.Fprintf(&b, "Local URL      : %s\n", s.Endpoints.LocalURL)
	fmt.Fprintf(&b, "Health Check   : GET /health\n")
	if s.PairingCode != "" {
		fmt.Fprintf(&b, "--- PAIRING CODE ---\n")
		fmt.Fprintf(&b, "Code           : %s\n", s.PairingCode)
		fmt.Fprintf(&b, "Expires At     : %s\n", s.PairingExpiresAt.Local().Format("2006-01-02 15:04:05 MST"))
		fmt.Fprintf(&b, "%s\n", u.renderPairingQRBlock(s.PairingCode, s.Endpoints))
		fmt.Fprintf(&b, "Connect        : Scan QR in Click -> Settings -> Pair Server -> Pair with QR\n")
	} else {
		fmt.Fprintf(&b, "Hint           : Run 'click-server pair' to generate a new one-time pairing code.\n")
	}
	fmt.Fprintf(&b, "==========================================")
	return b.String()
}

// RenderPairCodeBox renders a standalone pairing code box with terminal QR code.
func (u *UI) RenderPairCodeBox(code string, expiresAt time.Time, endpoints Endpoints) string {
	lanURL := "(none detected)"
	if len(endpoints.LANURLs) > 0 {
		lanURL = endpoints.LANURLs[0]
	}
	qrBlock := u.renderPairingQRBlock(code, endpoints)

	if !u.isTTY {
		var b strings.Builder
		fmt.Fprintf(&b, "[PAIR] One-Time Pairing Code\n")
		fmt.Fprintf(&b, "Code       : %s\n", code)
		fmt.Fprintf(&b, "Expires At : %s\n", expiresAt.Local().Format("2006-01-02 15:04:05 MST"))
		fmt.Fprintf(&b, "LAN URL    : %s\n", lanURL)
		if endpoints.PublicURL != "" {
			fmt.Fprintf(&b, "Public URL : %s\n", endpoints.PublicURL)
		}
		fmt.Fprintf(&b, "\n%s\n\n", qrBlock)
		fmt.Fprintf(&b, "Hint       : Scan QR in Click -> Settings -> Pair Server -> Pair with QR")
		return b.String()
	}

	tagStyle := u.renderer.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("232")).
		Background(lipgloss.Color("222")).
		Padding(0, 1)
	labelStyle := u.renderer.NewStyle().Width(13).Foreground(lipgloss.Color("246"))
	codeStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("222"))
	valStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("252"))
	urlStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("114"))
	mutedStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("244"))

	rows := []string{
		tagStyle.Render("PAIR") + " " + valStyle.Render("One-Time Pairing Code"),
		"",
		labelStyle.Render("Code") + codeStyle.Render(code),
		labelStyle.Render("Expires At") + valStyle.Render(expiresAt.Local().Format("2006-01-02 15:04:05 MST")),
		labelStyle.Render("LAN URL") + urlStyle.Render(lanURL),
	}
	if endpoints.PublicURL != "" {
		rows = append(rows, labelStyle.Render("Public URL")+urlStyle.Render(endpoints.PublicURL))
	}
	rows = append(rows,
		"",
		qrBlock,
		"",
		mutedStyle.Render("Scan QR in Click -> Settings -> Pair Server -> Pair with QR"),
	)

	content := strings.Join(rows, "\n")

	return u.renderer.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("222")).
		Padding(1, 2).
		Render(content)
}

// StatusSummary holds data rendered by `click-server status` and live stats view.
type StatusSummary struct {
	Version    string
	APIVersion string
	ServerName string
	ServerID   string
	DataDir    string
	Stats      db.ServerStats
}

// HasInteractiveStdin reports whether stdin is connected to an interactive terminal.
func HasInteractiveStdin() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

// FormatBytes returns a human-readable storage string (e.g. 3.8 MB).
func FormatBytes(bytes int64) string {
	if bytes <= 0 {
		return "0 B"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	val := float64(bytes)
	unitIdx := 0
	for val >= 1024 && unitIdx < len(units)-1 {
		val /= 1024
		unitIdx++
	}
	if unitIdx == 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	return fmt.Sprintf("%.1f %s", val, units[unitIdx])
}

// RenderControlsBar formats the live interactive controls hint shown under the startup panel.
func (u *UI) RenderControlsBar() string {
	text := "Controls: [p] New Pair QR  [d] Devices  [s] Stats  [r] Revoke Device  [c] Redraw  [q] Quit"
	if !u.isTTY {
		return text
	}
	return u.renderer.NewStyle().Foreground(lipgloss.Color("250")).Render(text)
}

// RenderDevicesTable renders a clean aligned table of paired devices and storage totals.
func (u *UI) RenderDevicesTable(devices []db.Device) string {
	if len(devices) == 0 {
		return u.StatusLine("INFO", "No paired devices found.")
	}

	headers := []string{"DEVICE ID", "NAME", "STATUS", "PHOTOS", "STORAGE", "FOLDER", "LAST SEEN", "PAIRED AT"}
	rows := make([][]string, 0, len(devices))
	for _, d := range devices {
		status := "ACTIVE"
		if d.RevokedAt.Valid {
			status = "REVOKED"
		}
		folder := d.StorageDir
		if folder == "" {
			folder = "-"
		}
		rows = append(rows, []string{
			d.ID,
			truncate(d.Name, 22),
			status,
			fmt.Sprintf("%d", d.PhotoCount),
			FormatBytes(d.TotalBytes),
			truncate(folder, 28),
			formatTimestamp(d.LastSeenAt),
			formatTimestamp(d.CreatedAt),
		})
	}

	widths := make([]int, len(headers))
	for i, h := range headers {
		widths[i] = len(h)
	}
	for _, row := range rows {
		for i, col := range row {
			if len(col) > widths[i] {
				widths[i] = len(col)
			}
		}
	}

	var out []string
	out = append(out, formatRow(headers, widths))
	sep := make([]string, len(widths))
	for i, w := range widths {
		sep[i] = strings.Repeat("-", w)
	}
	out = append(out, formatRow(sep, widths))
	for _, row := range rows {
		out = append(out, formatRow(row, widths))
	}

	return strings.Join(out, "\n")
}

// RenderStatusReport renders server info, backup storage stats, and per-device breakdown.
func (u *UI) RenderStatusReport(s StatusSummary, devices []db.Device) string {
	deviceTable := u.RenderDevicesTable(devices)

	if !u.isTTY {
		var b strings.Builder
		fmt.Fprintf(&b, "=== CLICK SERVER STATUS (%s) ===\n", s.Version)
		fmt.Fprintf(&b, "Server Name     : %s\n", s.ServerName)
		fmt.Fprintf(&b, "Server ID       : %s\n", s.ServerID)
		fmt.Fprintf(&b, "API Version     : %s\n", s.APIVersion)
		fmt.Fprintf(&b, "Data Dir        : %s\n", s.DataDir)
		fmt.Fprintf(&b, "Active Devices  : %d\n", s.Stats.ActiveDevices)
		fmt.Fprintf(&b, "Revoked Devices : %d\n", s.Stats.RevokedDevices)
		fmt.Fprintf(&b, "Photos Stored   : %d\n", s.Stats.TotalPhotos)
		fmt.Fprintf(&b, "Storage Used    : %s (%d bytes)\n\n", FormatBytes(s.Stats.TotalStoredBytes), s.Stats.TotalStoredBytes)
		fmt.Fprintf(&b, "%s", deviceTable)
		return b.String()
	}

	sectionStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("110"))
	labelStyle := u.renderer.NewStyle().Width(17).Foreground(lipgloss.Color("246"))
	valStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("252"))
	accentStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("114"))

	lines := []string{
		sectionStyle.Render(fmt.Sprintf("SERVER STATUS (%s)", s.Version)),
		labelStyle.Render("Server Name") + valStyle.Render(s.ServerName),
		labelStyle.Render("Server ID") + valStyle.Render(s.ServerID),
		labelStyle.Render("API Version") + valStyle.Render(s.APIVersion),
		labelStyle.Render("Data Dir") + valStyle.Render(s.DataDir),
		"",
		sectionStyle.Render("BACKUP STORAGE"),
		labelStyle.Render("Active Devices") + accentStyle.Render(fmt.Sprintf("%d", s.Stats.ActiveDevices)),
		labelStyle.Render("Revoked Devices") + valStyle.Render(fmt.Sprintf("%d", s.Stats.RevokedDevices)),
		labelStyle.Render("Photos Stored") + accentStyle.Render(fmt.Sprintf("%d", s.Stats.TotalPhotos)),
		labelStyle.Render("Storage Used") + accentStyle.Render(FormatBytes(s.Stats.TotalStoredBytes)),
		"",
		sectionStyle.Render("DEVICES"),
		deviceTable,
	}

	return u.renderer.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("240")).
		Padding(1, 2).
		Render(strings.Join(lines, "\n"))
}

// StatusLine formats a tagged status line (e.g. READY, OK, WARN, ERR).
func (u *UI) StatusLine(tag, message string) string {
	upperTag := strings.ToUpper(strings.TrimSpace(tag))
	if !u.isTTY {
		return fmt.Sprintf("[%s] %s", upperTag, message)
	}

	color := "110"
	switch upperTag {
	case "OK", "READY", "ONLINE":
		color = "114"
	case "PAIR", "WARN":
		color = "222"
	case "ERR", "ERROR":
		color = "203"
	}

	badge := u.renderer.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("232")).
		Background(lipgloss.Color(color)).
		Padding(0, 1).
		Render(upperTag)

	return fmt.Sprintf("%s %s", badge, message)
}

// FormatRequestLog formats a single-line aligned HTTP request log.
func (u *UI) FormatRequestLog(ts time.Time, status int, method, path string, dur time.Duration, detail string) string {
	timeStr := ts.Local().Format("15:04:05")
	durStr := formatRequestDuration(dur)

	base := fmt.Sprintf("%s  %3d  %-5s %-38s %7s", timeStr, status, method, path, durStr)
	if detail != "" {
		base = base + "  " + detail
	}

	if !u.isTTY {
		return base
	}

	statusColor := "114" // 2xx
	if status >= 500 {
		statusColor = "203"
	} else if status >= 400 {
		statusColor = "222"
	}

	styledStatus := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color(statusColor)).Render(fmt.Sprintf("%3d", status))
	styledTime := u.renderer.NewStyle().Foreground(lipgloss.Color("244")).Render(timeStr)
	styledDetail := ""
	if detail != "" {
		styledDetail = "  " + u.renderer.NewStyle().Foreground(lipgloss.Color("248")).Render(detail)
	}

	return fmt.Sprintf("%s  %s  %-5s %-38s %7s%s", styledTime, styledStatus, method, path, durStr, styledDetail)
}

// FormatHealthTicker formats a compact single-line heartbeat summary suitable for in-place updates.
func (u *UI) FormatHealthTicker(ts time.Time, status int, method, path string, dur time.Duration, detail string, seq uint64) string {
	_ = method
	timeStr := ts.Local().Format("15:04:05")
	durStr := formatRequestDuration(dur)
	spinners := []string{"|", "/", "-", `\`}
	spinner := spinners[seq%uint64(len(spinners))]

	target := strings.TrimSpace(detail)
	if target == "" {
		target = "ok"
	}
	target = truncate(target, 12)
	pathLabel := truncate(path, 18)
	seqLabel := fmt.Sprintf("#%d", seq)

	if !u.isTTY {
		return fmt.Sprintf("[HEALTH] %s  %3d  %-18s %6s  %-12s  %s", timeStr, status, pathLabel, durStr, target, seqLabel)
	}

	badge := u.renderer.NewStyle().
		Bold(true).
		Foreground(lipgloss.Color("232")).
		Background(lipgloss.Color("114")).
		Padding(0, 1).
		Render("HEALTH")
	spinStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("114")).Render(spinner)
	timeStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("244")).Render(timeStr)
	statusStyle := u.renderer.NewStyle().Bold(true).Foreground(lipgloss.Color("114")).Render(fmt.Sprintf("%3d", status))
	targetStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("252")).Render(fmt.Sprintf("%-12s", target))
	seqStyle := u.renderer.NewStyle().Foreground(lipgloss.Color("244")).Render(seqLabel)

	return fmt.Sprintf("%s  %s  %s  %s  %-18s  %6s  %s  %s",
		badge, spinStyle, timeStyle, statusStyle, pathLabel, durStr, targetStyle, seqStyle)
}

func formatRequestDuration(dur time.Duration) string {
	if dur < time.Millisecond {
		return fmt.Sprintf("%dus", dur.Microseconds())
	}
	return dur.Round(time.Millisecond).String()
}

// LiveWriter serializes terminal writes and renders in-place single-line status updates cleanly.
type LiveWriter struct {
	mu         sync.Mutex
	w          io.Writer
	isTTY      bool
	hasInline  bool
	lastInline string
	paused     bool
}

// NewLiveWriter creates a synchronized writer supporting non-scrolling inline updates on TTYs.
func NewLiveWriter(w io.Writer, isTTY bool) *LiveWriter {
	return &LiveWriter{
		w:     w,
		isTTY: isTTY,
	}
}

func (lw *LiveWriter) writeLocked(p []byte) (int, error) {
	if lw.isTTY && lw.hasInline {
		_, _ = io.WriteString(lw.w, "\r\033[2K")
		lw.hasInline = false
	}
	n, err := lw.w.Write(p)
	if err == nil && lw.isTTY && !lw.paused && lw.lastInline != "" && len(p) > 0 && p[len(p)-1] == '\n' {
		_, _ = io.WriteString(lw.w, "\r\033[2K"+lw.lastInline)
		lw.hasInline = true
	}
	return n, err
}

// Write implements io.Writer safely around any active inline status line.
func (lw *LiveWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.writeLocked(p)
}

// Println writes a line safely around any active inline status line.
func (lw *LiveWriter) Println(a ...any) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	line := fmt.Sprintln(a...)
	_, _ = lw.writeLocked([]byte(line))
}

// Print writes raw text safely, clearing any active inline status line first.
func (lw *LiveWriter) Print(s string) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	_, _ = lw.writeLocked([]byte(s))
}

// UpdateInline updates the single in-place terminal status line on TTYs.
// When stdout is not a TTY, UpdateInline returns cleanly without emitting control codes.
func (lw *LiveWriter) UpdateInline(line string) {
	if !lw.isTTY {
		return
	}
	cleaned := strings.NewReplacer("\r", "", "\n", " ").Replace(line)

	lw.mu.Lock()
	defer lw.mu.Unlock()
	lw.lastInline = cleaned
	if lw.paused || cleaned == "" {
		return
	}
	_, _ = io.WriteString(lw.w, "\r\033[2K"+cleaned)
	lw.hasInline = true
}

// PauseInline clears any displayed inline status line and prevents updates until ResumeInline.
func (lw *LiveWriter) PauseInline() {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	lw.paused = true
	if lw.isTTY && lw.hasInline {
		_, _ = io.WriteString(lw.w, "\r\033[2K")
		lw.hasInline = false
	}
}

// ResumeInline re-enables inline updates and repaints the last status line if present.
func (lw *LiveWriter) ResumeInline() {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	lw.paused = false
	if lw.isTTY && lw.lastInline != "" {
		_, _ = io.WriteString(lw.w, "\r\033[2K"+lw.lastInline)
		lw.hasInline = true
	}
}

func formatRow(cols []string, widths []int) string {
	padded := make([]string, len(cols))
	for i, col := range cols {
		padded[i] = fmt.Sprintf("%-*s", widths[i], col)
	}
	return strings.Join(padded, "  ")
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}

func formatTimestamp(raw string) string {
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return raw
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
