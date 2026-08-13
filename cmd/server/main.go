package main

import (
	"context"
	"embed"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"time"

	"apphive/internal/api"
	"apphive/internal/auth"
	"apphive/internal/registry"
	"apphive/internal/runtime"
	"apphive/internal/store"
	"apphive/internal/sysinfo"
)

//go:embed all:web
var webFS embed.FS

// Build-time variables injected via ldflags.
var (
	buildTime string
	revision  string
)

func main() {
	debug.SetMemoryLimit(80 << 20)

	password := os.Getenv("DASHBOARD_PASSWORD")
	if password == "" {
		log.Fatal("DASHBOARD_PASSWORD environment variable is required")
	}

	dataDir := envOrDefault("DATA_DIR", autoDataDir())
	port := envOrDefault("PORT", "80")

	regCreds := &registry.Credentials{
		Username: os.Getenv("REGISTRY_USER"),
		Password: os.Getenv("REGISTRY_PASSWORD"),
	}

	// Ensure data directory exists. Mode 0700: it contains the SQLite DB
	// with env-var secrets in plaintext (H3) — no other local user may read it.
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		log.Fatalf("create data dir %s: %v", dataDir, err)
	}
	if err := os.Chmod(dataDir, 0700); err != nil {
		log.Printf("warn: chmod data dir: %v", err)
	}

	// Open SQLite database.
	dbPath := filepath.Join(dataDir, "apphive.db")
	db, err := store.Open(dbPath)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer db.Close()
	// The DB inherits the default 0644 from SQLite's create; restrict it.
	if err := os.Chmod(dbPath, 0600); err != nil {
		log.Printf("warn: chmod database: %v", err)
	}

	appStore := store.NewAppStore(db)

	// Reset any apps that were recorded as "running" at last shutdown.
	if err := appStore.ResetRunningToStopped(); err != nil {
		log.Printf("warn: reset running status: %v", err)
	}

	// Bootstrap runtime manager.
	mgr := runtime.NewManager(appStore, dataDir)

	// Auth manager.
	authMgr := auth.NewManager(password)

	// Periodically evict expired session tokens (M4). Cheap, runs forever.
	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			authMgr.SweepExpired()
		}
	}()

	// System resource sampler (CPU %, RAM MB) — updated every 10 s.
	sampler := &sysinfo.Sampler{}
	sampler.Update() // prime with first reading before the server starts
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			sampler.Update()
		}
	}()

	// Build HTTP server.
	mux := http.NewServeMux()
	srv := api.NewServer(appStore, mgr, authMgr, webFS, dataDir, regCreds, sampler)
	srv.RegisterRoutes(mux, webFS)

	// Auto-start apps that have the flag set (only meaningful with persistent storage).
	autoStartApps(appStore, mgr)

	// Start health pingers for apps that have a health endpoint.
	startHealthPingers(appStore, mgr)

	addr := fmt.Sprintf(":%s", port)
	rev := revision
	if rev == "" {
		rev = "dev"
	}
	log.Printf("pocketpaas %s (built %s) listening on %s (data: %s)", rev, buildTime, addr, dataDir)

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		// SSE endpoints (logs, pull progress, deploy) are long-lived by
		// design; ReadTimeout/WriteTimeout would kill them, so leave them
		// zero and rely on the handlers' own keepalive writes.
		IdleTimeout: 120 * time.Second,
	}

	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	// Wait for SIGINT/SIGTERM, then drain connections and stop app processes.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Printf("shutting down…")

	// Signal first: this wakes SSE handlers (logs, pull, deploy), aborts
	// in-flight deploys/pulls, and blocks new app starts — so the HTTP
	// drain below doesn't stall behind long-lived streams.
	mgr.SignalShutdown()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
	mgr.Shutdown(10 * time.Second)
}

func autoStartApps(s *store.AppStore, mgr *runtime.Manager) {
	apps, err := s.List()
	if err != nil {
		log.Printf("warn: auto-start list: %v", err)
		return
	}
	for _, app := range apps {
		if app.AutoStart && app.RootfsPath != "" {
			log.Printf("auto-starting app %s (%s)", app.Name, app.ID)
			if err := mgr.Start(app.ID); err != nil {
				log.Printf("warn: auto-start %s: %v", app.Name, err)
			}
		}
	}
}

func startHealthPingers(s *store.AppStore, mgr *runtime.Manager) {
	apps, err := s.List()
	if err != nil {
		return
	}
	for _, app := range apps {
		if app.HealthEndpoint != "" && app.ExposedPort > 0 {
			mgr.StartHealthPinger(app)
		}
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// autoDataDir picks a writable data directory on Alpine Linux.
// Prefers /var/lib/pocketpaas (standard state dir), falls back to ~/.pocketpaas/data.
func autoDataDir() string {
	if err := os.MkdirAll("/var/lib/pocketpaas", 0755); err == nil {
		return "/var/lib/pocketpaas"
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".pocketpaas", "data")
	}
	return "pocketpaas-data"
}
