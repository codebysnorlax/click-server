package cliui

import (
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"click-server/internal/db"
)

// Endpoints holds auto-detected HTTP URLs for the server.
type Endpoints struct {
	Port          string
	LANURLs       []string
	TailscaleURLs []string
	LocalURL      string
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

// DetectEndpoints inspects local network interfaces to build LAN, Tailscale, and Local URLs.
func DetectEndpoints(addr string) Endpoints {
	port := "8080"
	if _, p, err := net.SplitHostPort(addr); err == nil && p != "" {
		port = p
	} else if strings.HasPrefix(addr, ":") && len(addr) > 1 {
		port = addr[1:]
	}

	_, tailscaleCIDR, _ := net.ParseCIDR("100.64.0.0/10")

	var lanURLs []string
	var tsURLs []string
	seenLAN := make(map[string]bool)
	seenTS := make(map[string]bool)

	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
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
				ip4 := ipNet.IP.To4()
				if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
					continue
				}
				ipStr := ip4.String()
				urlStr := fmt.Sprintf("http://%s:%s", ipStr, port)
				if tailscaleCIDR != nil && tailscaleCIDR.Contains(ip4) {
					if !seenTS[urlStr] {
						seenTS[urlStr] = true
						tsURLs = append(tsURLs, urlStr)
					}
				} else {
					if !seenLAN[urlStr] {
						seenLAN[urlStr] = true
						lanURLs = append(lanURLs, urlStr)
					}
				}
			}
		}
	}

	return Endpoints{
		Port:          port,
		LANURLs:       lanURLs,
		TailscaleURLs: tsURLs,
		LocalURL:      fmt.Sprintf("http://127.0.0.1:%s", port),
	}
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
	lines = append(lines, labelStyle.Render("Local URL")+valStyle.Render(s.Endpoints.LocalURL))
	lines = append(lines, labelStyle.Render("Health Check")+valStyle.Render("GET /health"))

	if s.PairingCode != "" {
		lines = append(lines, "")
		pairBox := u.renderer.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("222")).
			Padding(0, 1).
			Render(strings.Join([]string{
				sectionStyle.Render("PAIRING CODE (FIRST-RUN / --pair)"),
				labelStyle.Render("Code") + codeStyle.Render(s.PairingCode),
				labelStyle.Render("Expires At") + valStyle.Render(s.PairingExpiresAt.Local().Format("2006-01-02 15:04:05 MST")),
				mutedStyle.Render("Open Click -> Settings -> Pair Server -> Enter LAN URL + Code"),
			}, "\n"))
		lines = append(lines, pairBox)
	} else {
		lines = append(lines, "")
		lines = append(lines, mutedStyle.Render("Run 'click-server pair-code' to generate a new one-time pairing code."))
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
	fmt.Fprintf(&b, "Local URL      : %s\n", s.Endpoints.LocalURL)
	fmt.Fprintf(&b, "Health Check   : GET /health\n")
	if s.PairingCode != "" {
		fmt.Fprintf(&b, "--- PAIRING CODE ---\n")
		fmt.Fprintf(&b, "Code           : %s\n", s.PairingCode)
		fmt.Fprintf(&b, "Expires At     : %s\n", s.PairingExpiresAt.Local().Format("2006-01-02 15:04:05 MST"))
		fmt.Fprintf(&b, "Connect        : Open Click -> Settings -> Pair Server -> Enter LAN URL + Code\n")
	} else {
		fmt.Fprintf(&b, "Hint           : Run 'click-server pair-code' to generate a new one-time pairing code.\n")
	}
	fmt.Fprintf(&b, "==========================================")
	return b.String()
}

// RenderPairCodeBox renders a standalone pairing code box for `click-server pair-code`.
func (u *UI) RenderPairCodeBox(code string, expiresAt time.Time, endpoints Endpoints) string {
	lanURL := "(none detected)"
	if len(endpoints.LANURLs) > 0 {
		lanURL = endpoints.LANURLs[0]
	}

	if !u.isTTY {
		var b strings.Builder
		fmt.Fprintf(&b, "[PAIR] One-Time Pairing Code\n")
		fmt.Fprintf(&b, "Code       : %s\n", code)
		fmt.Fprintf(&b, "Expires At : %s\n", expiresAt.Local().Format("2006-01-02 15:04:05 MST"))
		fmt.Fprintf(&b, "LAN URL    : %s\n", lanURL)
		fmt.Fprintf(&b, "Hint       : Open Click -> Settings -> Pair Server -> Enter LAN URL + Code")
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

	content := strings.Join([]string{
		tagStyle.Render("PAIR") + " " + valStyle.Render("One-Time Pairing Code"),
		"",
		labelStyle.Render("Code") + codeStyle.Render(code),
		labelStyle.Render("Expires At") + valStyle.Render(expiresAt.Local().Format("2006-01-02 15:04:05 MST")),
		labelStyle.Render("LAN URL") + urlStyle.Render(lanURL),
		"",
		mutedStyle.Render("Open Click -> Settings -> Pair Server -> Enter LAN URL + Code"),
	}, "\n")

	return u.renderer.NewStyle().
		Border(lipgloss.RoundedBorder()).
		BorderForeground(lipgloss.Color("222")).
		Padding(1, 2).
		Render(content)
}

// RenderDevicesTable renders a clean aligned table of paired devices.
func (u *UI) RenderDevicesTable(devices []db.Device) string {
	if len(devices) == 0 {
		return u.StatusLine("INFO", "No paired devices found.")
	}

	headers := []string{"DEVICE ID", "NAME", "STATUS", "LAST SEEN", "PAIRED AT"}
	rows := make([][]string, 0, len(devices))
	for _, d := range devices {
		status := "ACTIVE"
		if d.RevokedAt.Valid {
			status = "REVOKED"
		}
		rows = append(rows, []string{
			d.ID,
			truncate(d.Name, 24),
			status,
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
	durStr := dur.Round(time.Millisecond).String()
	if dur < time.Millisecond {
		durStr = fmt.Sprintf("%dus", dur.Microseconds())
	}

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
