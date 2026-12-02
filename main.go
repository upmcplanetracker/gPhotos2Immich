package main

import (
	"context"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"warreth.dev/gphotos2immich/pkg/app"
	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/discovery"
	"warreth.dev/gphotos2immich/pkg/logfmt"
	"warreth.dev/gphotos2immich/pkg/preflight"
	"warreth.dev/gphotos2immich/pkg/web"
)

// configPath is the configuration file, relative to the working directory.
const configPath = "config.json"

// webPort returns PORT, defaulting to 8080.
func webPort() int {
	if p, err := strconv.Atoi(strings.TrimSpace(os.Getenv("PORT"))); err == nil && p > 0 {
		return p
	}
	return 8080
}

// healthcheck implements the "healthcheck" subcommand used by the container
// HEALTHCHECK. It probes the unauthenticated /healthz endpoint on the address
// the Web UI listens on. With the Web UI disabled there is nothing to probe,
// so the check passes while the process is alive.
func healthcheck() int {
	if os.Getenv("DISABLE_WEBUI") == "true" {
		return 0
	}
	host := strings.TrimSpace(os.Getenv("LISTEN_ADDR"))
	switch host {
	case "", "0.0.0.0", "::", "[::]":
		host = "127.0.0.1"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + web.ListenAddr(host, webPort()) + web.HealthPath)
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

	// Redirect stdout and stderr to our log buffer
	r, w, _ := os.Pipe()
	os.Stdout = w
	os.Stderr = w
	// Lines from the standard log package get the same timestamp as the app
	// logger: date, time and UTC offset of the container's TZ.
	log.SetFlags(0)
	log.SetOutput(logfmt.PrefixWriter{W: w})

	logDrained := make(chan struct{})
	go func() {
		defer close(logDrained)
		buf := make([]byte, 1024)
		for {
			n, err := r.Read(buf)
			if n > 0 {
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
		_ = w.Close()
		select {
		case <-logDrained:
		case <-time.After(2 * time.Second):
		}
		os.Exit(1)
	}

	log.Println(">> gPhotos2Immich <<")

	disableWebUI := os.Getenv("DISABLE_WEBUI") == "true"
	port := webPort()

	reloadCh := make(chan struct{}, 1)

	var (
		currentAppMu sync.RWMutex
		currentApp   *app.App
	)

	var webUI *web.Server

	// applyConfig re-reads config.json and applies it to the running app, or
	// asks the main loop to rebuild the app when a connection field changed.
	// It is shared by the Web UI and album discovery.
	applyConfig := func() {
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

		security, err := web.SecurityFromEnv()
		if err != nil {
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

				select {
				case <-reloadCh:
					continue
				case <-rootCtx.Done():
					return
				}
			} else {
				fatalf("Invalid configuration and Web UI is disabled. Exiting.")
			}
		}

		application, err := app.New(cfg)
		if err != nil {
			log.Printf("Error initializing app: %v\n", err)
			if !disableWebUI {
				log.Println("Waiting for configuration update...")
				select {
				case <-reloadCh:
					continue
				case <-rootCtx.Done():
					return
				}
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
		case err := <-appErrCh:
			if err != nil {
				log.Printf("Sync error: %v\n", err)
				if !disableWebUI {
					log.Println("Waiting for configuration update...")
					cancelApp()
					select {
					case <-reloadCh:
						continue
					case <-rootCtx.Done():
						return
					}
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
			return
		}
	}
}
