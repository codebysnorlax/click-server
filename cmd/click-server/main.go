package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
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
	fmt.Println("  click-server devices list [--data-dir ./data]")
	fmt.Println("  click-server devices revoke <deviceId> [--data-dir ./data]")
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

	endpoints := cliui.DetectEndpoints(cfg.Addr, cfg.PublicURL)
	panel := ui.RenderStartupPanel(cliui.StartupSummary{
		Version:          config.Version,
		ServerName:       cfg.ServerName,
		ServerID:         serverID,
		APIVersion:       config.APIVersion,
		DataDir:          absDataDir,
		PairedDevices:    activeDevices,
		Endpoints:        endpoints,
		PairingCode:      pairCode,
		PairingExpiresAt: pairExpiresAt,
	})
	fmt.Println(panel)
	fmt.Println()

	apiServer := httpapi.NewServer(cfg, database, store, ui, os.Stdout, serverID)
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

	select {
	case err := <-errCh:
		if err != nil {
			return err
		}
	case sig := <-sigCh:
		fmt.Println()
		fmt.Println(ui.StatusLine("WARN", fmt.Sprintf("Received %s, shutting down gracefully...", sig.String())))
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		fmt.Println(ui.StatusLine("OK", "Server stopped cleanly."))
	}

	return nil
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

func runDevices(ui *cliui.UI, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: click-server devices <list|revoke> [args]")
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

	case "revoke":
		fs := flag.NewFlagSet("devices revoke", flag.ContinueOnError)
		fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "Data directory path")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: click-server devices revoke <deviceId>")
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
		fmt.Println(ui.StatusLine("OK", fmt.Sprintf("Revoked device %s.", deviceID)))
		return nil

	default:
		return fmt.Errorf("unknown devices subcommand %q (expected list or revoke)", args[0])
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
