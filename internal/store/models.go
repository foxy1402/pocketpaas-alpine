package store

import (
	"strings"
	"time"
)

type AppStatus string

const (
	StatusStopped AppStatus = "stopped"
	StatusPulling AppStatus = "pulling"
	StatusRunning AppStatus = "running"
	StatusCrashed AppStatus = "crashed"
	StatusError   AppStatus = "error"
)

type EnvVar struct {
	Key   string
	Value string
}

type App struct {
	ID              string
	Name            string
	ImageRef        string
	Entrypoint      []string
	Command         []string
	EnvVars         []EnvVar
	WorkDir         string // container-internal working directory (image WORKDIR, e.g. "/app")
	RootfsPath      string // host path to extracted image filesystem (e.g. "/data/apps/id/rootfs")
	Status          AppStatus
	AutoStart       bool
	ExposedPort     int
	HealthEndpoint  string
	PruneAfterStart bool // delete rootfs after app starts (frees disk on ephemeral storage)
	CreatedAt       time.Time
	UpdatedAt       time.Time
	LastStarted     *time.Time
}

// SanitizeHealthEndpoint normalizes a user-supplied health check path into a
// safe, root-relative URL path. The value is interpolated into
// "http://localhost:<port><path>", so anything that is not a plain path —
// credentials (host@), absolute URLs, queries, fragments, CRLF — must be
// rejected to prevent SSRF (e.g. "/@evil.com" would repoint the URL host).
// Returns "" when the value is unusable.
func SanitizeHealthEndpoint(ep string) string {
	ep = strings.TrimSpace(ep)
	if ep == "" {
		return ""
	}
	// Reject CR/LF outright (header/request splitting).
	if strings.ContainsAny(ep, "\r\n") {
		return ""
	}
	// Must be root-relative; no scheme, host, or credentials allowed.
	if !strings.HasPrefix(ep, "/") {
		return ""
	}
	// Drop query/fragment — the check only needs the path.
	if i := strings.IndexAny(ep, "?#"); i >= 0 {
		ep = ep[:i]
	}
	if ep == "" {
		return ""
	}
	// Collapse a trailing slash except for the root itself.
	if len(ep) > 1 {
		ep = strings.TrimRight(ep, "/")
		if ep == "" {
			ep = "/"
		}
	}
	return ep
}
