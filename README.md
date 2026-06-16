# pocketpaas-alpine

A lightweight personal app runtime for Alpine Linux. Pull OCI images from GHCR,
Docker Hub, or any registry, and run them as isolated native processes — no
Docker daemon required. Designed for low-memory KVM instances (128MB RAM).

---

## Install on Alpine Linux

```bash
curl -fsSL https://raw.githubusercontent.com/foxy1402/pocketpaas-alpine/main/install.sh | sh
```

The installer will:
1. Prompt for a dashboard password and HTTP port (default: 80).
2. Download a pre-built static binary, or build from source if none is found.
3. Install `ca-certificates` via `apk`.
4. Create an OpenRC init script at `/etc/init.d/pocketpaas`.
5. Enable the service on boot via `rc-update`.

---

## Service Management

```bash
# Start / stop / restart
rc-service pocketpaas start
rc-service pocketpaas stop
rc-service pocketpaas restart

# Check status
rc-service pocketpaas status

# View logs
tail -f /var/log/pocketpaas.log
```

The service starts automatically on boot. Edit the init script to change
settings:

```bash
nano /etc/init.d/pocketpaas
rc-service pocketpaas restart
```

---

## How It Works

1. **Pull** — downloads an OCI image directly from a registry (no Docker
   daemon needed) and extracts the filesystem to `/var/lib/pocketpaas/apps/<id>/rootfs`.
2. **Run** — launches the app binary inside a `chroot` using the extracted
   filesystem. Each app runs as an isolated subprocess with its own env vars.
3. **Manage** — start, stop, restart, view logs, and configure apps from a
   web dashboard on port 80.

### Alpine / musl Compatibility

- **Alpine-based images** (musl libc): run natively via chroot with zero
  overhead.
- **Debian/Ubuntu images** (glibc): the runtime detects the ELF interpreter
  (`PT_INTERP`) and wraps the binary with the image's own dynamic linker,
  so glibc binaries run correctly on a musl host.

---

## Memory Tuning

The dashboard is tuned for 128MB RAM systems:

| Setting | Value | Purpose |
|---------|-------|---------|
| `GOMEMLIMIT` | `80MiB` | Soft memory cap — Go runtime stays under 80MB, leaving ~48MB for OS + apps |
| Log buffer | 300 lines | Reduces GC pressure vs default 1000 |
| Health check | 30s interval | Fewer HTTP requests than default 15s |
| Stats poll | 10s interval | Fewer `/proc` reads |

To adjust the memory limit, edit `/etc/init.d/pocketpaas` and change the
`GOMEMLIMIT` export.

---

## Environment Variables

| Variable | Required | Default | Description |
|----------|----------|---------|-------------|
| `DASHBOARD_PASSWORD` | Yes | — | Login password for the web dashboard |
| `DATA_DIR` | No | `/var/lib/pocketpaas` | Where SQLite DB and extracted rootfs live |
| `PORT` | No | `80` | HTTP listen port |
| `REGISTRY_USER` | No | — | Username for private registry auth |
| `REGISTRY_PASSWORD` | No | — | Password for private registry auth |
| `GOMEMLIMIT` | No | `80MiB` | Go runtime memory soft limit |

---

## Features

- **App management** — create, edit, delete apps with OCI image references
- **Image pull** — pulls directly from Docker Hub, GHCR, or any OCI registry
- **Native process isolation** — each app runs chrooted with isolated env vars
- **Live log streaming** — last 300 lines buffered; streamed live via SSE
- **Health checks** — optional HTTP ping every 30s; shown as a status dot
- **Export / Import** — JSON backup of all app configs and env vars
- **Sequential Deploy** — import and deploy apps one by one (pull -> start ->
  prune rootfs -> next), preventing OOM on low-memory systems
- **System stats** — live CPU % and RAM usage in the dashboard nav bar
- **Auto-start** — apps start automatically when the dashboard boots
- **OpenRC integration** — proper service management with boot persistence

---

## Updating

Re-run the installer. It detects the existing config and running instance:

```bash
curl -fsSL https://raw.githubusercontent.com/foxy1402/pocketpaas-alpine/main/install.sh | sh
```

Choosing "Update binary only" preserves your password, port, and settings.

---

## Building Locally

```bash
CGO_ENABLED=0 go build -ldflags="-s -w" -o pocketpaas ./cmd/server
DASHBOARD_PASSWORD=secret ./pocketpaas
```

Requires Go 1.25+. Produces a fully static binary (~12-14MB).

---

## Project Layout

```
cmd/server/          Entry point + embedded web assets
  web/
    static/          CSS, HTMX
    templates/       HTML templates
internal/
  auth/              Session management
  api/               HTTP handlers
  registry/          OCI image pull + extraction
  runtime/           Subprocess manager + log buffer
  store/             SQLite persistence
  portability/       Export / Import
  sysinfo/           CPU & RAM stats (Linux /proc)
```

---

## Security Notes

- Session tokens are stored in memory only — a restart invalidates all sessions.
- Env var values are stored as plaintext in SQLite and in JSON exports.
- Designed for personal / trusted-network use.
