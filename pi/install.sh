#!/bin/bash
# ADSBWatch installer for 64-bit and 32-bit Raspberry Pi OS (install / update / --uninstall / --purge).
set -euo pipefail

BIN=/usr/local/bin/adsbwatchd
UNIT=/etc/systemd/system/adsbwatchd.service
DESKTOP=/usr/share/applications/adsbwatch.desktop
DATA=/var/lib/adsbwatch
DROPIN_DIR=/etc/systemd/system/adsbwatchd.service.d
DROPIN=$DROPIN_DIR/datadir.conf
LOGS=/var/log/adsbwatch
USER_NAME=adsbwatch
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# >>> arch
# Prints the binary in this package for a Debian architecture. dpkg is asked, not uname -m:
# 32-bit Raspberry Pi OS often runs a 64-bit kernel.
arch_binary() {
  case "$1" in
    arm64|armhf) echo "adsbwatchd-$1" ;;
    *) echo "This package needs Raspberry Pi OS (arm64 or armhf). Found: $1." >&2; return 1 ;;
  esac
}
# <<< arch

usage() {
  cat <<EOF
ADSBWatch on the Raspberry Pi

  sudo bash install.sh              install or update
  sudo bash install.sh --uninstall  remove the service (settings, database and logs are kept)
  sudo bash install.sh --purge      like --uninstall, also deletes all data and the service user
  bash install.sh --help            this help
EOF
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
  ""|--uninstall|--purge) ;;
  *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
esac

if [ "$(id -u)" -ne 0 ]; then
  echo "Please run with sudo: sudo bash install.sh ${1:-}" >&2
  exit 1
fi
command -v systemctl >/dev/null 2>&1 || { echo "systemctl not found – this script needs Raspberry Pi OS with systemd." >&2; exit 1; }

# Port from $DATADIR/config.json, default 8090. Call only after DATADIR is set.
port() {
  local p=""
  if [ -r "$DATADIR/config.json" ]; then
    p="$(grep -E '"port"[[:space:]]*:' "$DATADIR/config.json" | head -n1 | sed -E 's/[^0-9]*([0-9]+).*/\1/' || true)"
  fi
  echo "${p:-8090}"
}

stop_service() {
  if systemctl cat adsbwatchd.service >/dev/null 2>&1; then
    echo "Stopping the service (it writes its buffer to the database first) …"
    systemctl stop adsbwatchd || true
  fi
}

remove_service() {
  stop_service
  systemctl disable adsbwatchd >/dev/null 2>&1 || true
  rm -f "$UNIT" "$BIN" "$DESKTOP" "$DROPIN"
  rmdir "$DROPIN_DIR" 2>/dev/null || true
  systemctl daemon-reload
}

if [ "${1:-}" = "--uninstall" ]; then
  remove_service
  echo "ADSBWatch has been removed."
  echo "Settings (config.json) and database: ~/ADSBWatch (kept)"
  echo "Older data: $DATA"
  echo "Logs: $LOGS"
  echo "User '$USER_NAME' is kept. To delete everything: sudo bash install.sh --purge"
  echo "A data folder in the home directory (~/ADSBWatch) is always kept."
  echo "Automatic backups: ~/.adsbwatch-backups (always kept)"
  exit 0
fi

if [ "${1:-}" = "--purge" ]; then
  size="unknown"
  [ -f "$DATA/adsbwatch.db" ] && size="$(du -h "$DATA/adsbwatch.db" | cut -f1)"
  echo "WARNING: this permanently deletes ADSBWatch and all its data:"
  echo "  $DATA (database: $size)"
  echo "  $LOGS"
  echo "  user '$USER_NAME'"
  echo "~/ADSBWatch (settings and database) and ~/.adsbwatch-backups (automatic backups) are kept."
  read -r -p "Type 'yes' to confirm: " answer
  if [ "$answer" != "yes" ]; then echo "Cancelled, nothing deleted."; exit 1; fi
  remove_service
  rm -rf "$DATA" "$LOGS"
  id "$USER_NAME" >/dev/null 2>&1 && userdel "$USER_NAME" || true
  echo "ADSBWatch and all data in $DATA have been deleted."
  echo "Note: ~/ADSBWatch (settings including the mail password, and database) and ~/.adsbwatch-backups (automatic backups) are never deleted automatically. Remove them by hand if needed."
  exit 0
fi

# ---- install / update ----
arch="$(dpkg --print-architecture 2>/dev/null || echo unknown)"
SRC_BIN="$(arch_binary "$arch")" || exit 1
for f in "$SRC_BIN" adsbwatchd.service; do
  [ -f "$HERE/$f" ] || { echo "File missing next to the script: $f" >&2; exit 1; }
done

if [ -f "$UNIT" ]; then mode="update"; else mode="new installation"; fi
echo "ADSBWatch: $mode"

id "$USER_NAME" >/dev/null 2>&1 || \
  useradd --system --home-dir "$DATA" --no-create-home --shell /usr/sbin/nologin "$USER_NAME"

# Data folder in the home of the installing user (the service never sees the rest of the home).
INST_USER="${SUDO_USER:-}"
if [ -z "$INST_USER" ] || [ "$INST_USER" = "root" ]; then
  echo "Please run as a normal user with sudo (not logged in as root): sudo bash install.sh" >&2
  exit 1
fi
HOME_DIR="$(getent passwd "$INST_USER" | cut -d: -f6)"
if [ -z "$HOME_DIR" ] || [ ! -d "$HOME_DIR" ]; then
  echo "Home folder of '$INST_USER' not found." >&2
  exit 1
fi
USER_GROUP="$(id -gn "$INST_USER")"
DATADIR="$HOME_DIR/ADSBWatch"
# 2770 + setgid: new files belong to the user's group, so the user can read and copy them.
mkdir -p "$DATADIR"
chown "$USER_NAME:$USER_GROUP" "$DATADIR"
chmod 2770 "$DATADIR"
# Automatic backups, hidden so that they do not clutter the home folder; same owner and mode.
BACKUPDIR="$HOME_DIR/.adsbwatch-backups"
mkdir -p "$BACKUPDIR"
chown "$USER_NAME:$USER_GROUP" "$BACKUPDIR"
chmod 2770 "$BACKUPDIR"

# Manual in the data folder, replaced on every install and update.
manual_note=""
if [ -f "$HERE/MANUAL.pdf" ]; then
  install -m 0644 -o "$USER_NAME" -g "$USER_GROUP" "$HERE/MANUAL.pdf" "$DATADIR/MANUAL.pdf"
  manual_note="Manual:      $DATADIR/MANUAL.pdf"
else
  echo "Warning: MANUAL.pdf not found next to the script, the manual was not copied." >&2
fi

OLDCFG="$DATA/config.json"
NEWCFG="$DATADIR/config.json"
# An old config.json without a database path meant "database next to config.json" ($DATA).
# Moving it would silently switch to an empty database, so the old path is written in.
# That JSON edit needs python3 (part of Raspberry Pi OS); check before anything changes.
need_dbpath=0
if [ ! -f "$NEWCFG" ] && [ -f "$OLDCFG" ] && \
   ! grep -Eq '"path"[[:space:]]*:[[:space:]]*"[^"]+"' "$OLDCFG"; then
  need_dbpath=1
  command -v python3 >/dev/null 2>&1 || { echo "python3 not found; it is needed to move the settings. Nothing changed." >&2; exit 1; }
fi

[ "$mode" = "update" ] && stop_service

# Settings move to $DATADIR (K7-3b). The service merges secrets.json into config.json on start.
# Old files go to $DATA/alt/ (never deleted). A config.json already in $DATADIR always wins.
if [ ! -f "$NEWCFG" ] && [ -f "$OLDCFG" ]; then
  cp -p "$OLDCFG" "$NEWCFG"
  if [ -f "$DATA/secrets.json" ]; then
    cp -p "$DATA/secrets.json" "$DATADIR/secrets.json"
    chown "$USER_NAME:$USER_GROUP" "$DATADIR/secrets.json"
    chmod 0600 "$DATADIR/secrets.json"
  fi
  if [ "$need_dbpath" -eq 1 ]; then
    python3 - "$NEWCFG" "$DATA/adsbwatch.db" <<'PY'
import json, sys
p, db = sys.argv[1], sys.argv[2]
with open(p) as f:
    c = json.load(f)
c.setdefault("database", {})["path"] = db
with open(p, "w") as f:
    json.dump(c, f, indent=2)
    f.write("\n")
PY
  fi
  mkdir -p "$DATA/alt"
  mv "$OLDCFG" "$DATA/alt/"
  [ -f "$DATA/secrets.json" ] && mv "$DATA/secrets.json" "$DATA/alt/"
  cfg_note="Settings are now in $NEWCFG (old files: $DATA/alt/)."
fi

install -m 0755 "$HERE/$SRC_BIN" "$BIN"
install -m 0644 "$HERE/adsbwatchd.service" "$UNIT"

# ProtectHome=tmpfs shows an empty /home; BindPaths makes only these two folders visible and writable.
mkdir -p "$DROPIN_DIR"
cat > "$DROPIN" <<EOF
[Service]
ProtectHome=tmpfs
BindPaths=$DATADIR $BACKUPDIR
ReadWritePaths=$DATADIR $BACKUPDIR
Environment=ADSBWATCH_DATA_DIR=$DATADIR
Environment=ADSBWATCH_BACKUP_DIR=$BACKUPDIR
EOF
chmod 0644 "$DROPIN"

# No settings yet: start file with the database in the data folder. An existing
# config.json (also a backup copied in by hand) stays unchanged.
if [ ! -f "$NEWCFG" ]; then
  printf '{"language":"en","timezone":"","database":{"path":"%s/adsbwatch.db"}}\n' "$DATADIR" > "$NEWCFG"
  db_note="New: the database is $DATADIR/adsbwatch.db."
else
  db_note="The database path is unchanged (see Settings -> Databases)."
fi
# Always repair owner and mode (e.g. after copying a backup in): readable for the user's group.
chown "$USER_NAME:$USER_GROUP" "$NEWCFG"
chmod 0640 "$NEWCFG"

# The Pi has no real-time clock: wait for NTP before the service starts.
if systemctl cat systemd-time-wait-sync.service >/dev/null 2>&1; then
  systemctl enable systemd-time-wait-sync.service >/dev/null 2>&1 || true
else
  echo "Warning: systemd-time-wait-sync.service not found. After power-on the first timestamps may be wrong until the clock is synchronised." >&2
fi

systemctl daemon-reload
systemctl enable --now adsbwatchd >/dev/null 2>&1

P="$(port)"
ok=0
for _ in $(seq 1 20); do
  if curl -fsS "http://127.0.0.1:$P/api/health" >/dev/null 2>&1; then ok=1; break; fi
  sleep 1
done
if [ "$ok" -ne 1 ]; then
  echo "The service does not respond. Last log lines:" >&2
  journalctl -u adsbwatchd -n 20 --no-pager >&2 || true
  exit 1
fi

cat > "$DESKTOP" <<EOF
[Desktop Entry]
Type=Application
Name=ADSBWatch
Comment=ADS-B overflight log
Exec=xdg-open http://localhost:$P
Icon=applications-internet
Categories=Network;
EOF
chmod 0644 "$DESKTOP"

ip="$(hostname -I 2>/dev/null | awk '{print $1}')"
echo
echo "Installed:   $("$BIN" version 2>/dev/null | head -n1)"
echo "Address:     http://${ip:-<pi-ip>}:$P"
echo "Data folder: $DATADIR (group $USER_GROUP may read/write)"
echo "Backups:     $BACKUPDIR (written automatically at night)"
[ -n "$manual_note" ] && echo "$manual_note"
[ -n "${cfg_note:-}" ] && echo "$cfg_note"
echo "Settings:    $NEWCFG (contains the mail password; backup: see README.txt)"
echo "$db_note"
echo "Configure location, receiver, mail and alert rules in the web interface."
echo "The folder $HERE is no longer needed and can be deleted."
