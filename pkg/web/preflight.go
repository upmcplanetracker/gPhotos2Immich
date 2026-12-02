package web

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"

	"warreth.dev/gphotos2immich/pkg/config"
	"warreth.dev/gphotos2immich/pkg/logfmt"
	"warreth.dev/gphotos2immich/pkg/preflight"
	"warreth.dev/gphotos2immich/pkg/redact"
)

// preflightRequestTimeout bounds a "Run checks" request from the Web UI.
const preflightRequestTimeout = 3 * time.Minute

// PreflightRunFunc runs the checks in the running app and returns the report.
// It returns nil when no app is running, and the handler then checks
// config.json directly.
type PreflightRunFunc func(ctx context.Context) *preflight.Report

// PreflightLatestFunc returns the running app's latest report, or nil.
type PreflightLatestFunc func() *preflight.Report

// preflightHooks connects the handler to the running app.
type preflightHooks struct {
	mu         sync.Mutex
	run        PreflightRunFunc
	latest     PreflightLatestFunc
	standalone *preflight.Report
	running    sync.Mutex
}

// SetPreflight connects the preflight endpoint to the running app.
func (s *Server) SetPreflight(run PreflightRunFunc, latest PreflightLatestFunc) {
	s.preflight.mu.Lock()
	defer s.preflight.mu.Unlock()
	s.preflight.run = run
	s.preflight.latest = latest
}

// notRunReport is returned by GET before any check has run.
var notRunReport = map[string]any{"status": "not_run", "checks": []any{}}

// handlePreflight serves GET (latest report) and POST (run the checks now).
func (s *Server) handlePreflight(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if report := s.latestPreflight(); report != nil {
			writeJSON(w, http.StatusOK, report)
			return
		}
		writeJSON(w, http.StatusOK, notRunReport)
	case http.MethodPost:
		if !s.preflight.running.TryLock() {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "checks are already running"})
			return
		}
		defer s.preflight.running.Unlock()
		ctx, cancel := context.WithTimeout(r.Context(), preflightRequestTimeout)
		defer cancel()
		writeJSON(w, http.StatusOK, s.runPreflight(ctx))
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) latestPreflight() *preflight.Report {
	s.preflight.mu.Lock()
	latest, standalone := s.preflight.latest, s.preflight.standalone
	s.preflight.mu.Unlock()
	if latest != nil {
		if report := latest(); report != nil {
			return report
		}
	}
	return standalone
}

// runPreflight runs the checks in the app when it is running, otherwise
// against config.json, so the checks also help when the app cannot start.
func (s *Server) runPreflight(ctx context.Context) *preflight.Report {
	s.preflight.mu.Lock()
	run := s.preflight.run
	s.preflight.mu.Unlock()
	if run != nil {
		if report := run(ctx); report != nil {
			return report
		}
	}

	cfg, err := config.ReadConfig(s.configPath)
	if err != nil {
		cfg = nil
	} else {
		redact.SetSecrets(cfg.SensitiveValues())
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{ReplaceAttr: standaloneLogAttr}))
	report := (&preflight.Runner{Cfg: cfg, Logger: logger}).Run(ctx)

	s.preflight.mu.Lock()
	s.preflight.standalone = report
	s.preflight.mu.Unlock()
	return report
}

// standaloneLogAttr matches the app logger: no level key, the shared
// timestamp format and secret redaction.
func standaloneLogAttr(groups []string, a slog.Attr) slog.Attr {
	switch a.Key {
	case slog.LevelKey:
		return slog.Attr{}
	case slog.TimeKey:
		return slog.String(slog.TimeKey, logfmt.Timestamp(a.Value.Time()))
	}
	return redact.ReplaceAttr(groups, a)
}
