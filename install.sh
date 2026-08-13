#!/bin/sh
# pocketpaas installer for Alpine Linux
# Usage: curl -fsSL https://raw.githubusercontent.com/foxy1402/pocketpaas-alpine/main/install.sh | sh
set -e

REPO="foxy1402/pocketpaas-alpine"
BIN="/usr/local/bin/pocketpaas"
DATA_DIR="/var/lib/pocketpaas"
LOG_FILE="/var/log/pocketpaas.log"
INIT_SCRIPT="/etc/init.d/pocketpaas"

# ── Platform detection ────────────────────────────────────────────────────────
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
case "$(uname -m)" in
  x86_64)        ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) printf 'Unsupported architecture: %s\n' "$(uname -m)" >&2; exit 1 ;;
esac

# ── Alpine check ──────────────────────────────────────────────────────────────
if [ ! -f /etc/alpine-release ]; then
  printf 'Warning: this installer is designed for Alpine Linux.\n'
  printf 'Detected: %s\n' "$(cat /etc/os-release 2>/dev/null | head -1 || uname -s)"
  printf 'Continuing anyway...\n\n'
fi

# ── Port availability check ─────────────────────────────────────────────────
port_in_use() {
  # NB: no `local` — this script must run under dash as well as ash/bash.
  _port="$1"
  _hex="$(printf '%04X' "$_port")"
  grep -qsE ":${_hex} " /proc/net/tcp /proc/net/tcp6 2>/dev/null && return 0
  if command -v ss >/dev/null 2>&1; then
    ss -tlnH 2>/dev/null | awk '{print $4}' | grep -qE ":${_port}$" && return 0
  fi
  return 1
}

# ── Terminal I/O helpers ──────────────────────────────────────────────────────
if [ -c /dev/tty ]; then
  TTY=/dev/tty
else
  TTY=/dev/stdin
fi

ask() {
  printf '  %-38s [%s]: ' "$1" "$2" >"$TTY"
  IFS= read -r _a <"$TTY"
  printf '%s' "${_a:-$2}"
}

ask_secret() {
  if [ -n "$2" ]; then
    _placeholder="$(printf '%s' "$2" | sed 's/./•/g')"
  else
    _placeholder="(blank)"
  fi
  printf '  %-38s [%s]: ' "$1" "$_placeholder" >"$TTY"
  stty -echo <"$TTY" 2>/dev/null || true
  IFS= read -r _a <"$TTY"
  stty echo  <"$TTY" 2>/dev/null || true
  printf '\n' >"$TTY"
  printf '%s' "${_a:-$2}"
}

# ── Banner ────────────────────────────────────────────────────────────────────
printf '\n'
printf '  ┌─────────────────────────────────────────┐\n'
printf '  │  pocketpaas  —  Alpine installer        │\n'
printf '  └─────────────────────────────────────────┘\n'
printf '\n'
printf '  Platform : %s/%s\n' "$OS" "$ARCH"
printf '  Binary   : %s\n'    "$BIN"
printf '  Data dir : %s\n'    "$DATA_DIR"
printf '  Init     : OpenRC\n'
printf '\n'

# ── Existing install detection ────────────────────────────────────────────────
WAS_RUNNING=""
UPDATE_ONLY=""
PREV_PASSWORD=""
PREV_PORT=""

if [ -f "$INIT_SCRIPT" ]; then
  PREV_PASSWORD="$(sed -n 's/^export DASHBOARD_PASSWORD=//p' "$INIT_SCRIPT" | sed "s/^'//;s/'$//" | sed "s/'\\\\''/'/g")"
  PREV_PORT="$(sed -n 's/^export PORT=//p' "$INIT_SCRIPT" | tr -d '"')"
fi

if command -v rc-service >/dev/null 2>&1 && rc-service pocketpaas status 2>/dev/null | grep -q started; then
  WAS_RUNNING=1
fi

if pgrep -f "$BIN" >/dev/null 2>&1; then
  WAS_RUNNING=1
fi

if [ -n "$WAS_RUNNING" ]; then
  printf '  pocketpaas is currently running.\n'
  _stop="$(ask 'Stop it before updating? (Y/n)' 'y')"
  case "$_stop" in
    n|N) printf '  Continuing without stopping.\n' ;;
    *)
      if command -v rc-service >/dev/null 2>&1; then
        rc-service pocketpaas stop 2>/dev/null || true
      else
        pkill -f "$BIN" 2>/dev/null || true
      fi
      sleep 1
      printf '  Stopped.\n'
      ;;
  esac
  printf '\n'
fi

if [ -f "$INIT_SCRIPT" ]; then
  printf '  Existing config found:\n'
  printf '    Port     : %s\n' "$PREV_PORT"
  printf '    Password : %s\n' "$(printf '%s' "$PREV_PASSWORD" | sed 's/./•/g')"
  printf '\n'

  _mode="$(ask 'Update binary only? (Y/n)' 'y')"
  case "$_mode" in
    n|N) UPDATE_ONLY="" ;;
    *)   UPDATE_ONLY=1 ;;
  esac
  printf '\n'
fi

if [ -n "$UPDATE_ONLY" ]; then
  DASHBOARD_PASSWORD="$PREV_PASSWORD"
  PORT="$PREV_PORT"
fi

# ── Step 1 — dashboard config ────────────────────────────────────────────────
if [ -z "$UPDATE_ONLY" ]; then

printf '  ── Dashboard config ─────────────────────\n\n'

_PW_DEFAULT="${PREV_PASSWORD:-changeme}"
DASHBOARD_PASSWORD="$(ask_secret 'Dashboard password' "$_PW_DEFAULT")"
while [ -z "$DASHBOARD_PASSWORD" ]; do
  printf '  Password cannot be empty.\n' >"$TTY"
  DASHBOARD_PASSWORD="$(ask_secret 'Dashboard password' '')"
done

while true; do
  PORT="$(ask 'HTTP port' "${PREV_PORT:-80}")"
  PORT="$(printf '%s' "$PORT" | tr -cd '0-9')"
  [ -z "$PORT" ] && PORT=80

  if [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then
    printf '  Invalid port number (must be 1-65535).\n' >"$TTY"
    continue
  fi

  if port_in_use "$PORT"; then
    printf '  Port %s is already in use.\n' "$PORT" >"$TTY"
    _ans="$(ask 'Use it anyway? (y/N)' 'n')"
    case "$_ans" in
      y|Y) printf '  Proceeding with port %s.\n' "$PORT" >"$TTY"; break ;;
      *)   continue ;;
    esac
  else
    printf '  Port %s is available.\n' "$PORT" >"$TTY"
    break
  fi
done

printf '\n'
fi # end interactive config

# ── Install dependencies ─────────────────────────────────────────────────────
if command -v apk >/dev/null 2>&1; then
  printf '==> Checking dependencies...\n'
  apk add --no-cache ca-certificates curl 2>/dev/null || true
fi

# ── Install binary ───────────────────────────────────────────────────────────
# Mode 0700: the data dir holds the SQLite database with env-var secrets
# in plaintext — only root may access it (audit H3).
mkdir -p "$DATA_DIR"
chmod 700 "$DATA_DIR"

printf '  ─────────────────────────────────────────\n\n'

DOWNLOAD_URL="https://github.com/$REPO/releases/latest/download/pocketpaas-$OS-$ARCH"
printf '==> Downloading binary...\n'
DOWNLOAD_OK=no
if curl -fsSL "$DOWNLOAD_URL" -o "$BIN" 2>/dev/null; then
  # Verify the release binary against its published SHA-256 checksum.
  # Without this, a tampered release asset would install a backdoored
  # server as root (audit M2). If the checksum file is missing we refuse
  # to trust the download and fall back to building from source.
  if curl -fsSL "$DOWNLOAD_URL.sha256" -o "$BIN.sha256" 2>/dev/null; then
    _expected="$(awk '{print $1}' "$BIN.sha256")"
    _actual="$(sha256sum "$BIN" | awk '{print $1}')"
    rm -f "$BIN.sha256"
    if [ "$_expected" = "$_actual" ]; then
      printf '==> Checksum verified.\n'
      DOWNLOAD_OK=yes
    else
      printf '✗ Checksum mismatch for %s — download may be tampered with.\n' "$BIN"
      rm -f "$BIN"
    fi
  else
    printf '==> No checksum file published; refusing to trust the download.\n'
    rm -f "$BIN"
  fi
fi

if [ "$DOWNLOAD_OK" = yes ]; then
  chmod 755 "$BIN"
  printf '==> Downloaded -> %s\n' "$BIN"
else
  printf '==> No verified release found; building from source...\n'

  if ! command -v go >/dev/null 2>&1; then
    if command -v apk >/dev/null 2>&1; then
      printf '==> Installing Go via apk...\n'
      apk add --no-cache go git 2>/dev/null || true
    fi
    if ! command -v go >/dev/null 2>&1; then
      # Keep in sync with the go directive in go.mod (1.25.11 at the time of
      # writing). The previous fallback (go1.23.4) predates it and would make
      # the subsequent build fail when go.dev/VERSION is unreachable.
      GO_VERSION="$(curl -fsSL https://go.dev/VERSION?m=text 2>/dev/null | head -1 || echo go1.25.11)"
      printf '==> Installing %s...\n' "$GO_VERSION"
      curl -fsSL "https://go.dev/dl/${GO_VERSION}.linux-${ARCH}.tar.gz" | tar -C /usr/local -xz
      export PATH="/usr/local/go/bin:$PATH"
    fi
    printf '==> Go installed.\n'
  fi

  TMP="$(mktemp -d)"
  printf '==> Cloning repository...\n'
  git clone --depth=1 "https://github.com/$REPO" "$TMP/src"
  printf '==> Building (this may take a minute)...\n'
  cd "$TMP/src"
  CGO_ENABLED=0 go build -ldflags="-s -w" -o "$BIN" ./cmd/server
  cd /
  rm -rf "$TMP"
  printf '==> Built from source -> %s\n' "$BIN"
fi

# ── Write OpenRC init script ─────────────────────────────────────────────────
_sq() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\''/g")"; }
_PW_Q="$(_sq "$DASHBOARD_PASSWORD")"

cat > "$INIT_SCRIPT" <<INITEOF
#!/sbin/openrc-run
# pocketpaas OpenRC service — generated by installer.
# Edit and restart: nano $INIT_SCRIPT && rc-service pocketpaas restart

name="pocketpaas"
description="pocketpaas — lightweight app runtime dashboard"

supervisor="supervise-daemon"
command="${BIN}"
supervise_daemon_args="--respawn-delay 3"

output_log="${LOG_FILE}"
error_log="${LOG_FILE}"

pidfile="/run/pocketpaas.pid"
required_dirs="${DATA_DIR}"

export DASHBOARD_PASSWORD=${_PW_Q}
export PORT="${PORT}"
export DATA_DIR="${DATA_DIR}"
export GOMEMLIMIT="80MiB"

depend() {
  need net
  after firewall
}
INITEOF
# Mode 0700: the init script embeds DASHBOARD_PASSWORD in plaintext (audit H3).
chmod 700 "$INIT_SCRIPT"

# ── Enable on boot ───────────────────────────────────────────────────────────
if command -v rc-update >/dev/null 2>&1; then
  rc-update add pocketpaas default 2>/dev/null || true
  printf '==> Service enabled on boot (rc-update add pocketpaas default)\n'
fi

# ── Done ─────────────────────────────────────────────────────────────────────
printf '\n'
printf '  ┌─────────────────────────────────────────┐\n'
printf '  │     Installation complete!              │\n'
printf '  └─────────────────────────────────────────┘\n'
printf '\n'
printf '  Start now:\n'
printf '    rc-service pocketpaas start\n'
printf '\n'
printf '  Service commands:\n'
printf '    rc-service pocketpaas start|stop|restart|status\n'
printf '\n'
printf '  View logs:\n'
printf '    tail -f %s\n' "$LOG_FILE"
printf '\n'
printf '  Edit settings:\n'
printf '    nano %s\n' "$INIT_SCRIPT"
printf '\n'
printf '  Memory limit: GOMEMLIMIT=80MiB (tune in init script)\n'
printf '\n'

# ── Restart if was running ───────────────────────────────────────────────────
if [ -n "$WAS_RUNNING" ]; then
  printf '  Restarting pocketpaas with new binary...\n'
  if command -v rc-service >/dev/null 2>&1; then
    rc-service pocketpaas start 2>/dev/null || true
  fi
  printf '  Restarted.\n'
  printf '\n'
fi
