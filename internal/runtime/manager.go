package runtime

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"

	"apphive/internal/store"
)

// HealthState represents the last known health check result.
type HealthState int

const (
	HealthUnknown HealthState = iota
	HealthOK
	HealthFailing
)

func (h HealthState) String() string {
	switch h {
	case HealthOK:
		return "ok"
	case HealthFailing:
		return "failing"
	default:
		return "unknown"
	}
}

// DeployState holds the log and completion signal for an active sequential deploy.
type DeployState struct {
	Log  *LogBuffer
	Done chan struct{}
}

// Manager controls the lifecycle of all app subprocesses.
type Manager struct {
	mu      sync.Mutex
	procs   map[string]*Process           // appID -> active process
	logs    map[string]*LogBuffer         // appID -> log buffer (persists across restarts)
	health  map[string]HealthState        // appID -> last health check result
	pulls   map[string]chan string        // appID -> pull-progress channel
	pingers map[string]context.CancelFunc // appID -> cancel func for health pinger
	deploy  *DeployState                  // non-nil when deploy is active or recently done
	store   *store.AppStore
	dataDir string

	shutdownOnce sync.Once
	shutdownCh   chan struct{} // closed when Shutdown begins
	shuttingDown bool
}

func NewManager(s *store.AppStore, dataDir string) *Manager {
	return &Manager{
		procs:      make(map[string]*Process),
		logs:       make(map[string]*LogBuffer),
		health:     make(map[string]HealthState),
		pulls:      make(map[string]chan string),
		pingers:    make(map[string]context.CancelFunc),
		store:      s,
		dataDir:    dataDir,
		shutdownCh: make(chan struct{}),
	}
}

// StartDeploy marks the start of a sequential deploy and returns its state.
// Returns nil if a deploy is already in progress.
func (m *Manager) StartDeploy() *DeployState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deploy != nil {
		select {
		case <-m.deploy.Done:
			// Previous deploy finished — allow a new one.
		default:
			return nil // still running
		}
	}
	// Note: the check-and-replace happens under m.mu, so two concurrent
	// callers can never both acquire the deploy slot.
	m.deploy = &DeployState{
		Log:  newLogBuffer(),
		Done: make(chan struct{}),
	}
	return m.deploy
}

// FinishDeploy signals the sequential deploy as complete.
func (m *Manager) FinishDeploy() {
	m.mu.Lock()
	d := m.deploy
	m.mu.Unlock()
	if d != nil {
		select {
		case <-d.Done:
		default:
			close(d.Done)
		}
	}
}

// CurrentDeploy returns the most recent deploy state (may be finished), or nil.
func (m *Manager) CurrentDeploy() *DeployState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.deploy
}

// LogBuffer returns (creating if necessary) the log buffer for an app.
func (m *Manager) LogBuffer(appID string) *LogBuffer {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logs[appID] == nil {
		m.logs[appID] = newLogBuffer()
	}
	return m.logs[appID]
}

// Start starts the app subprocess.
func (m *Manager) Start(appID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.shuttingDown {
		return fmt.Errorf("server is shutting down")
	}

	if _, ok := m.procs[appID]; ok {
		return fmt.Errorf("app is already running")
	}

	app, err := m.store.Get(appID)
	if err != nil || app == nil {
		return fmt.Errorf("app not found")
	}
	if app.Status == store.StatusPulling {
		return fmt.Errorf("image pull in progress")
	}

	if m.logs[appID] == nil {
		m.logs[appID] = newLogBuffer()
	}

	proc, err := startProcess(app, m.logs[appID])
	if err != nil {
		_ = m.store.UpdateStatus(appID, store.StatusError)
		return err
	}

	// Register the process under the lock (still held) so a concurrent Stop
	// can never miss an already-spawned process.
	m.procs[appID] = proc
	_ = m.store.UpdateStatus(appID, store.StatusRunning)
	_ = m.store.SetLastStarted(appID)

	// Watch the process in a goroutine; update status when it exits.
	go func() {
		exitErr := proc.wait()
		// Only after the map entry is gone is the stop "complete". Stop()
		// waits on proc.done, so closing it here (not in wait()) guarantees
		// a subsequent Start/Restart never sees the stale procs entry.
		m.mu.Lock()
		delete(m.procs, appID)
		m.mu.Unlock()
		close(proc.done)

		if proc.isStopping() {
			// Intentional stop — don't overwrite the status set by Stop().
			return
		}
		if exitErr != nil {
			log.Printf("app %s exited with error: %v", appID, exitErr)
			_ = m.store.UpdateStatus(appID, store.StatusCrashed)
		} else {
			_ = m.store.UpdateStatus(appID, store.StatusStopped)
		}
	}()

	// Prune rootfs after a short delay if requested.
	// On Linux a running process keeps its loaded files open even after the
	// directory is deleted — the disk space is freed immediately.
	if app.PruneAfterStart && app.RootfsPath != "" {
		rootfs := app.RootfsPath
		go func() {
			time.Sleep(3 * time.Second)
			if !m.IsRunning(appID) {
				// Crashed immediately — keep rootfs for debugging.
				return
			}
			if err := PruneRootfsKeepDNS(rootfs); err != nil {
				log.Printf("prune rootfs %s: %v", appID, err)
				return
			}
			log.Printf("pruned rootfs for app %s (%s, kept /etc for DNS)", appID, rootfs)
			_ = m.store.UpdateRootfsPath(appID, "")
		}()
	}

	return nil
}

// Stop stops the app subprocess. It sends SIGTERM, waits up to 10 s, then
// escalates to SIGKILL so a SIGTERM-resistant app cannot leave a stale procs
// entry that blocks the next Start.
func (m *Manager) Stop(appID string) error {
	m.mu.Lock()
	proc, ok := m.procs[appID]
	m.mu.Unlock()

	if !ok {
		return fmt.Errorf("app is not running")
	}

	proc.stop()

	stopped := waitDone(proc, 10*time.Second)
	if !stopped {
		// Escalate to SIGKILL; the reaper frees the map slot when the process
		// finally exits, so a subsequent Start never sees the stale entry.
		proc.kill()
		waitDone(proc, 5*time.Second)
	}

	_ = m.store.UpdateStatus(appID, store.StatusStopped)
	return nil
}

// Restart stops then starts the app.
func (m *Manager) Restart(appID string) error {
	m.mu.Lock()
	_, running := m.procs[appID]
	m.mu.Unlock()

	if running {
		if err := m.Stop(appID); err != nil {
			return err
		}
	}
	return m.Start(appID)
}

// IsRunning returns true if the app subprocess is active.
func (m *Manager) IsRunning(appID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.procs[appID]
	return ok
}

// ReservePull atomically claims the exclusive pull slot for appID and
// returns the progress channel to send on. Callers must invoke finish
// exactly once when the pull completes; finish closes the channel and
// unregisters it.
//
//	progress, finish, ok := mgr.ReservePull(id)
//	if !ok { /* pull already in progress */ }
//	defer finish()
//
// Claiming under a single lock acquisition closes the race where two
// concurrent pull requests for the same app could both pass a separate
// "is a pull active?" check: previously both goroutines would then
// OpenPullChannel (the second overwriting the first's map entry) and the
// first's deferred ClosePullChannel would close the second's channel —
// panicking on send-to-closed-channel — and both would extract into the
// same rootfs directory concurrently.
func (m *Manager) ReservePull(appID string) (progress chan string, finish func(), ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, busy := m.pulls[appID]; busy {
		return nil, nil, false
	}
	ch := make(chan string, 64)
	m.pulls[appID] = ch
	finish = func() {
		m.mu.Lock()
		if m.pulls[appID] == ch {
			delete(m.pulls, appID)
		}
		m.mu.Unlock()
		close(ch) // only finish closes it, and it runs exactly once
	}
	return ch, finish, true
}

// PullChannel returns the active pull progress channel, or nil.
func (m *Manager) PullChannel(appID string) chan string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.pulls[appID]
}

// IsPulling reports whether a pull is in progress for the given app.
func (m *Manager) IsPulling(appID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.pulls[appID]
	return ok
}

// RemoveApp cleans up all in-memory state for a deleted app.
func (m *Manager) RemoveApp(appID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.logs, appID)
	delete(m.health, appID)
	if cancel, ok := m.pingers[appID]; ok {
		cancel()
		delete(m.pingers, appID)
	}
}

// StartHealthPinger begins a background goroutine that pings the app's health
// endpoint every 30 s. Any existing pinger for the same app is cancelled first.
func (m *Manager) StartHealthPinger(app *store.App) {
	if app.HealthEndpoint == "" || app.ExposedPort == 0 {
		return
	}
	if app.ExposedPort <= 0 || app.ExposedPort > 65535 {
		return
	}
	// HealthEndpoint must be a root-relative path (validated at form parse
	// and on import); defend in depth in case a value comes from elsewhere.
	ep := store.SanitizeHealthEndpoint(app.HealthEndpoint)
	if ep == "" {
		return
	}
	url := fmt.Sprintf("http://localhost:%d%s", app.ExposedPort, ep)

	m.mu.Lock()
	if cancel, ok := m.pingers[app.ID]; ok {
		cancel() // stop old pinger
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.pingers[app.ID] = cancel
	m.mu.Unlock()

	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		// Redirects are disabled: following a 3xx would let an app bounce
		// the health check to an arbitrary external host (SSRF).
		client := &http.Client{
			Timeout: 2 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				state := HealthFailing
				if m.IsRunning(app.ID) {
					resp, err := client.Get(url)
					if err == nil && resp.StatusCode < 400 {
						state = HealthOK
					}
					if resp != nil {
						resp.Body.Close()
					}
				}
				m.mu.Lock()
				m.health[app.ID] = state
				m.mu.Unlock()
			}
		}
	}()
}

// HealthStatus returns the last known health check state (unknown/ok/failing).
func (m *Manager) HealthStatus(appID string) HealthState {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.health[appID]
}

// SignalShutdown closes the shutdown channel (idempotently), waking SSE
// handlers and in-flight deploys so they terminate before the HTTP drain.
func (m *Manager) SignalShutdown() {
	m.shutdownOnce.Do(func() { close(m.shutdownCh) })
}

// ShutdownChan returns a channel that is closed when shutdown begins.
func (m *Manager) ShutdownChan() <-chan struct{} {
	return m.shutdownCh
}

// ShutdownContext returns a context that is cancelled when shutdown begins.
func (m *Manager) ShutdownContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-m.shutdownCh:
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx
}

// Shutdown stops all health pingers and terminates every running app process,
// waiting up to timeout in total for them to exit. Processes still alive at
// the deadline are force-killed, and processes started mid-shutdown (e.g. by
// an in-flight deploy) are swept up and stopped too, so nothing is orphaned.
func (m *Manager) Shutdown(timeout time.Duration) {
	m.SignalShutdown()

	m.mu.Lock()
	for id, cancel := range m.pingers {
		cancel()
		delete(m.pingers, id)
	}
	m.shuttingDown = true
	stopping := make(map[*Process]struct{}, len(m.procs))
	initial := make([]*Process, 0, len(m.procs))
	for _, p := range m.procs {
		stopping[p] = struct{}{}
		initial = append(initial, p)
	}
	m.mu.Unlock()

	// Signal everything first so the processes exit in parallel.
	for _, p := range initial {
		p.stop()
	}

	deadline := time.Now().Add(timeout)
	for {
		// Stop any processes that appeared since the last sweep (e.g. started
		// by an in-flight deploy after the initial snapshot).
		m.mu.Lock()
		var fresh []*Process
		for _, p := range m.procs {
			if _, ok := stopping[p]; !ok {
				stopping[p] = struct{}{}
				fresh = append(fresh, p)
			}
		}
		left := len(m.procs)
		m.mu.Unlock()

		for _, p := range fresh {
			p.stop()
		}

		if left == 0 {
			return
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		poll := 100 * time.Millisecond
		if poll > remaining {
			poll = remaining
		}
		time.Sleep(poll)
	}

	// Deadline hit with processes still alive: escalate to SIGKILL. They run
	// in their own sessions, so server exit alone would not take them down.
	m.mu.Lock()
	survivors := make([]*Process, 0, len(m.procs))
	for _, p := range m.procs {
		survivors = append(survivors, p)
	}
	m.mu.Unlock()
	for _, p := range survivors {
		p.kill()
	}

	// Give the reaper a moment to collect the killed processes.
	collectDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(collectDeadline) {
		m.mu.Lock()
		left := len(m.procs)
		m.mu.Unlock()
		if left == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitDone waits up to d for p's done channel and reports whether it closed.
func waitDone(p *Process, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.done:
		return true
	case <-timer.C:
		return false
	}
}
