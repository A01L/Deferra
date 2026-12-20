#!/usr/bin/env bash
# Deferra installer.
#   sudo ./install.sh            install, or update an existing install (asks first)
#   sudo ./install.sh --yes      non-interactive: install, or update keeping jobs and settings
#   sudo ./install.sh --port 8090
# Run it again from a fresh clone to update: scheduled jobs and settings are kept.
set -euo pipefail

APP=deferra
BIN=/usr/local/bin/deferra
CONF_DIR=/etc/deferra
CONF=$CONF_DIR/deferra.conf
DATA_DIR=/var/lib/deferra
UNIT=/etc/systemd/system/deferra.service
SVC_USER=deferra
DEFAULT_PORT=7979
MIN_GO=1.22
GO_FALLBACK=1.22.12

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
VERSION="$(tr -d ' \n\r' < "$REPO_DIR/VERSION" 2>/dev/null || echo dev)"

ASSUME_YES=0
PORT=""
NO_START=0
NO_SYSTEMD=${DEFERRA_NO_SYSTEMD:-0}

c_b=$'\e[1m'; c_g=$'\e[32m'; c_y=$'\e[33m'; c_r=$'\e[31m'; c_0=$'\e[0m'
[ -t 1 ] || { c_b=; c_g=; c_y=; c_r=; c_0=; }
say()  { printf '%s\n' "$*"; }
step() { printf '%s==>%s %s\n' "$c_b" "$c_0" "$*"; }
ok()   { printf '%s  ok%s %s\n' "$c_g" "$c_0" "$*"; }
warn() { printf '%s  ! %s%s\n' "$c_y" "$*" "$c_0" >&2; }
die()  { printf '%serror:%s %s\n' "$c_r" "$c_0" "$*" >&2; exit 1; }

usage() {
  cat <<USAGE
Deferra $VERSION installer

  sudo ./install.sh [--yes] [--port N] [--no-start]

  --yes, -y     Do not ask. Fresh server: install with defaults.
                Installed already: update and KEEP scheduled jobs and settings.
  --port N      API port for a fresh install (default $DEFAULT_PORT, localhost only).
  --no-start    Install files but do not start the service.
  -h, --help    This help.

Files: $BIN, $CONF, $DATA_DIR (jobs), $UNIT
Remove: sudo ./uninstall.sh   (keeps jobs unless --purge)
USAGE
}

ORIG_ARGS=("$@")
while [ $# -gt 0 ]; do
  case "$1" in
    -y|--yes) ASSUME_YES=1 ;;
    --port) PORT="${2:-}"; shift ;;
    --port=*) PORT="${1#*=}" ;;
    --no-start) NO_START=1 ;;
    -h|--help) usage; exit 0 ;;
    *) die "unknown option: $1 (see --help)" ;;
  esac
  shift
done

# ---------- root ----------
if [ "$(id -u)" -ne 0 ]; then
  if command -v sudo >/dev/null 2>&1; then
    exec sudo -E bash "$0" ${ORIG_ARGS[@]+"${ORIG_ARGS[@]}"}
  fi
  die "run as root: sudo ./install.sh"
fi

# ---------- prompts (work also with curl | bash) ----------
TTY=""
if [ "$ASSUME_YES" -eq 0 ]; then
  if [ -t 0 ]; then TTY=/dev/stdin
  elif [ -r /dev/tty ] && (exec </dev/tty) 2>/dev/null; then TTY=/dev/tty
  else ASSUME_YES=1; warn "no terminal: running as --yes"; fi
fi
ask() { # ask "question" default -> REPLY
  local q="$1" def="${2:-}"
  if [ "$ASSUME_YES" -eq 1 ]; then REPLY="$def"; return; fi
  printf '%s' "$q" > /dev/tty 2>/dev/null || printf '%s' "$q"
  IFS= read -r REPLY < "$TTY" || REPLY=""
  [ -n "$REPLY" ] || REPLY="$def"
}

# ---------- checks ----------
[ "$(uname -s)" = "Linux" ] || die "Deferra installs on Linux only"
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) die "unsupported CPU $(uname -m) (amd64 and arm64 are supported)" ;;
esac
HAVE_SYSTEMD=0
if [ "$NO_SYSTEMD" != 1 ] && command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  HAVE_SYSTEMD=1
fi

port_busy() {
  if command -v ss >/dev/null 2>&1; then ss -Hltn "sport = :$1" 2>/dev/null | grep -q . && return 0 || return 1; fi
  (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null && return 0 || return 1
}
rand_hex() { # rand_hex BYTES
  if command -v openssl >/dev/null 2>&1; then openssl rand -hex "$1"
  else head -c "$1" /dev/urandom | od -An -tx1 | tr -d ' \n'; fi
}
conf_get() { # conf_get key file
  sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" "$2" 2>/dev/null | tail -1 | tr -d "\"'\r"
}

# ---------- existing install? ----------
INSTALLED=0
OLD_VERSION=""
if [ -x "$BIN" ] || [ -f "$UNIT" ] || [ -f "$CONF" ]; then
  INSTALLED=1
  OLD_VERSION="$("$BIN" version 2>/dev/null | awk '{print $2}' || true)"
fi

say ""
say "${c_b}Deferra $VERSION${c_0} — delayed and scheduled webhooks"
say ""

MODE=install
if [ "$INSTALLED" -eq 1 ]; then
  OLD_DATA="$(conf_get data_dir "$CONF")"; OLD_DATA="${OLD_DATA:-$DATA_DIR}"
  PENDING="$("$BIN" --config "$CONF" count --status pending 2>/dev/null || echo "?")"
  say "Deferra is already installed on this server."
  say "  installed version : ${OLD_VERSION:-unknown}"
  say "  new version       : $VERSION"
  say "  config            : $CONF"
  say "  jobs              : $OLD_DATA  (pending: $PENDING)"
  say ""
  say "  1) Reinstall / update — keep scheduled jobs and settings  (recommended)"
  say "  2) Clean install — DELETE all jobs and settings, start from zero"
  say "  3) Cancel"
  ask "Choose [1]: " 1
  case "$REPLY" in
    1|"") MODE=update ;;
    2)
      ask "This deletes all jobs and the API token. Type DELETE to confirm: " ""
      [ "$REPLY" = "DELETE" ] || die "not confirmed, nothing changed"
      MODE=clean ;;
    *) say "Cancelled, nothing changed."; exit 0 ;;
  esac
fi

# ---------- build or pick the binary ----------
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

ver_ge() { [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -1)" = "$2" ]; }
go_ok() {
  local g="$1" v
  v="$("$g" env GOVERSION 2>/dev/null | sed 's/^go//')" || return 1
  [ -n "$v" ] && ver_ge "$v" "$MIN_GO"
}
build_with() {
  local g="$1"
  step "Building deferra $VERSION with $("$g" env GOVERSION)"
  ( cd "$REPO_DIR" && CGO_ENABLED=0 GOFLAGS=-mod=vendor GOTOOLCHAIN=local \
      "$g" build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$TMP/deferra" ./cmd/deferra )
}

GO=""
for g in go /usr/local/go/bin/go /usr/lib/go/bin/go; do
  if command -v "$g" >/dev/null 2>&1 && go_ok "$(command -v "$g")"; then GO="$(command -v "$g")"; break; fi
done

if [ -n "$GO" ]; then
  build_with "$GO"
elif [ -f "$REPO_DIR/dist/deferra-linux-$ARCH" ]; then
  step "Using prebuilt binary dist/deferra-linux-$ARCH"
  cp "$REPO_DIR/dist/deferra-linux-$ARCH" "$TMP/deferra"
  chmod +x "$TMP/deferra"
else
  step "Go $MIN_GO+ not found: downloading a temporary Go toolchain (removed after the build)"
  GOV="$(curl -fsSL 'https://go.dev/VERSION?m=text' 2>/dev/null | head -1 | sed 's/^go//' || true)"
  [ -n "$GOV" ] || GOV="$GO_FALLBACK"
  URL="https://go.dev/dl/go$GOV.linux-$ARCH.tar.gz"
  if command -v curl >/dev/null 2>&1; then curl -fsSL "$URL" -o "$TMP/go.tgz"
  elif command -v wget >/dev/null 2>&1; then wget -qO "$TMP/go.tgz" "$URL"
  else die "need curl or wget to download Go (or install Go $MIN_GO+ yourself)"; fi
  tar -C "$TMP" -xzf "$TMP/go.tgz"
  GOPATH="$TMP/gopath" GOCACHE="$TMP/gocache" build_with "$TMP/go/bin/go"
fi
"$TMP/deferra" version >/dev/null || die "the built binary does not run"
ok "binary ready ($("$TMP/deferra" version))"

# ---------- helpers ----------
stop_service() {
  if [ "$HAVE_SYSTEMD" -eq 1 ] && systemctl is-active --quiet "$APP" 2>/dev/null; then
    step "Stopping the service (jobs in progress finish first)"
    systemctl stop "$APP"
    ok "stopped"
  elif pgrep -x deferra >/dev/null 2>&1; then
    step "Stopping the running deferra process"
    pkill -TERM -x deferra || true
    for _ in $(seq 1 60); do pgrep -x deferra >/dev/null || break; sleep 0.5; done
    ok "stopped"
  fi
}

install_binary() {
  install -m 0755 "$TMP/deferra" "$BIN.new"
  mv -f "$BIN.new" "$BIN"
  ok "installed $BIN"
}

ensure_user() {
  if ! id "$SVC_USER" >/dev/null 2>&1; then
    useradd --system --home-dir "$DATA_DIR" --no-create-home --shell /usr/sbin/nologin "$SVC_USER" 2>/dev/null \
      || useradd --system --home-dir "$DATA_DIR" --shell /bin/false "$SVC_USER"
    ok "created system user $SVC_USER"
  fi
}

write_unit() {
  local data="$1"
  [ "$HAVE_SYSTEMD" -eq 1 ] || return 0
  cat > "$UNIT" <<UNITEOF
[Unit]
Description=Deferra - delayed and scheduled webhooks
Documentation=https://github.com/A01L/Deferra
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SVC_USER
Group=$SVC_USER
ExecStart=$BIN serve --config $CONF
Restart=always
RestartSec=2
TimeoutStopSec=30
KillSignal=SIGTERM
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
PrivateDevices=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
LockPersonality=true
CapabilityBoundingSet=
ReadWritePaths=$data

[Install]
WantedBy=multi-user.target
UNITEOF
  systemctl daemon-reload
  ok "systemd unit $UNIT"
}

backup_db() {
  local data="$1" db="$1/jobs.db"
  [ -f "$db" ] || return 0
  mkdir -p "$data/backups"
  local dst="$data/backups/jobs-$(date +%Y%m%d-%H%M%S).db"
  cp -p "$db" "$dst"
  chown "$SVC_USER:$SVC_USER" "$data/backups" "$dst" 2>/dev/null || true
  # keep the 5 newest backups
  ls -1t "$data"/backups/jobs-*.db 2>/dev/null | tail -n +6 | xargs -r rm -f
  ok "backup of jobs: $dst"
}

start_and_check() {
  local listen="$1"
  if [ "$NO_START" -eq 1 ]; then warn "not started (--no-start). Start: sudo deferra start"; return 0; fi
  if [ "$HAVE_SYSTEMD" -eq 1 ]; then
    systemctl enable "$APP" >/dev/null 2>&1 || true
    systemctl restart "$APP"
  else
    warn "systemd not found: start the service yourself, e.g.  sudo -u $SVC_USER $BIN serve --config $CONF"
    return 0
  fi
  for _ in $(seq 1 40); do
    if curl -fsS "http://$listen/health" >/dev/null 2>&1 || "$BIN" --config "$CONF" ports 2>/dev/null | grep -q listening; then
      ok "service is up on $listen"
      return 0
    fi
    sleep 0.25
  done
  journalctl -u "$APP" -n 30 --no-pager 2>/dev/null || true
  die "service did not start; see the log above (sudo deferra logs -n 50)"
}

# ---------- update: keep jobs and settings ----------
if [ "$MODE" = update ]; then
  "$TMP/deferra" --config "$CONF" check >/dev/null 2>&1 || warn "current config has problems: $("$TMP/deferra" --config "$CONF" check 2>&1 || true)"
  ensure_user
  stop_service
  backup_db "$OLD_DATA"
  install_binary
  write_unit "$OLD_DATA"
  chown -R "$SVC_USER:$SVC_USER" "$OLD_DATA"
  LISTEN="$(conf_get listen "$CONF")"; LISTEN="${LISTEN:-127.0.0.1:$DEFAULT_PORT}"
  start_and_check "$LISTEN"
  say ""
  say "${c_g}Updated ${OLD_VERSION:-previous version} -> $VERSION.${c_0} Jobs and settings were kept."
  [ "$NO_START" -eq 1 ] || [ "$HAVE_SYSTEMD" -eq 0 ] || "$BIN" --config "$CONF" status || true
  exit 0
fi

# ---------- clean: remove old data first ----------
if [ "$MODE" = clean ]; then
  stop_service
  backup_db "$OLD_DATA"
  step "Removing old jobs and settings"
  rm -f "$OLD_DATA/jobs.db" "$CONF"
  ok "removed (one last backup is in $OLD_DATA/backups)"
fi

# ---------- fresh install ----------
if [ -z "$PORT" ]; then
  PORT=$DEFAULT_PORT
  while port_busy "$PORT"; do PORT=$((PORT + 1)); done
  [ "$PORT" = "$DEFAULT_PORT" ] || warn "port $DEFAULT_PORT is busy, using $PORT"
  ask "API port (localhost only) [$PORT]: " "$PORT"
  PORT="$REPLY"
fi
case "$PORT" in ''|*[!0-9]*) die "bad port: $PORT" ;; esac
[ "$PORT" -ge 1024 ] && [ "$PORT" -le 65535 ] || die "port must be 1024-65535"
port_busy "$PORT" && die "port $PORT is already in use"

TZ_NAME="$(timedatectl show -p Timezone --value 2>/dev/null || cat /etc/timezone 2>/dev/null || echo Local)"
[ -n "$TZ_NAME" ] || TZ_NAME=Local

ensure_user
step "Creating directories"
install -d -m 0750 -o root -g "$SVC_USER" "$CONF_DIR"
install -d -m 0750 -o "$SVC_USER" -g "$SVC_USER" "$DATA_DIR"
ok "$CONF_DIR, $DATA_DIR"

TOKEN="$(rand_hex 24)"
SECRET="$(rand_hex 32)"
step "Writing $CONF"
umask 027
cat > "$CONF" <<CONFEOF
# Deferra settings. After changes: sudo deferra restart
# Durations: 30s, 10m, 2h, 7d.

# API address. Only loopback addresses are accepted (127.0.0.1 or ::1).
listen = 127.0.0.1:$PORT

# Apps send it as header: Authorization: Bearer <token>   (show it: sudo deferra token)
token = $TOKEN

# Outgoing requests carry X-Deferra-Signature: sha256=HMAC(secret, timestamp + "." + payload).
# Leave empty to disable signing.
signing_secret = $SECRET

# Where jobs are stored (kept when you reinstall).
data_dir = $DATA_DIR

# Timezone for times without an offset and for cron jobs (e.g. Asia/Almaty). Local = server zone.
timezone = $TZ_NAME

# Parallel deliveries.
workers = 16

# Default timeout of one request to the target.
request_timeout = 30s

# Attempts per run (1 = no retries). Retries happen on network errors and timeouts.
max_attempts = 5
retry_backoff = 30s
retry_max_backoff = 1h
# Also retry when the target answers 500-599 (jobs can override with retry_on_5xx).
retry_on_5xx = false

# Allow targets on localhost / private networks (10.x, 192.168.x ...).
# Set to false if job URLs can come from outside users (SSRF protection).
allow_private_targets = true

# Jobs whose time passed while the service was stopped: run (right away) or skip.
missed_policy = run

# How long finished jobs (done, failed, cancelled) are kept.
retention = 7d

# Limits.
max_payload_bytes = 1048576
max_response_bytes = 2048

log_level = info
CONFEOF
chown root:"$SVC_USER" "$CONF"
chmod 0640 "$CONF"
ok "config written (token and signing secret generated)"

install_binary
write_unit "$DATA_DIR"
start_and_check "127.0.0.1:$PORT"

say ""
say "${c_g}${c_b}Deferra $VERSION is installed.${c_0}"
say ""
say "  API      : http://127.0.0.1:$PORT  (localhost only)"
say "  Token    : $TOKEN"
say "  Config   : $CONF"
say "  Jobs     : $DATA_DIR"
say ""
say "  Try it   : sudo deferra add --url https://example.com/hook --in 1m --data '{\"hello\":\"world\"}'"
say "  Status   : sudo deferra status"
say "  Help     : deferra --help"
say ""
say "  From your app:"
say "    curl -s http://127.0.0.1:$PORT/v1/jobs -H 'Authorization: Bearer $TOKEN' \\"
say "      -d '{\"url\":\"https://example.com/hook\",\"delay\":\"10m\",\"payload\":{\"order\":42}}'"
say ""
say "  Tip: to use the CLI without sudo: sudo usermod -aG $SVC_USER \$USER  (then log in again)"
