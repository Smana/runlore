// SPDX-License-Identifier: Apache-2.0

package app

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Smana/runlore/internal/logging"
	"github.com/Smana/runlore/internal/notify"
	"github.com/Smana/runlore/internal/providers"
	"github.com/Smana/runlore/internal/uiapi"
)

// RunWorkbench starts the RunLore SRE Workbench HTTP server (JSON + SSE API,
// interactive Slack/PR simulator, baseline evaluation, and optional static UI
// from ui/dist). When GEMINI_API_KEY is set, investigations run against the live
// Gemini API; otherwise they run via deterministic offline replay.
func RunWorkbench(args []string) error {
	fs := flag.NewFlagSet("workbench", flag.ContinueOnError)
	addr := fs.String("addr", "127.0.0.1:8080", "listen address")
	workDir := fs.String("workdir", ".runlore-workbench", "state directory for KB entries and outcome ledger")
	uiDist := fs.String("ui-dir", "ui/dist", "optional path to built React UI static assets")
	model := fs.String("model", "", "Gemini model override (defaults to RUNLORE_GEMINI_MODEL or gemini-2.5-flash)")
	offline := fs.Bool("offline", false, "force offline deterministic replay even if GEMINI_API_KEY is set")
	if err := fs.Parse(args); err != nil {
		return err
	}

	log := logging.FromConfig(os.Stdout, "text", "info")

	// Optional live Slack webhook delivery when SLACK_WEBHOOK_URL is configured.
	var liveNotifier providers.Notifier
	if hook := os.Getenv("SLACK_WEBHOOK_URL"); hook != "" {
		sl := notify.NewSlack(hook)
		sl.FeedbackButtons = true
		sl.SilenceWindows = []time.Duration{1 * time.Hour, 4 * time.Hour, 24 * time.Hour}
		liveNotifier = sl
		log.Info("live Slack webhook delivery enabled (SLACK_WEBHOOK_URL present)")
	}

	absWork, err := filepath.Abs(*workDir)
	if err != nil {
		return fmt.Errorf("resolve workdir: %w", err)
	}
	svc, err := uiapi.NewService(uiapi.Options{
		WorkDir:      absWork,
		GeminiModel:  *model,
		LiveNotifier: liveNotifier,
		ForceOffline: *offline,
		Log:          log,
	})
	if err != nil {
		return fmt.Errorf("init workbench service: %w", err)
	}

	apiHandler := uiapi.NewHandler(svc)
	mux := http.NewServeMux()
	mux.Handle("/api/", apiHandler)
	mux.Handle("/mcp", svc.MCPHandler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	if info, err := os.Stat(*uiDist); err == nil && info.IsDir() {
		fsHandler := http.FileServer(http.Dir(*uiDist))
		mux.Handle("/", spaFallbackHandler(*uiDist, fsHandler))
		log.Info("serving built UI assets", "dir", *uiDist)
	} else {
		mux.HandleFunc("GET /", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = fmt.Fprintln(w, "RunLore Workbench API is running. Start the Vite UI with `cd ui && npm run dev` (http://127.0.0.1:5173) or build it with `npm run build`.")
		})
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := NewHTTPServer(*addr, mux)
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	st := svc.State()
	log.Info("runlore workbench listening",
		"addr", *addr,
		"mode", st.Mode,
		"gemini_model", st.GeminiModel,
		"slack_live", st.SlackLive,
		"kb_entries", st.CatalogEntries,
	)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func spaFallbackHandler(distDir string, static http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clean := filepath.Clean(r.URL.Path)
		target := filepath.Join(distDir, clean)
		if info, err := os.Stat(target); err == nil && !info.IsDir() {
			static.ServeHTTP(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(distDir, "index.html"))
	})
}
