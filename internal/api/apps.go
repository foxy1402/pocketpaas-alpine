package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"apphive/internal/auth"
	"apphive/internal/registry"
	"apphive/internal/store"
)

// ---- Auth ----

func (srv *Server) getLogin(w http.ResponseWriter, r *http.Request) {
	srv.render(w, "login.html", map[string]any{"Error": ""})
}

func (srv *Server) postLogin(w http.ResponseWriter, r *http.Request) {
	// Per-client rate limit to stop online brute-force against the password (M1).
	if !srv.auth.LoginAllowed(r.RemoteAddr) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "too many login attempts — try again later", http.StatusTooManyRequests)
		return
	}
	password := r.FormValue("password")
	if !srv.auth.CheckPassword(password) {
		srv.render(w, "login.html", map[string]any{"Error": "Invalid password."})
		return
	}
	token, err := srv.auth.CreateSession()
	if err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	auth.SetCookie(w, token)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (srv *Server) getLogout(w http.ResponseWriter, r *http.Request) {
	if token := auth.TokenFromRequest(r); token != "" {
		srv.auth.DeleteSession(token)
	}
	auth.ClearCookie(w)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---- App List ----

func (srv *Server) listApps(w http.ResponseWriter, r *http.Request) {
	apps, err := srv.store.List()
	if err != nil {
		srv.serverError(w, err)
		return
	}
	srv.render(w, "apps.html", map[string]any{
		"Apps":    apps,
		"Manager": srv.manager,
	})
}

// ---- Create / Edit ----

func (srv *Server) getNewApp(w http.ResponseWriter, r *http.Request) {
	srv.render(w, "app_form.html", map[string]any{
		"App":    &store.App{},
		"IsNew":  true,
		"Errors": nil,
	})
}

func (srv *Server) postCreateApp(w http.ResponseWriter, r *http.Request) {
	app, errs := srv.parseAppForm(r, nil)
	if len(errs) > 0 {
		srv.render(w, "app_form.html", map[string]any{"App": app, "IsNew": true, "Errors": errs})
		return
	}
	app.ID = uuid.New().String()
	app.Status = store.StatusStopped
	if err := srv.store.Create(app); err != nil {
		srv.serverError(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (srv *Server) getEditApp(w http.ResponseWriter, r *http.Request) {
	app := srv.mustGetApp(w, r)
	if app == nil {
		return
	}
	srv.render(w, "app_form.html", map[string]any{"App": app, "IsNew": false, "Errors": nil})
}

func (srv *Server) postUpdateApp(w http.ResponseWriter, r *http.Request) {
	existing := srv.mustGetApp(w, r)
	if existing == nil {
		return
	}
	app, errs := srv.parseAppForm(r, existing)
	if len(errs) > 0 {
		srv.render(w, "app_form.html", map[string]any{"App": app, "IsNew": false, "Errors": errs})
		return
	}
	if err := srv.store.Update(app); err != nil {
		srv.serverError(w, err)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/apps/%s", app.ID), http.StatusSeeOther)
}

// ---- Detail ----

func (srv *Server) getAppDetail(w http.ResponseWriter, r *http.Request) {
	app := srv.mustGetApp(w, r)
	if app == nil {
		return
	}
	srv.render(w, "app_detail.html", map[string]any{
		"App":          app,
		"Manager":      srv.manager,
		"HealthStatus": srv.manager.HealthStatus(app.ID).String(),
	})
}

// ---- Delete ----

func (srv *Server) deleteApp(w http.ResponseWriter, r *http.Request) {
	app := srv.mustGetApp(w, r)
	if app == nil {
		return
	}
	if srv.manager.IsRunning(app.ID) {
		_ = srv.manager.Stop(app.ID)
	}
	// Clean up in-memory manager state (log buffers, health map, pingers).
	srv.manager.RemoveApp(app.ID)
	// Remove extracted rootfs from disk.
	os.RemoveAll(filepath.Join(srv.dataDir, "apps", app.ID))

	if err := srv.store.Delete(app.ID); err != nil {
		srv.serverError(w, err)
		return
	}
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusOK)
}

// ---- Pull ----

// pullTimeout is the maximum time allowed for a single image pull+extract.
const pullTimeout = 30 * time.Minute

// runPull executes a full pull+extract cycle for one app, sending progress to ch.
// It is shared between single-app, pull-all, and import-deploy flows.
// The provided ctx bounds the total pull+extract time; callers pass the
// server shutdown context so in-flight pulls are aborted on shutdown.
func (srv *Server) runPull(ctx context.Context, appID, imageRef, destDir string, existingEP, existingCMD []string, existingWorkDir string, existingPort int, ch chan<- string) {
	var creds *registry.Credentials
	if srv.regCreds != nil && srv.regCreds.Username != "" {
		creds = srv.regCreds
	}

	ctx, cancel := context.WithTimeout(ctx, pullTimeout)
	defer cancel()

	img, err := registry.Pull(ctx, imageRef, creds, ch)
	if err != nil {
		notify(ch, "ERROR: "+err.Error())
		_ = srv.store.UpdateStatus(appID, store.StatusError)
		return
	}

	if err := registry.Extract(img, destDir, ch); err != nil {
		notify(ch, "ERROR: "+err.Error())
		_ = srv.store.UpdateStatus(appID, store.StatusError)
		return
	}

	// Apply image config defaults only when the user has no manual override.
	ep, cmd, workDir, port, cfgErr := registry.ImageConfig(img)
	if cfgErr != nil {
		log.Printf("warn: could not read image config for %s: %v", appID, cfgErr)
	} else {
		var detected []string
		if len(existingEP) == 0 && len(existingCMD) == 0 && (len(ep) > 0 || len(cmd) > 0) {
			_ = srv.store.UpdateEntrypointCmd(appID, ep, cmd)
			if len(ep) > 0 {
				detected = append(detected, fmt.Sprintf("entrypoint=%v", ep))
			}
			if len(cmd) > 0 {
				detected = append(detected, fmt.Sprintf("cmd=%v", cmd))
			}
		}
		if existingWorkDir == "" && workDir != "" {
			_ = srv.store.UpdateWorkDir(appID, workDir)
			detected = append(detected, fmt.Sprintf("workdir=%s", workDir))
		}
		if existingPort == 0 && port > 0 {
			_ = srv.store.UpdateExposedPort(appID, port)
			detected = append(detected, fmt.Sprintf("port=%d", port))
		}
		if len(detected) > 0 {
			notify(ch, "Auto-configured from image: "+strings.Join(detected, ", "))
		}
	}

	_ = srv.store.UpdateRootfsPath(appID, destDir)
	_ = srv.store.UpdateStatus(appID, store.StatusStopped)
	notify(ch, "DONE")
}

// notify sends a message to the pull-progress channel without blocking.
// A pull may have no SSE consumer (browser tab closed), and a blocking send
// on the full buffer would wedge runPull forever — leaving the app stuck in
// "pulling" state because the deferred finish() (which closes the channel)
// never runs.
// Completion itself is signalled by the channel close, so dropped messages
// never hide the final result.
func notify(ch chan<- string, msg string) {
	select {
	case ch <- msg:
	default:
	}
}

func (srv *Server) postPullApp(w http.ResponseWriter, r *http.Request) {
	app := srv.mustGetApp(w, r)
	if app == nil {
		return
	}
	if srv.manager.IsRunning(app.ID) {
		http.Error(w, "stop the app before pulling a new image", http.StatusConflict)
		return
	}
	if srv.manager.IsPulling(app.ID) {
		http.Error(w, "pull already in progress", http.StatusConflict)
		return
	}

	// Reserve the pull slot synchronously (atomically) before spawning the
	// goroutine, so a racing second request is rejected above instead of
	// double-extracting into the same rootfs.
	ch, finish, ok := srv.manager.ReservePull(app.ID)
	if !ok {
		http.Error(w, "pull already in progress", http.StatusConflict)
		return
	}

	_ = srv.store.UpdateStatus(app.ID, store.StatusPulling)
	destDir := filepath.Join(srv.dataDir, "apps", app.ID, "rootfs")

	go func() {
		defer finish()
		srv.runPull(srv.manager.ShutdownContext(), app.ID, app.ImageRef, destDir, app.Entrypoint, app.Command, app.WorkDir, app.ExposedPort, ch)
	}()

	http.Redirect(w, r, fmt.Sprintf("/apps/%s", app.ID), http.StatusSeeOther)
}

// getEnvValue returns the plaintext value of a single env var by index.
// The detail page intentionally does not embed these values (M5), so the
// reveal/copy buttons fetch them here behind the session cookie.
func (srv *Server) getEnvValue(w http.ResponseWriter, r *http.Request) {
	app := srv.mustGetApp(w, r)
	if app == nil {
		return
	}
	idx, err := strconv.Atoi(r.PathValue("idx"))
	if err != nil || idx < 0 || idx >= len(app.EnvVars) {
		http.Error(w, "no such env var", http.StatusNotFound)
		return
	}
	srv.noStore(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(app.EnvVars[idx].Value))
}

// getPullProgress streams pull progress via SSE.
func (srv *Server) getPullProgress(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// Poll briefly for the pull channel to appear (it's opened by the goroutine
	// before we redirect, so this typically resolves immediately).
	var ch chan string
	for i := 0; i < 20; i++ {
		ch = srv.manager.PullChannel(id)
		if ch != nil {
			break
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(100 * time.Millisecond):
		}
	}
	if ch == nil {
		fmt.Fprintf(w, "data: No active pull.\n\n")
		flusher.Flush()
		return
	}

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()

	for {
		select {
		case line, ok := <-ch:
			if !ok {
				fmt.Fprintf(w, "event: done\ndata: Pull complete.\n\n")
				flusher.Flush()
				return
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", escapeLine(line)); err != nil {
				return
			}
			flusher.Flush()
		case <-ping.C:
			if _, err := fmt.Fprintf(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-srv.manager.ShutdownChan():
			// Server is shutting down; don't hold the connection open.
			return
		case <-r.Context().Done():
			return
		}
	}
}

// maxConcurrentPulls bounds how many pull+extract operations pull-all runs
// at once. Extraction is memory-hungry; on a 128 MB box unbounded parallel
// pulls (one per app) risk OOM — which is exactly why deploys are sequential.
const maxConcurrentPulls = 2

// postPullAll triggers a pull for every app in stopped/error/crashed state.
func (srv *Server) postPullAll(w http.ResponseWriter, r *http.Request) {
	apps, err := srv.store.List()
	if err != nil {
		srv.serverError(w, err)
		return
	}

	type pullJob struct {
		app    *store.App
		dest   string
		ch     chan string
		finish func()
	}

	var jobs []pullJob
	for _, app := range apps {
		if app.Status != store.StatusStopped &&
			app.Status != store.StatusError &&
			app.Status != store.StatusCrashed {
			continue
		}
		if srv.manager.IsRunning(app.ID) {
			continue
		}
		// Claim each slot atomically; apps already being pulled are skipped.
		ch, finish, ok := srv.manager.ReservePull(app.ID)
		if !ok {
			continue
		}
		_ = srv.store.UpdateStatus(app.ID, store.StatusPulling)
		jobs = append(jobs, pullJob{
			app:    app,
			dest:   filepath.Join(srv.dataDir, "apps", app.ID, "rootfs"),
			ch:     ch,
			finish: finish,
		})
	}

	// Run the reserved jobs through a small semaphore-bounded pool.
	sem := make(chan struct{}, maxConcurrentPulls)
	for _, job := range jobs {
		go func(job pullJob) {
			sem <- struct{}{}
			defer func() { <-sem }()
			defer job.finish()
			srv.runPull(srv.manager.ShutdownContext(), job.app.ID, job.app.ImageRef, job.dest, job.app.Entrypoint, job.app.Command, job.app.WorkDir, job.app.ExposedPort, job.ch)
		}(job)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---- Start / Stop / Restart ----

func (srv *Server) postStartApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := srv.manager.Start(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/apps/%s", id), http.StatusSeeOther)
}

func (srv *Server) postStopApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := srv.manager.Stop(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/apps/%s", id), http.StatusSeeOther)
}

func (srv *Server) postRestartApp(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := srv.manager.Restart(id); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("/apps/%s", id), http.StatusSeeOther)
}

// ---- Health ----

func (srv *Server) getHealthStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	state := srv.manager.HealthStatus(id)
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"status":%q}`, state.String())
}

// ---- Helpers ----

func (srv *Server) mustGetApp(w http.ResponseWriter, r *http.Request) *store.App {
	id := r.PathValue("id")
	app, err := srv.store.Get(id)
	if err != nil {
		srv.serverError(w, err)
		return nil
	}
	if app == nil {
		http.NotFound(w, r)
		return nil
	}
	return app
}

func (srv *Server) render(w http.ResponseWriter, name string, data any) {
	t, ok := srv.pages[name]
	if !ok {
		http.Error(w, "template not found: "+name, http.StatusInternalServerError)
		return
	}
	// M5: pages contain sensitive app details (env var forms, deploy logs).
	// Never cache them — shared terminals and browser back-buttons must not
	// resurrect authenticated content from cache.
	srv.noStore(w)
	if err := t.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("template error (%s): %v", name, err)
		http.Error(w, "render error", http.StatusInternalServerError)
	}
}

// noStore sets anti-caching headers on sensitive responses (M5).
func (srv *Server) noStore(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Expires", "0")
}

// noStoreHandler wraps a handler so every response carries no-store headers.
func (srv *Server) noStoreHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.noStore(w)
		h.ServeHTTP(w, r)
	})
}

func (srv *Server) serverError(w http.ResponseWriter, err error) {
	log.Printf("server error: %v", err)
	http.Error(w, "internal server error", http.StatusInternalServerError)
}

func (srv *Server) parseAppForm(r *http.Request, existing *store.App) (*store.App, []string) {
	// Cap the request body so a malicious client cannot exhaust memory by
	// submitting an arbitrarily large form (M6). 64 KB is ample for app
	// configs, which are dominated by short env-var key/value pairs.
	r.Body = http.MaxBytesReader(nil, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		return &store.App{}, []string{"Could not parse form (request too large?)."}
	}

	app := &store.App{}
	if existing != nil {
		// Preserve fields that are set by the pull process, not by the user form.
		app.ID = existing.ID
		app.Status = existing.Status
		app.CreatedAt = existing.CreatedAt
		app.WorkDir = existing.WorkDir
		app.RootfsPath = existing.RootfsPath
	}

	app.Name = strings.TrimSpace(r.FormValue("name"))
	app.ImageRef = strings.TrimSpace(r.FormValue("image_ref"))
	// Health endpoint must be a root-relative path ("/health") — anything
	// else is rejected to prevent SSRF via the background health pinger.
	rawHealth := strings.TrimSpace(r.FormValue("health_endpoint"))
	healthValid := true
	if rawHealth != "" {
		if ep := store.SanitizeHealthEndpoint(rawHealth); ep != "" {
			app.HealthEndpoint = ep
		} else {
			healthValid = false
		}
	}

	// Entrypoint/command: preserve existing when field is blank (user didn't clear it)
	// but allow explicit clearing by submitting a space character.
	if ep := strings.TrimSpace(r.FormValue("entrypoint")); ep != "" {
		app.Entrypoint = strings.Fields(ep)
	} else if existing != nil {
		app.Entrypoint = existing.Entrypoint
	}
	if cmd := strings.TrimSpace(r.FormValue("command")); cmd != "" {
		app.Command = strings.Fields(cmd)
	} else if existing != nil {
		app.Command = existing.Command
	}

	portStr := strings.TrimSpace(r.FormValue("exposed_port"))
	if portStr != "" {
		if p, err := strconv.Atoi(portStr); err == nil {
			app.ExposedPort = p
		}
	}
	app.AutoStart = r.FormValue("auto_start") == "on"
	app.PruneAfterStart = r.FormValue("prune_after_start") == "on"
	app.PruneAfterStart = r.FormValue("prune_after_start") == "on"

	// Env vars: parallel arrays from form.
	keys := r.Form["env_key"]
	vals := r.Form["env_value"]
	for i, k := range keys {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		v := ""
		if i < len(vals) {
			v = vals[i]
		}
		app.EnvVars = append(app.EnvVars, store.EnvVar{Key: k, Value: v})
	}

	var errs []string
	if app.Name == "" {
		errs = append(errs, "Name is required.")
	}
	if len(app.Name) > 200 {
		errs = append(errs, "Name is too long (max 200 characters).")
	}
	if app.ImageRef == "" {
		errs = append(errs, "Image reference is required.")
	}
	if len(app.ImageRef) > 512 {
		errs = append(errs, "Image reference is too long (max 512 characters).")
	}
	if !healthValid {
		errs = append(errs, "Health endpoint must be a root-relative path like /health.")
	}
	if app.ExposedPort != 0 && (app.ExposedPort < 1 || app.ExposedPort > 65535) {
		errs = append(errs, "Exposed port must be between 1 and 65535.")
	}

	return app, errs
}
