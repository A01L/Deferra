#!/usr/bin/env bash
# Remove Deferra.
#   sudo ./uninstall.sh          remove the service and binary, KEEP jobs and settings
#   sudo ./uninstall.sh --purge  also delete jobs, settings and the system user (asks first)
set -euo pipefail
BIN=/usr/local/bin/deferra
CONF=/etc/deferra/deferra.conf
UNIT=/etc/systemd/system/deferra.service
PURGE=0; YES=0
for a in "$@"; do
  case "$a" in
    --purge) PURGE=1 ;;
    -y|--yes) YES=1 ;;
    -h|--help) sed -n '2,5p' "$0" | sed 's/^# //'; exit 0 ;;
    *) echo "unknown option: $a" >&2; exit 1 ;;
  esac
done
[ "$(id -u)" -eq 0 ] || exec sudo bash "$0" "$@"

DATA="$(sed -n 's/^[[:space:]]*data_dir[[:space:]]*=[[:space:]]*//p' "$CONF" 2>/dev/null | tail -1)"
DATA="${DATA:-/var/lib/deferra}"

if [ "$PURGE" -eq 1 ] && [ "$YES" -eq 0 ]; then
  printf 'This deletes ALL scheduled jobs (%s) and settings. Type DELETE to confirm: ' "$DATA"
  read -r ans < /dev/tty
  [ "$ans" = "DELETE" ] || { echo "Not confirmed, nothing changed."; exit 1; }
fi

if command -v systemctl >/dev/null 2>&1 && [ -f "$UNIT" ]; then
  systemctl disable --now deferra 2>/dev/null || true
  rm -f "$UNIT"
  systemctl daemon-reload || true
fi
pkill -TERM -x deferra 2>/dev/null || true
for _ in $(seq 1 60); do pgrep -x deferra >/dev/null || break; sleep 0.5; done
rm -f "$BIN"
echo "Removed the deferra service and binary."

if [ "$PURGE" -eq 1 ]; then
  rm -rf "$DATA" /etc/deferra
  userdel deferra 2>/dev/null || true
  echo "Deleted jobs ($DATA), settings (/etc/deferra) and the deferra user."
else
  echo "Kept jobs in $DATA and settings in /etc/deferra. Run ./install.sh to bring the service back."
fi
