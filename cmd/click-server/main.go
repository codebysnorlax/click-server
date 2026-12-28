package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"click-server/internal/auth"
	"click-server/internal/cliui"
	"click-server/internal/config"
	"click-server/internal/db"
	"click-server/internal/httpapi"
	"click-server/internal/storage"
)

func main() {
	ui := cliui.New()
	if len(os.Args) < 2 {
		printUsage(ui)
		os.Exit(2)
	}

	var err error
	switch os.Args[1] {
	case "serve":
		err = runServe(ui, os.Args[2:])
	case "pair", "pair-code":
		err = runPairCode(ui, os.Args[2:])
	case "status", "stats":
		err = runStatus(ui, os.Args[2:])
	case "devices":
		err = runDevices(ui, os.Args[2:])
	case "-h", "--help", "help":
		printUsage(ui)
		return
	default:
		fmt.Fprintln(os.Stderr, ui.StatusLine("ERR", fmt.Sprintf("Unknown command %q.", os.Args[1])))
		printUsage(ui)
		os.Exit(2)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, ui.StatusLine("ERR", err.Error()))
		os.Exit(1)
	}
}

func printUsage(ui *cliui.UI) {
	fmt.Printf("CLICK SERVER (%s)\n\n", config.Version)
	fmt.Println("Usage:")
	fmt.Println("  click-server serve [--addr :8080] [--data-dir ./data] [--pair] [--public-url https://...]")
	fmt.Println("  click-server pair [--ttl 10m] [--data-dir ./data] [--addr :8080] [--public-url https://...]")
	fmt.Println("  click-server pair-code [--ttl 10m] [--data-dir ./data] [--addr :8080] [--public-url https://...]")
	fmt.Println("  click-server status [--data-dir ./data]")
	fmt.Println("  click-server devices list [--data-dir ./data]")
	fmt.Println("  click-server devices rename <deviceId> <newName> [--data-dir ./data]")
	fmt.Println("  click-server devices revoke <deviceId> [--data-dir ./data]")
	fmt.Println("  click-server devices remove <deviceId> [--data-dir ./data]")
	fmt.Println()
	fmt.Println("Environment:")
	fmt.Println("  CLICK_ADDR           Listen address (default :8080)")
	fmt.Println("  CLICK_DATA_DIR       Data directory (default ./data)")
	fmt.Println("  CLICK_SERVER_NAME    Display name (default Click Ubuntu Server)")
	fmt.Println("  CLICK_PUBLIC_URL     Public HTTPS URL (optional, for VPS/Caddy/Tailscale)")
	fmt.Println("  CLICK_MAX_UPLOAD_MB  Max upload size in MB (default 50)")
	_ = ui
}

func runServe(ui *cliui.UI, args []string) error {
	cfg := config.LoadFromEnv()
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTP listen address")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
	fs.StringVar(&cfg.PublicURL, "public-url", cfg.PublicURL, "Public HTTPS URL (optional, for VPS/Caddy/Tailscale)")
	generatePair := fs.Bool("pair", false, "Generate a one-time pairing code on startup")
	if err := fs.Parse(args); err != nil {
		return err
	}

	normalizedPublicURL, err := config.NormalizePublicURL(cfg.PublicURL)
	if err != nil {
		return err
	}
	cfg.PublicURL = normalizedPublicURL

	absDataDir, err := cfg.ResolveDataDir()
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	cfg.DataDir = absDataDir

	database, err := db.Open(absDataDir)
	if err != nil {
		return err
	}
	defer database.Close()

	store, err := storage.NewStore(absDataDir)
	if err != nil {
		return err
	}

	ctx := context.Background()
	serverID, err := database.GetServerID(ctx)
	if err != nil {
		return fmt.Errorf("read server id: %w", err)
	}

	activeDevices, err := database.CountActiveDevices(ctx)
	if err != nil {
		return fmt.Errorf("count active devices: %w", err)
	}

	var (
		pairCode      string
		pairExpiresAt time.Time
	)
	if activeDevices == 0 || *generatePair {
		pairCode, pairExpiresAt, err = createAndStorePairingCode(ctx, database, 10*time.Minute)
		if err != nil {
			return fmt.Errorf("generate startup pairing code: %w", err)
		}
	}

	out := cliui.NewLiveWriter(os.Stdout, ui.IsTTY())
	interactive := cliui.HasInteractiveStdin()

	printStartupBanner := func(code string, expiresAt time.Time, activeCount int) {
		out.PauseInline()
		endpoints := cliui.DetectEndpoints(cfg.Addr, cfg.PublicURL)
		panel := ui.RenderStartupPanel(cliui.StartupSummary{
			Version:          config.Version,
			ServerName:       cfg.ServerName,
			ServerID:         serverID,
			APIVersion:       config.APIVersion,
			DataDir:          absDataDir,
			PairedDevices:    activeCount,
			Endpoints:        endpoints,
			PairingCode:      code,
			PairingExpiresAt: expiresAt,
		})
		out.Println(panel)
		if interactive {
			out.Println(ui.RenderControlsBar())
		}
		out.Println()
		out.ResumeInline()
	}

	printStartupBanner(pairCode, pairExpiresAt, activeDevices)

	apiServer := httpapi.NewServer(cfg, database, store, ui, out, serverID)
	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	quitCh := make(chan struct{}, 1)
	if interactive {
		go runInteractiveControls(ui, cfg, database, out, serverID, absDataDir, quitCh, printStartupBanner)
	}

	gracefulShutdown := func(reason string) error {
		out.PauseInline()
		out.Println()
		out.Println(ui.StatusLine("WARN", reason))
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		out.Println(ui.StatusLine("OK", "Server stopped cleanly."))
		return nil
	}

	select {
	case err := <-errCh:
		if err != nil {
			return err
		}
	case sig := <-sigCh:
		return gracefulShutdown(fmt.Sprintf("Received %s, shutting down gracefully...", sig.String()))
	case <-quitCh:
		return gracefulShutdown("Quit requested, shutting down gracefully...")
	}

	return nil
}

func runInteractiveControls(
	ui *cliui.UI,
	cfg config.Config,
	database *db.DB,
	out *cliui.LiveWriter,
	serverID string,
	absDataDir string,
	quitCh chan<- struct{},
	printStartupBanner func(code string, expiresAt time.Time, activeCount int),
) {
	reader := bufio.NewReader(os.Stdin)
	ctx := context.Background()

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToLower(strings.TrimSpace(line))
		if cmd == "" {
			out.Println(ui.RenderControlsBar())
			continue
		}

		switch cmd {
		case "p":
			code, expiresAt, err := createAndStorePairingCode(ctx, database, 10*time.Minute)
			if err != nil {
				out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to generate pairing code: %v", err)))
				continue
			}
			out.PauseInline()
			endpoints := cliui.DetectEndpoints(cfg.Addr, cfg.PublicURL)
			out.Println()
			out.Println(ui.RenderPairCodeBox(code, expiresAt, endpoints))
			out.Println(ui.RenderControlsBar())
			out.ResumeInline()

		case "d":
			devices, err := database.ListDevices(ctx)
			if err != nil {
				out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to list devices: %v", err)))
				continue
			}
			out.PauseInline()
			out.Println()
			out.Println(ui.RenderDevicesTable(devices))
			out.Println(ui.RenderControlsBar())
			out.ResumeInline()

		case "s":
			stats, err := database.GetServerStats(ctx)
			if err != nil {
				out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to read stats: %v", err)))
				continue
			}
			devices, err := database.ListDevices(ctx)
			if err != nil {
				out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to list devices: %v", err)))
				continue
			}
			out.PauseInline()
			out.Println()
			out.Println(ui.RenderStatusReport(cliui.StatusSummary{
				Version:    config.Version,
				APIVersion: config.APIVersion,
				ServerName: cfg.ServerName,
				ServerID:   serverID,
				DataDir:    absDataDir,
				Stats:      stats,
			}, devices))
			out.Println(ui.RenderControlsBar())
			out.ResumeInline()

		case "r":
			out.PauseInline()
			handleInteractiveRevoke(ui, database, out, reader)
			out.Println(ui.RenderControlsBar())
			out.ResumeInline()

		case "c":
			activeCount, err := database.CountActiveDevices(ctx)
			if err != nil {
				out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to count devices: %v", err)))
				continue
			}
			out.PauseInline()
			out.Print("\x1b[2J\x1b[H")
			printStartupBanner("", time.Time{}, activeCount)

		case "q":
			select {
			case quitCh <- struct{}{}:
			default:
			}
			return

		default:
			out.Println(ui.StatusLine("WARN", fmt.Sprintf("Unknown command %q.", cmd)))
			out.Println(ui.RenderControlsBar())
		}
	}
}

func handleInteractiveRevoke(ui *cliui.UI, database *db.DB, out *cliui.LiveWriter, reader *bufio.Reader) {
	ctx := context.Background()
	devices, err := database.ListDevices(ctx)
	if err != nil {
		out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to list devices: %v", err)))
		return
	}

	var active []db.Device
	for _, d := range devices {
		if !d.RevokedAt.Valid {
			active = append(active, d)
		}
	}
	if len(active) == 0 {
		out.Println(ui.StatusLine("INFO", "No active devices to revoke."))
		return
	}

	out.Println()
	out.Println(ui.StatusLine("PAIR", "Active paired devices:"))
	for i, d := range active {
		out.Println(fmt.Sprintf("  [%d] %s  %-22s  %d photos  (%s)",
			i+1, d.ID, d.Name, d.PhotoCount, cliui.FormatBytes(d.TotalBytes)))
	}
	out.Print("Enter device ID or number to revoke (blank to cancel): ")

	selectionLine, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	selection := strings.TrimSpace(selectionLine)
	if selection == "" {
		out.Println(ui.StatusLine("INFO", "Revoke cancelled."))
		return
	}

	var target *db.Device
	if idx, convErr := strconv.Atoi(selection); convErr == nil && idx >= 1 && idx <= len(active) {
		target = &active[idx-1]
	} else {
		for i := range active {
			if active[i].ID == selection {
				target = &active[i]
				break
			}
		}
	}
	if target == nil {
		out.Println(ui.StatusLine("ERR", fmt.Sprintf("Active device %q not found.", selection)))
		return
	}

	out.Print(fmt.Sprintf("Revoke %q (%s)? Backed-up photos stay safe on disk [y/N]: ", target.Name, target.ID))
	confirmLine, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	confirm := strings.ToLower(strings.TrimSpace(confirmLine))
	if confirm != "y" && confirm != "yes" {
		out.Println(ui.StatusLine("INFO", "Revoke cancelled."))
		return
	}

	revoked, err := database.RevokeDevice(ctx, target.ID, time.Now().UTC())
	if err != nil {
		out.Println(ui.StatusLine("ERR", fmt.Sprintf("Failed to revoke device: %v", err)))
		return
	}
	if !revoked {
		out.Println(ui.StatusLine("WARN", fmt.Sprintf("Device %s was already revoked.", target.ID)))
		return
	}
	out.Println(ui.StatusLine("OK", fmt.Sprintf("Revoked device %s (%s). Backed-up photos preserved.", target.ID, target.Name)))
}

func runPairCode(ui *cliui.UI, args []string) error {
	cfg := config.LoadFromEnv()
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTP listen address (for LAN URL hint)")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
	fs.StringVar(&cfg.PublicURL, "public-url", cfg.PublicURL, "Public HTTPS URL (optional, for VPS/Caddy/Tailscale)")
	ttl := fs.Duration("ttl", 10*time.Minute, "Pairing code time-to-live")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ttl <= 0 {
		return errors.New("ttl must be positive")
	}

	normalizedPublicURL, err := config.NormalizePublicURL(cfg.PublicURL)
	if err != nil {
		return err
	}
	cfg.PublicURL = normalizedPublicURL

	absDataDir, err := cfg.ResolveDataDir()
	if err != nil {
		return err
	}
	database, err := db.Open(absDataDir)
	if err != nil {
		return err
	}
	defer database.Close()

	code, expiresAt, err := createAndStorePairingCode(context.Background(), database, *ttl)
	if err != nil {
		return err
	}

	endpoints := cliui.DetectEndpoints(cfg.Addr, cfg.PublicURL)
	fmt.Println(ui.RenderPairCodeBox(code, expiresAt, endpoints))
	return nil
}

func runStatus(ui *cliui.UI, args []string) error {
	cfg := config.LoadFromEnv()
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	absDataDir, err := cfg.ResolveDataDir()
	if err != nil {
		return err
	}
	database, err := db.Open(absDataDir)
	if err != nil {
		return err
	}
	defer database.Close()

	ctx := context.Background()
	serverID, err := database.GetServerID(ctx)
	if err != nil {
		return err
	}
	stats, err := database.GetServerStats(ctx)
	if err != nil {
		return err
	}
	devices, err := database.ListDevices(ctx)
	if err != nil {
		return err
	}

	fmt.Println(ui.RenderStatusReport(cliui.StatusSummary{
		Version:    config.Version,
		APIVersion: config.APIVersion,
		ServerName: cfg.ServerName,
		ServerID:   serverID,
		DataDir:    absDataDir,
		Stats:      stats,
	}, devices))
	return nil
}

func runDevices(ui *cliui.UI, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: click-server devices <list|rename|revoke|remove> [args]")
	}

	cfg := config.LoadFromEnv()
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("devices list", flag.ContinueOnError)
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		absDataDir, err := cfg.ResolveDataDir()
		if err != nil {
			return err
		}
		database, err := db.Open(absDataDir)
		if err != nil {
			return err
		}
		defer database.Close()

		devices, err := database.ListDevices(context.Background())
		if err != nil {
			return err
		}
		fmt.Println(ui.RenderDevicesTable(devices))
		return nil

	case "rename":
		fs := flag.NewFlagSet("devices rename", flag.ContinueOnError)
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return errors.New("usage: click-server devices rename <deviceId> <newName> [--data-dir ./data]")
		}
		deviceID := strings.TrimSpace(fs.Arg(0))
		newName := strings.TrimSpace(strings.Join(fs.Args()[1:], " "))
		if newName == "" {
			return errors.New("new device name cannot be empty")
		}

		absDataDir, err := cfg.ResolveDataDir()
		if err != nil {
			return err
		}
		database, err := db.Open(absDataDir)
		if err != nil {
			return err
		}
		defer database.Close()

		updated, oldFolder, err := database.RenameDevice(context.Background(), deviceID, newName, true, time.Now().UTC())
		if err != nil {
			return err
		}
		msg := fmt.Sprintf("Renamed %s to %q (folder: photos/%s).", updated.ID, updated.Name, updated.StorageDir)
		if oldFolder != "" && oldFolder != updated.StorageDir {
			msg = fmt.Sprintf("Renamed %s to %q (photos/%s -> photos/%s).", updated.ID, updated.Name, oldFolder, updated.StorageDir)
		}
		fmt.Println(ui.StatusLine("OK", msg))
		return nil

	case "revoke", "remove":
		fs := flag.NewFlagSet("devices "+args[0], flag.ContinueOnError)
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return fmt.Errorf("usage: click-server devices %s <deviceId>", args[0])
		}
		deviceID := fs.Arg(0)

		absDataDir, err := cfg.ResolveDataDir()
		if err != nil {
			return err
		}
		database, err := db.Open(absDataDir)
		if err != nil {
			return err
		}
		defer database.Close()

		revoked, err := database.RevokeDevice(context.Background(), deviceID, time.Now().UTC())
		if err != nil {
			return err
		}
		if !revoked {
			return fmt.Errorf("device %q not found or already revoked", deviceID)
		}
		fmt.Println(ui.StatusLine("OK", fmt.Sprintf("Revoked device %s. Backed-up photos preserved on disk.", deviceID)))
		return nil

	default:
		return fmt.Errorf("unknown devices subcommand %q (expected list, rename, revoke, or remove)", args[0])
	}
}

func createAndStorePairingCode(ctx context.Context, database *db.DB, ttl time.Duration) (string, time.Time, error) {
	displayCode, normalized, err := auth.GeneratePairingCode()
	if err != nil {
		return "", time.Time{}, err
	}
	pairID, err := auth.GeneratePairingID()
	if err != nil {
		return "", time.Time{}, err
	}
	now := time.Now().UTC()
	expiresAt := now.Add(ttl)
	if err := database.CreatePairingCode(ctx, pairID, auth.SHA256Hex(normalized), now, expiresAt); err != nil {
		return "", time.Time{}, err
	}
	return displayCode, expiresAt, nil
}
