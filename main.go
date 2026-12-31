package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"warreth.dev/gphotos2immich/pkg/app"
	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/discovery"
	"warreth.dev/gphotos2immich/pkg/fsutil"
	"warreth.dev/gphotos2immich/pkg/gphotos"
	"warreth.dev/gphotos2immich/pkg/heartbeat"
	"warreth.dev/gphotos2immich/pkg/logfmt"
	"warreth.dev/gphotos2immich/pkg/preflight"
	"warreth.dev/gphotos2immich/pkg/progress"
	"warreth.dev/gphotos2immich/pkg/web"
)

// configPath is the configuration file, relative to the working directory.
const configPath = "config.json"

// configJournalPath holds the complete new config while a bind-mounted
// config.json is rewritten in place, so a write cut short by a restart can be
// finished on the next start. It lives in the writable data volume.
var configJournalPath = filepath.Join("data", "config.json.pending")

// webUIDisabled reports whether DISABLE_WEBUI turns the Web UI off.
func webUIDisabled() (bool, error) { return envBool("DISABLE_WEBUI") }

// checkWebUIPassword refuses a Web UI without a password: it holds Immich API
// keys and Google sessions, and any program or web page that can reach the
// port could use them. WEBUI_ALLOW_NO_PASSWORD=true accepts that.
func checkWebUIPassword(security web.Security) error {
	allowed, err := envBool("WEBUI_ALLOW_NO_PASSWORD")
	if err != nil {
		return err
	}
	if security.AuthEnabled() || allowed {
		return nil
	}
	return errors.New("no password is set. Set WEBUI_PASSWORD_FILE or WEBUI_PASSWORD, " +
		"turn the Web UI off with DISABLE_WEBUI=true, or set WEBUI_ALLOW_NO_PASSWORD=true to run it without one")
}

// envBool reads an on/off variable; unset means false. It accepts the usual
// boolean spellings (true/false, 1/0, yes/no, on/off, any case); an
// unrecognized value is an error instead of silently picking one.
func envBool(name string) (bool, error) {
	value := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	switch value {
	case "":
		return false, nil
	case "yes", "on":
		return true, nil
	case "no", "off":
		return false, nil
	}
	on, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", name, os.Getenv(name))
	}
	return on, nil
}

// webPort returns PORT, defaulting to 8080. An unusable value is an error: the
// UI on another port than the published one looks healthy but is unreachable.
func webPort() (int, error) {
	value := strings.TrimSpace(os.Getenv("PORT"))
	if value == "" {
		return 8080, nil
	}
	p, err := strconv.Atoi(value)
	if err != nil || p < 1 || p > 65535 {
		return 0, fmt.Errorf("PORT must be a number from 1 to 65535, got %q", value)
	}
	return p, nil
}

// checkTimeZone reports a TZ value the Go runtime does not know. It silently
// uses UTC for one, so log times and dates would be off without a hint.
func checkTimeZone() error {
	tz := strings.TrimPrefix(os.Getenv("TZ"), ":")
	if tz == "" {
		return nil
	}
	if strings.HasPrefix(tz, "/") {
		_, err := os.Stat(tz)
		return err
	}
	_, err := time.LoadLocation(tz)
	return err
}

// startRetryDelay is how long to wait before starting the app again after it
// failed to start or stopped with an error.
const startRetryDelay = 5 * time.Minute

// waitForRetry blocks until the configuration changes or delay has passed. It
// returns false on shutdown. Waiting for a configuration change alone left
// syncing off for good when Immich answered with an error during a restart of
// its reverse proxy, although nothing in the configuration was wrong.
func waitForRetry(ctx context.Context, reload <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-reload:
		return true
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// healthcheck implements the "healthcheck" subcommand used by the container
// HEALTHCHECK. It probes the unauthenticated /healthz endpoint on the address
// the Web UI listens on. With the Web UI disabled there is nothing to probe,
// so the check passes while the process is alive.
func healthcheck() int {
	if disabled, err := webUIDisabled(); err != nil {
		return 1
	} else if disabled {
		return 0
	}
	port, err := webPort()
	if err != nil {
		return 1
	}
	host := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + web.ListenAddr(host, port) + web.HealthPath)
	if err != nil {
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}

	quiet, err := heartbeat.ParseMinutes(os.Getenv("LOG_HEARTBEAT_MINUTES"))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	// Redirect stdout and stderr to our log buffer. If the pipe cannot be
	// created the process keeps logging straight to the real stdout.
	r, w, pipeErr := os.Pipe()
	if pipeErr != nil {
		w = os.Stdout
		r = nil
	} else {
		os.Stdout = w
		os.Stderr = w
	}
	// Lines from the standard log package get the same timestamp as the app
	// logger: date, time and UTC offset of the container's TZ.
	log.SetFlags(0)
	log.SetOutput(logfmt.PrefixWriter{W: w})

	// Every log line passes through the pipe, so reading it is what resets
	// the heartbeat's quiet period.
	beat := &heartbeat.Monitor{After: quiet, Log: func(line string) { log.Println(line) }}

	logDrained := make(chan struct{})
	go func() {
		defer close(logDrained)
		if r == nil {
			return
		}
		buf := make([]byte, 1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				beat.Touch()
				web.GlobalLogBuffer.Write(buf[:n])
			}
			if err != nil {
				break
			}
		}
	}()

	// fatalf logs a message and exits with status 1. Unlike log.Fatalf it
	// first closes the log pipe and waits for the reader to forward what is
	// left, so the reason for the exit reaches the container log instead of
	// being lost in the pipe when the process ends.
	fatalf := func(format string, args ...any) {
		log.Printf(format, args...)
		if r != nil {
			_ = w.Close()
		}
		select {
		case <-logDrained:
		case <-time.After(2 * time.Second):
		}
		os.Exit(1)
	}

	// On a normal return (shutdown), close the pipe and let the reader
	// forward what is left, so the last lines (including any failure to save
	// state on shutdown) reach the container log.
	defer func() {
		if r == nil {
			return
		}
		_ = w.Close()
		select {
		case <-logDrained:
		case <-time.After(2 * time.Second):
		}
	}()

	log.Println(">> gPhotos2Immich <<")
	if pipeErr != nil {
		log.Printf("Could not capture the log for the Web UI: %v", pipeErr)
	}

	disableWebUI, err := webUIDisabled()
	if err != nil {
		fatalf("%v", err)
	}
	port, err := webPort()
	if err != nil {
		fatalf("%v", err)
	}
	extra, err := gphotos.SetExtraFormats(os.Getenv("GOOGLE_EXTRA_FORMATS"))
	if err != nil {
		fatalf("GOOGLE_EXTRA_FORMATS: %v", err)
	}
	if len(extra) > 0 {
		log.Printf("Also sending these file types to Google Photos: %s (GOOGLE_EXTRA_FORMATS)", strings.Join(extra, " "))
	}
	if err := checkTimeZone(); err != nil {
		log.Printf("Warning: TZ=%q is not a known time zone, so UTC is used: %v", os.Getenv("TZ"), err)
	}

	// Config writes from the Web UI journal through the data volume when the
	// config file cannot be replaced atomically (single-file bind mount).
	if problem := fsutil.DataDirProblem(filepath.Dir(configJournalPath)); problem == "" {
		web.ConfigJournalPath = configJournalPath
		switch result, err := web.RecoverConfigWrite(configPath); {
		case err != nil:
			log.Printf("Could not check for an interrupted config write: %v", err)
		case result == fsutil.RecoverCompleted:
			log.Printf("Finished a config write that was interrupted by the last shutdown.")
		case result == fsutil.RecoverSetAside:
			log.Printf("Found an unapplied config write from the last shutdown; config.json was not changed. It was kept as %s.unapplied.", configJournalPath)
		}
	} else {
		log.Printf("ERROR: %s", problem)
	}

	reloadCh := make(chan struct{}, 1)

	var (
		currentAppMu sync.RWMutex
		currentApp   *app.App
	)

	var webUI *web.Server

	// applyConfig re-reads config.json and applies it to the running app, or
	// asks the main loop to rebuild the app when a connection field changed.
	// It is shared by the Web UI and album discovery.
	// applyMu serializes applyConfig. Saves start it in goroutines; without
	// the lock an older read could be applied after a newer one and leave the
	// running app on a stale album list.
	var applyMu sync.Mutex
	applyConfig := func() {
		applyMu.Lock()
		defer applyMu.Unlock()
		cfg, err := config.ReadConfig(configPath)
		if err != nil || cfg.Validate() != nil {
			// Invalid or unreadable configuration cannot be applied live;
			// the startup path reports it and waits for the next update.
			log.Println("Configuration updated, but it is not valid yet.")
			return
		}
		currentAppMu.RLock()
		appl := currentApp
		currentAppMu.RUnlock()
		if appl != nil && !app.NeedsRestart(appl.Config(), cfg) {
			appl.UpdateConfig(cfg)
			log.Println("Configuration applied live.")
			return
		}
		log.Println("Configuration updated.")
		select {
		case reloadCh <- struct{}{}:
		default:
		}
	}

	if !disableWebUI {
		// Start web UI in the background
		webUI = web.NewServer(configPath)
		webUI.OnConfigChange = applyConfig
		webUI.OnSyncTrigger = func() {
			currentAppMu.RLock()
			appl := currentApp
			currentAppMu.RUnlock()

			if appl != nil {
				log.Println("Manual sync requested via API/Web UI.")
				appl.TriggerSync()
				return
			}

			// The app is not running yet (e.g. it is waiting for a
			// configuration update). Re-run the startup path so a manual
			// sync also works before the first successful connection.
			log.Println("Manual sync requested, reinitializing application...")
			select {
			case reloadCh <- struct{}{}:
			default:
			}
		}

		// Preflight checks run in whichever app instance is current. Without
		// one, the Web UI checks config.json directly.
		webUI.SetPreflight(func(ctx context.Context) *preflight.Report {
			currentAppMu.RLock()
			appl := currentApp
			currentAppMu.RUnlock()
			if appl == nil {
				return nil
			}
			return appl.RunPreflight(ctx)
		}, func() *preflight.Report {
			currentAppMu.RLock()
			appl := currentApp
			currentAppMu.RUnlock()
			if appl == nil {
				return nil
			}
			return appl.Preflight()
		})

		webUI.SetPreview(func(ctx context.Context, album config.GooglePhotosConfig) (any, bool, error) {
			currentAppMu.RLock()
			appl := currentApp
			currentAppMu.RUnlock()
			if appl == nil {
				return nil, false, nil
			}
			result, err := appl.Preview(ctx, album)
			return result, true, err
		})

		security, err := web.SecurityFromEnv()
		if err != nil {
			fatalf("Web UI security: %v", err)
		}
		if err := checkWebUIPassword(security); err != nil {
			fatalf("Web UI security: %v", err)
		}
		addr := web.ListenAddr(os.Getenv("LISTEN_ADDR"), port)
		go func() {
			if err := webUI.Start(addr, security); err != nil {
				log.Printf("Web server error: %v\n", err)
			}
		}()

		// Wait briefly to ensure UI server starts outputting its message
		time.Sleep(100 * time.Millisecond)
	}

	// Context with graceful shutdown on SIGINT/SIGTERM
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		sig := <-sigCh
		log.Printf("Received %s, shutting down gracefully...", sig)
		cancelRoot()
	}()

	// Album discovery runs for the life of the process and reads the live
	// configuration of whichever app instance is current. It is idle while
	// albumDiscovery.enabled is false.
	albumDiscovery := &discovery.Service{
		Config: func() *config.Config {
			currentAppMu.RLock()
			defer currentAppMu.RUnlock()
			if currentApp == nil {
				return nil
			}
			return currentApp.Config()
		},
		List: web.DefaultLibraryLister,
		Persist: func(albums []config.GooglePhotosConfig) ([]config.GooglePhotosConfig, error) {
			return web.AddAlbumsToConfig(configPath, albums)
		},
		OnAdded: applyConfig,
		Logger:  slog.Default(),
	}
	go albumDiscovery.Run(rootCtx)

	beat.Checks = func() []heartbeat.Check {
		currentAppMu.RLock()
		appl := currentApp
		currentAppMu.RUnlock()
		checks := []heartbeat.Check{{Name: "next_album_scan", At: albumDiscovery.NextScan()}}
		if appl != nil {
			checks = append([]heartbeat.Check{
				{Name: "next_sync", At: appl.NextSync()},
				{Name: "next_upload_check", At: appl.SyncBack.NextCheck(appl.Config())},
			}, checks...)
		}
		// A running cycle has no next time yet.
		if progress.CurrentSnapshot().Running {
			checks = append(checks, heartbeat.Check{Name: "sync", State: "running"})
		}
		return checks
	}
	// Without the pipe there is no way to see other output, so no heartbeat.
	if r != nil && quiet > 0 {
		go beat.Run(rootCtx)
	}

	for {
		cfg, err := config.ReadConfig(configPath)
		if err != nil || cfg.Validate() != nil {
			if err != nil {
				log.Printf("Warning: %v\n", err)
			} else {
				log.Printf("Invalid config: %v\n", cfg.Validate())
			}
			if !disableWebUI {
				log.Printf("Please verify configuration via the web UI at http://localhost:%d\n", port)
				log.Println("Waiting for configuration update...")
				if !waitForRetry(rootCtx, reloadCh, startRetryDelay) {
					return
				}
				continue
			} else {
				fatalf("Invalid configuration and Web UI is disabled. Exiting.")
			}
		}

		application, err := app.New(cfg)
		if err != nil {
			log.Printf("Error initializing app: %v\n", err)
			if !disableWebUI {
				log.Printf("Retrying in %s, or sooner after a configuration update...", startRetryDelay)
				if !waitForRetry(rootCtx, reloadCh, startRetryDelay) {
					return
				}
				continue
			} else {
				fatalf("Failed to initialize and Web UI is disabled. Exiting.")
			}
		}

		currentAppMu.Lock()
		currentApp = application
		currentAppMu.Unlock()

		if !disableWebUI {
			webUI.SetSyncBack(application.SyncBack)
			webUI.SetPrivateImport(application.PrivateImport)
		}

		appCtx, cancelApp := context.WithCancel(rootCtx)
		application.StartSyncBack(appCtx)

		// Run app in a goroutine
		appErrCh := make(chan error, 1)
		go func() {
			defer func() {
				currentAppMu.Lock()
				if currentApp == application {
					currentApp = nil
				}
				currentAppMu.Unlock()
			}()
			appErrCh <- application.Run(appCtx)
		}()

		select {
		case <-reloadCh:
			log.Println("Reloading application...")
			cancelApp()
			<-appErrCh // Wait for current instance to shut down gracefully
			application.Shutdown()
		case err := <-appErrCh:
			cancelApp()
			application.Shutdown()
			if err != nil {
				log.Printf("Sync error: %v\n", err)
				if !disableWebUI {
					log.Printf("Retrying in %s, or sooner after a configuration update...", startRetryDelay)
					if !waitForRetry(rootCtx, reloadCh, startRetryDelay) {
						return
					}
					continue
				} else {
					fatalf("Fatal sync error with Web UI disabled. Exiting.")
				}
			} else {
				log.Println("Sync completed.")
				// Wait for next reload or context done
				select {
				case <-reloadCh:
				case <-rootCtx.Done():
					return
				}
			}
		case <-rootCtx.Done():
			cancelApp()
			<-appErrCh
			application.Shutdown()
			return
		}
	}
}
