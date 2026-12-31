#!/bin/bash
# ADSBWatch installer for 64-bit and 32-bit Raspberry Pi OS (install / update / --uninstall / --purge).
# "adsbwatchd update" of an older version starts it with --update: that option must go on working for ever.
set -euo pipefail
umask 022 # what we install must be readable for the service, also if root usually makes private files

BIN=/usr/local/bin/adsbwatchd
UNIT=/etc/systemd/system/adsbwatchd.service
DESKTOP=/usr/share/applications/adsbwatch.desktop
DATA=/var/lib/adsbwatch
DROPIN_DIR=/etc/systemd/system/adsbwatchd.service.d
DROPIN=$DROPIN_DIR/datadir.conf
LOGS=/var/log/adsbwatch
LOCK=/run/adsbwatch_install.lock
TIME_DIR=/etc/systemd/system/systemd-time-wait-sync.service.d
USER_NAME=adsbwatch
# The helper of the settings page for our receiver dump1090-aw, and the installer of that.
LIB=/usr/local/lib/adsbwatch
SOCKET=adsbwatch_receiver.socket
JOBS=/run/adsbwatch_receiver
# Of "adsbwatchd update": its progress and its package.
UPDATE_RUN=/run/adsbwatch_update
UPDATE_WORK=/var/cache/adsbwatch_update
# 1.x gives the service only 90 s to write its buffer; this holds until the next start of the computer at most.
STOP_LIMIT=/run/systemd/system/adsbwatchd.service.d/stop_limit.conf
SYSTEM=/etc/systemd/system
# Written beside their places (.new), then exchanged; the old ones (.old) stay until the new version answers.
FILES=("$BIN" "$UNIT" "$DROPIN" "$SYSTEM/$SOCKET" "$SYSTEM/adsbwatch_receiver@.service" "$SYSTEM/adsbwatch_update@.service" "$DESKTOP")
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# >>> arch
# Prints the binary in this package for a Debian architecture. dpkg is asked, not uname -m:
# 32-bit Raspberry Pi OS often runs a 64-bit kernel.
arch_binary() {
  case "$1" in
    arm64|armhf) echo "adsbwatchd_$1" ;;
    *) echo "This package needs Raspberry Pi OS (arm64 or armhf). Found: $1." >&2; return 1 ;;
  esac
}
# <<< arch

# >>> receiver
# Prints the address of the first receiver on this computer that answers, nothing without one.
find_receiver() {
  local u
  for u in http://localhost:8080/data http://localhost:8080/skyaware/data \
    http://localhost/tar1090/data http://localhost:8080/tar1090/data; do
    case "$(curl -fsS -m 2 "$u/aircraft.json" 2>/dev/null)" in
      *'"aircraft"'*) echo "$u/aircraft.json"; return ;;
    esac
  done
}
# <<< receiver

# >>> files
# Gives the databases and what belongs to them to the service, for example after they were copied in by hand or
# the service user was made anew. Links are left alone: the folder can be written by the user.
own_files() { # <folder> <user> <group>
  local f
  for f in "$1"/*.db "$1"/*.db-wal "$1"/*.db-shm "$1/backup-state.json"; do
    if [ -L "$f" ] || [ ! -f "$f" ]; then continue; fi
    chown -h "$2:$3" "$f"
    case "$f" in *.json) chmod 0640 "$f" ;; *) chmod 0600 "$f" ;; esac
  done
}

drop() { # <.new|.old>
  local f
  for f in "${FILES[@]}"; do rm -f "$f$1"; done
  rm -rf "$LIB$1"
}

# Each file is exchanged in one step: interrupted at any point, there is always one.
place_files() {
  local f
  drop .old
  for f in "${FILES[@]}"; do
    if [ -f "$f" ]; then ln -f "$f" "$f.old"; fi
    mv -f "$f.new" "$f"
  done
  if [ -d "$LIB" ]; then mv "$LIB" "$LIB.old"; fi
  mv "$LIB.new" "$LIB"
}

# Undoes place_files, however far it came. What still has its .new was not touched.
old_files_back() {
  local f
  for f in "${FILES[@]}"; do
    if [ -f "$f.old" ]; then mv -f "$f.old" "$f"; elif [ ! -f "$f.new" ]; then rm -f "$f"; fi
  done
  if [ -d "$LIB.old" ]; then rm -rf "$LIB"; mv "$LIB.old" "$LIB"; elif [ ! -d "$LIB.new" ]; then rm -rf "$LIB"; fi
}
# <<< files

usage() {
  cat <<EOF
ADSBWatch on the Raspberry Pi

  sudo bash install.sh              install or update
  sudo bash install.sh --update     update only, also as root without sudo (used by ADSBWatch itself)
  sudo bash install.sh --uninstall  remove the service (settings, database and logs are kept)
  sudo bash install.sh --purge      like --uninstall, also deletes the logs, the service user and /var/lib/adsbwatch
                                    (~/ADSBWatch with settings and databases is kept)
  bash install.sh --help            this help
EOF
}

case "${1:-}" in
  -h|--help) usage; exit 0 ;;
  ""|--update|--uninstall|--purge) ;;
  *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
esac

if [ "$(id -u)" -ne 0 ]; then
  echo "Please run with sudo: sudo bash install.sh ${1:-}" >&2
  exit 1
fi
command -v systemctl >/dev/null 2>&1 || { echo "systemctl not found – this script needs Raspberry Pi OS with systemd." >&2; exit 1; }

exec 8> "$LOCK"
flock -n 8 || { echo "ADSBWatch is being installed or updated already. Nothing was changed." >&2; exit 1; }

# The data folder of the installation that is there, nothing without one.
data_folder() { sed -n 's/^Environment=ADSBWATCH_DATA_DIR=//p' "$DROPIN" 2>/dev/null || true; }

# What to do about a service that does not start, from its last log lines.
way_out() {
  case "$1" in
    *"is not a valid JSON file"*)
      echo
      echo "The settings file is damaged: $DATADIR/config.json"
      echo "Correct it with an editor, or put it aside to start with the default settings (the databases stay):"
      echo "  sudo mv $DATADIR/config.json $DATADIR/config_damaged.json && sudo systemctl restart adsbwatchd" ;;
    *"address already in use"*)
      echo
      echo "Another program uses port $P. Enter another one as \"port\" under \"web\" in $DATADIR/config.json, then:"
      echo "  sudo systemctl restart adsbwatchd" ;;
  esac
}

stop_service() {
  if systemctl cat adsbwatchd.service >/dev/null 2>&1; then
    echo "Stopping the service (it writes its buffer to the database first, which can take some minutes) …"
    mkdir -p "${STOP_LIMIT%/*}"
    printf '[Service]\nTimeoutStopSec=15min\n' > "$STOP_LIMIT"
    systemctl daemon-reload
    systemctl stop adsbwatchd || true
  fi
}

# Before a daemon-reload.
drop_stop_limit() {
  rm -f "$STOP_LIMIT"
  rmdir "$(dirname "$STOP_LIMIT")" 2>/dev/null || true
}

# Waits until no job of the helper is running, and keeps new ones away until descriptor 9 is closed.
hold_jobs() { # <seconds to wait at most>
  mkdir -p "$JOBS"
  exec 9> "$JOBS/lock"
  flock -n 9 && return
  echo "The receiver is being switched, waiting until that is done …"
  flock -w "$1" 9
}

# Runs a command while no job of the helper is running.
between_jobs() { # <command> [argument ...]
  if ! hold_jobs 900; then
    echo "The receiver is still being switched. Please try again later." >&2
    exit 1
  fi
  "$@" 9>&-
  exec 9>&-
}

# The receiver itself goes on running; its installer stays then, to remove it later.
remove_helper() {
  systemctl disable --now "$SOCKET" >/dev/null 2>&1 || true
  rm -f "/etc/systemd/system/$SOCKET" /etc/systemd/system/adsbwatch_receiver@.service \
    /etc/systemd/system/adsbwatch_update@.service /run/adsbwatch_receiver.sock
  if [ -x /usr/local/bin/dump1090-aw ] && [ -d "$LIB/dump1090-aw-installer" ]; then
    rm -f "$LIB/receiver_helper.sh" "$LIB/open_page.sh"
    echo "The receiver dump1090-aw stays installed. To remove it as well:"
    echo "  sudo bash $LIB/dump1090-aw-installer/install.sh --uninstall && sudo rm -r $LIB"
  else
    rm -rf "$LIB"
  fi
}

remove_service() {
  systemctl stop "adsbwatch_update@*.service" >/dev/null 2>&1 || true # it can only be downloading, we have the lock
  between_jobs true
  stop_service
  systemctl disable adsbwatchd >/dev/null 2>&1 || true
  drop .new
  drop .old
  rm -f "$UNIT" "$BIN" "$DESKTOP" "$DROPIN"
  drop_stop_limit
  # Raspberry Pi OS has it switched off; without our limit it would wait for ever where there is no internet.
  if [ -f "$TIME_DIR/adsbwatch.conf" ] && ! grep -q 'enabled before' "$TIME_DIR/adsbwatch.conf"; then
    systemctl disable systemd-time-wait-sync.service >/dev/null 2>&1 || true
  fi
  rm -f "$TIME_DIR/adsbwatch.conf"
  rmdir "$DROPIN_DIR" "$TIME_DIR" 2>/dev/null || true
  between_jobs remove_helper
  rm -rf "$JOBS" "$UPDATE_RUN" "$UPDATE_WORK"
  systemctl daemon-reload
  sync
}

if [ "${1:-}" = "--uninstall" ]; then
  remove_service
  echo "ADSBWatch has been removed."
  echo "Settings (config.json) and database: ~/ADSBWatch (kept)"
  echo "Older data: $DATA"
  echo "Logs: $LOGS"
  echo "User '$USER_NAME' is kept. To delete the logs and the user as well: sudo bash install.sh --purge"
  echo "A data folder in the home directory (~/ADSBWatch) is always kept."
  echo "Backups that versions before 2.0 wrote to ~/.adsbwatch-backups are kept, too."
  exit 0
fi

if [ "${1:-}" = "--purge" ]; then
  size="unknown"
  [ -f "$DATA/adsbwatch.db" ] && size="$(du -h "$DATA/adsbwatch.db" | cut -f1)"
  echo "WARNING: this removes ADSBWatch and permanently deletes:"
  echo "  $DATA (database: $size)"
  echo "  $LOGS"
  echo "  user '$USER_NAME'"
  folder="$(data_folder)" # gone after --uninstall
  folder="${folder:-$(getent passwd "${SUDO_USER:-root}" | cut -d: -f6)/ADSBWatch}"
  if grep -Eq "\"path\"[[:space:]]*:[[:space:]]*\"$DATA/" "$folder/config.json" 2>/dev/null; then
    echo "ATTENTION: $DATA holds the database IN USE, with all your overflights. Download a backup first"
    echo "(Settings -> Databases) if you want to keep them."
  fi
  echo "~/ADSBWatch (settings and database) and ~/.adsbwatch-backups (backups of versions before 2.0) are kept."
  read -r -p "Type 'yes' to confirm: " answer
  if [ "$answer" != "yes" ]; then echo "Cancelled, nothing deleted."; exit 1; fi
  remove_service
  rm -rf "$DATA" "$LOGS"
  id "$USER_NAME" >/dev/null 2>&1 && userdel "$USER_NAME" || true
  echo "ADSBWatch, $DATA, the logs and the user '$USER_NAME' have been deleted."
  sync
  echo "Note: ~/ADSBWatch (settings including the mail password, and database) and ~/.adsbwatch-backups (backups of versions before 2.0) are never deleted automatically. Remove them by hand if needed."
  exit 0
fi

# ---- install / update ----
nothing_changed() { echo "$*" >&2; echo "Nothing was changed." >&2; exit 1; }

INST_USER="${SUDO_USER:-}"
used="$(data_folder)"
if [ "${1:-}" = "--update" ]; then
  if [ ! -f "$UNIT" ] || [ -z "$used" ] || [ ! -d "$used" ]; then
    nothing_changed "There is no installation to update. Please run: sudo bash install.sh"
  fi
elif [ -z "$INST_USER" ] || [ "$INST_USER" = "root" ]; then
  nothing_changed "Please run as a normal user with sudo (not logged in as root): sudo bash install.sh"
fi
arch="$(dpkg --print-architecture 2>/dev/null || echo unknown)"
SRC_BIN="$(arch_binary "$arch")" || exit 1
for f in "$SRC_BIN" adsbwatchd.service receiver_helper.sh open_page.sh "$SOCKET" adsbwatch_receiver@.service adsbwatch_update@.service \
  dump1090-aw-installer/{install.sh,start.sh,dump1090-aw-switch,dump1090-aw.service,README.txt,"dump1090-aw-$arch"}; do
  [ -s "$HERE/$f" ] || nothing_changed "File missing next to the script: $f"
done

if [ -f "$UNIT" ]; then mode="update"; else mode="new installation"; fi
echo "ADSBWatch: $mode"

# Data folder in the home of the installing user (the service never sees the rest of the home).
if [ "${1:-}" != "--update" ]; then
  HOME_DIR="$(getent passwd "$INST_USER" | cut -d: -f6)"
  if [ -z "$HOME_DIR" ] || [ ! -d "$HOME_DIR" ]; then
    nothing_changed "Home folder of '$INST_USER' not found."
  fi
  USER_GROUP="$(id -gn "$INST_USER")"
  DATADIR="$HOME_DIR/ADSBWatch"
fi
# An installation that is there keeps its folder, whoever updates it.
if [ -n "$used" ] && [ "$used" != "${DATADIR:-}" ] && [ -d "$used" ]; then
  if [ -n "${DATADIR:-}" ]; then echo "ADSBWatch was installed by another user. Its settings and databases stay in $used."; fi
  DATADIR="$used"
  HOME_DIR="$(dirname "$used")"
  USER_GROUP="$(stat -c %G "$used")"
fi

OLDCFG="$DATA/config.json"
NEWCFG="$DATADIR/config.json"
# The folder can be written by its user, and root must not follow a link out of it.
if [ -L "$NEWCFG" ]; then nothing_changed "$NEWCFG is a link. Put the file itself there."; fi
if [ ! -f "$NEWCFG" ]; then
  for f in "$OLDCFG" "$DATA/secrets.json"; do
    if [ -L "$f" ]; then nothing_changed "$f is a link. Put the file itself there."; fi
  done
fi
# An old config.json without a database path meant "database next to config.json" ($DATA).
# Moving it would silently switch to an empty database, so the old path is written in.
# That JSON edit needs python3 (part of Raspberry Pi OS); check before anything changes.
need_dbpath=0
if [ ! -f "$NEWCFG" ] && [ -f "$OLDCFG" ] && \
   ! grep -Eq '"path"[[:space:]]*:[[:space:]]*"[^"]+"' "$OLDCFG"; then
  need_dbpath=1
  command -v python3 >/dev/null 2>&1 || nothing_changed "python3 not found; it is needed to move the settings."
fi

# From here on an end before the new version is started brings the old one back, whatever the reason: Ctrl+C, a lost
# connection, a full card. While files are exchanged, which takes a moment, signals are ignored.
step=preparing
was_active=no
schemas_before=""
at_end() {
  local code=$?
  trap - EXIT
  trap '' HUP INT TERM PIPE
  set +e
  case "$step" in
    preparing) echo "Nothing was changed." >&2 ;;
    stopping|changing)
      # The old version may still be writing its buffer: its time to stop holds until the next start of the computer.
      if [ "$step" = changing ]; then old_files_back; drop_stop_limit; fi
      systemctl daemon-reload
      if [ "$was_active" = yes ]; then
        systemctl start --no-block adsbwatchd
        echo "The update was not finished. The version before is started again." >&2
      else
        echo "The installation was not finished. Please run it again." >&2
      fi ;;
    started) systemctl start --no-block adsbwatchd ;; # does nothing if it runs
    failed) # the new version is stopped and has left the databases as they were
      hold_jobs 60
      [ -f "$SYSTEM/$SOCKET.old" ] || systemctl disable --now "$SOCKET" >/dev/null 2>&1
      old_files_back
      exec 9>&-
      systemctl daemon-reload
      if [ -f "$SYSTEM/$SOCKET" ]; then systemctl restart "$SOCKET"; fi
      systemctl start --no-block adsbwatchd
      echo "The version before is back and is started again. The databases are unchanged." >&2 ;;
  esac
  drop .new
  drop .old
  sync
  exit "$code"
}
trap at_end EXIT
trap 'exit 130' HUP INT TERM

# All files beside their places. If one does not fit on the card or the program does not run, nothing has changed.
prepare_files() {
  drop .new
  drop .old # left when the power was cut in an earlier update: must never come back
  install -m 0755 "$HERE/$SRC_BIN" "$BIN.new"
  if ! new_version="$("$BIN.new" version)"; then
    echo "The program in this package does not run on this computer. Please download the package again." >&2
    exit 1
  fi
  install -m 0644 "$HERE/adsbwatchd.service" "$UNIT.new"
  install -m 0644 "$HERE/$SOCKET" "$SYSTEM/$SOCKET.new"
  install -m 0644 "$HERE/adsbwatch_receiver@.service" "$SYSTEM/adsbwatch_receiver@.service.new"
  install -m 0644 "$HERE/adsbwatch_update@.service" "$SYSTEM/adsbwatch_update@.service.new"
  install -d -m 0755 "$LIB.new"
  cp -R "$HERE/dump1090-aw-installer" "$LIB.new/"
  install -m 0755 "$HERE/receiver_helper.sh" "$HERE/open_page.sh" "$LIB.new/"
  chown -R root:root "$LIB.new"
  chmod -R go-w "$LIB.new"
  # ProtectHome=tmpfs shows an empty /home; BindPaths makes only the data folder visible and writable.
  mkdir -p "$DROPIN_DIR" "$(dirname "$DESKTOP")"
  cat > "$DROPIN.new" <<EOF
[Service]
ProtectHome=tmpfs
BindPaths=$DATADIR
ReadWritePaths=$DATADIR
Environment=ADSBWATCH_DATA_DIR=$DATADIR
EOF
  cat > "$DESKTOP.new" <<EOF
[Desktop Entry]
Type=Application
Name=ADSBWatch
Comment=ADS-B overflight log
Exec=$LIB/open_page.sh "$NEWCFG"
Icon=applications-internet
Categories=Network;
EOF
  chmod 0644 "$DROPIN.new" "$DESKTOP.new"
  local folder free
  for folder in "$(dirname "$BIN")" "$HOME_DIR"; do
    free="$(df -Pk "$folder" | awk 'NR == 2 { print int($4 / 1024) }')"
    if [ "$free" -lt 50 ]; then
      echo "Not enough space: only $free MB free for $folder, 50 MB are needed." >&2
      exit 1
    fi
  done
}
prepare_files

# Prints the versions of the databases as the service sees them: as its user and with its view of the home folders.
# Nothing if they cannot be read.
schemas() { # <program>
  local all
  all="$(systemd-run --quiet --pipe --wait --collect -p User="$USER_NAME" -p Group="$USER_NAME" -p UMask=0007 \
    -p NoNewPrivileges=yes -p ProtectHome=tmpfs -p BindPaths="$DATADIR" -p RuntimeMaxSec=60 \
    "$1" schema --config_dir "$DATADIR" < /dev/null 2>/dev/null)" || return 0
  echo "$all"
}

if [ "$mode" = "update" ]; then
  between_jobs true # else ADSBWatch would be off for as long as the switching takes
  if systemctl is-active --quiet adsbwatchd; then was_active=yes; fi
  step=stopping
  stop_service
  # Once more: until here the service could still write in its folder.
  if [ -L "$NEWCFG" ]; then echo "$NEWCFG is a link. Put the file itself there. Nothing was changed." >&2; exit 1; fi
  if [ "$was_active" = yes ]; then schemas_before="$(schemas "$BIN.new")"; fi
fi
trap '' HUP INT TERM PIPE
step=changing

id "$USER_NAME" >/dev/null 2>&1 || \
  useradd --system --home-dir "$DATA" --no-create-home --shell /usr/sbin/nologin "$USER_NAME"
# 2770 + setgid: new files belong to the user's group, so the user can read and copy them.
mkdir -p "$DATADIR"
chown "$USER_NAME:$USER_GROUP" "$DATADIR"
chmod 2770 "$DATADIR"
# Manual in the data folder, replaced on every install and update.
manual_note=""
if [ -f "$HERE/MANUAL.pdf" ]; then
  rm -f "$DATADIR/MANUAL.pdf" # no link either
  install -T -m 0644 -o "$USER_NAME" -g "$USER_GROUP" "$HERE/MANUAL.pdf" "$DATADIR/MANUAL.pdf"
  manual_note="Manual:      $DATADIR/MANUAL.pdf"
else
  echo "Warning: MANUAL.pdf not found next to the script, the manual was not copied." >&2
fi

# Settings move to $DATADIR (K7-3b). The service merges secrets.json into config.json on start.
# Old files go to $DATA/alt/ (never deleted), once the new version is started. A config.json already in $DATADIR always wins.
moved=0
if [ ! -f "$NEWCFG" ] && [ -f "$OLDCFG" ] && [ ! -L "$OLDCFG" ]; then
  if [ -f "$DATA/secrets.json" ] && [ ! -L "$DATA/secrets.json" ]; then
    rm -f "$DATADIR/secrets.json" # no link either
    cp -p "$DATA/secrets.json" "$DATADIR/secrets.json"
    chown -h "$USER_NAME:$USER_GROUP" "$DATADIR/secrets.json"
    chmod 0600 "$DATADIR/secrets.json"
  fi
  rm -f "$NEWCFG.new"
  cp -p "$OLDCFG" "$NEWCFG.new"
  if [ "$need_dbpath" -eq 1 ]; then
    python3 - "$NEWCFG.new" "$DATA/adsbwatch.db" <<'PY'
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
  mv -f "$NEWCFG.new" "$NEWCFG"
  moved=1
fi

# No settings yet: start file with the database in the data folder. An existing
# config.json (also a backup copied in by hand) stays unchanged.
if [ ! -f "$NEWCFG" ]; then
  receiver="$(find_receiver)"
  if [ -n "$receiver" ]; then
    receiver_note="Receiver:    found at $receiver"
    receiver="\"receiver\":{\"url\":\"$receiver\"},"
  elif grep -q '"dump1090-aw ' /run/dump1090-fa/receiver.json 2>/dev/null; then
    receiver_note="Receiver:    dump1090-aw on this computer"
  else
    receiver_note="Receiver:    none found on this computer. Enter its address under Settings -> Receiver."
  fi
  printf '{"language":"en","timezone":"",%s"database":{"path":"%s/adsbwatch.db"}}\n' "$receiver" "$DATADIR" > "$NEWCFG"
  db_note="New: the database is $DATADIR/adsbwatch.db."
else
  db_note="The database path is unchanged (see Settings -> Databases)."
fi
# Always repair owner and mode (e.g. after copying a backup in): readable for the user's group.
chown -h "$USER_NAME:$USER_GROUP" "$NEWCFG"
chmod 0640 "$NEWCFG"
own_files "$DATADIR" "$USER_NAME" "$USER_GROUP"

between_jobs place_files

# The Pi has no real-time clock: wait for NTP before the service starts, but not for ever. Without the
# internet it starts after two minutes, and goes on in the right time once the clock is set.
if systemctl cat systemd-time-wait-sync.service >/dev/null 2>&1; then
  if [ ! -f "$TIME_DIR/adsbwatch.conf" ]; then
    before=""
    # In an update it was switched on by 1.x, which did not note that.
    if [ "$mode" != update ] && [ "$(systemctl is-enabled systemd-time-wait-sync.service 2>/dev/null)" = enabled ]; then before=", the service was enabled before"; fi
    mkdir -p "$TIME_DIR"
    printf '# Made by ADSBWatch%s\n[Service]\nTimeoutStartSec=120\n' "$before" > "$TIME_DIR/adsbwatch.conf"
    chmod 0644 "$TIME_DIR/adsbwatch.conf"
  fi
  systemctl enable systemd-time-wait-sync.service >/dev/null 2>&1 || true
else
  echo "Warning: systemd-time-wait-sync.service not found. After power-on the first timestamps may be wrong until the clock is synchronised." >&2
fi

drop_stop_limit
systemctl daemon-reload
systemctl enable "$SOCKET" adsbwatchd >/dev/null 2>&1
sync # without power from here on, whole files are on the card
step=started # the databases may be converted now: back to the old version only if they are not
systemctl reset-failed adsbwatchd >/dev/null 2>&1 || true # counts the restarts from 0
systemctl restart "$SOCKET"
systemctl start adsbwatchd
trap 'exit 130' HUP INT TERM
trap - PIPE

P="$(sh "$LIB/open_page.sh" "$NEWCFG" port)"
# Sets result: "ready" once the new version answers, "crashed" after three crashes, else "slow". A start can take many
# minutes, for example while a large database is converted; the port is open then, but nothing answers.
wait_for_answer() {
  local end=$((SECONDS + 1200)) note=$((SECONDS + 20)) restarts
  while [ "$SECONDS" -lt "$end" ]; do
    case "$(curl -fsS -m 5 "http://127.0.0.1:$P/api/health" 2>/dev/null)" in
      *"\"version\":\"${new_version#adsbwatchd }\""*) result=ready; return ;;
    esac
    restarts="$(systemctl show -p NRestarts --value adsbwatchd 2>/dev/null || true)"
    if [ "${restarts:-0}" -ge 3 ]; then result=crashed; return; fi
    if [ "$note" -gt 0 ] && [ "$SECONDS" -ge "$note" ]; then
      echo "Waiting for the new version. Its first start can take some minutes. Ctrl+C ends only the waiting."
      note=0
    fi
    sleep 1
  done
  result=slow
}
wait_for_answer

if [ "$result" = crashed ]; then
  echo "The new version does not start. Last log lines:" >&2
  lines="$(journalctl -u adsbwatchd -n 20 --no-pager 2>/dev/null || true)"
  echo "$lines" >&2
  way_out "$lines" >&2
  if [ "$was_active" = yes ]; then
    trap '' HUP INT TERM PIPE
    systemctl stop adsbwatchd || true
    if [ -n "$schemas_before" ] && [ "$(schemas "$BIN")" = "$schemas_before" ]; then
      step=failed
    else
      echo "The version before cannot be brought back: the new one has converted the databases, or they cannot be read." >&2
    fi
  fi
  if [ "$step" != failed ]; then
    echo "If it still does not start, install the newest version again. Settings and data are kept:" >&2
    echo "  sudo adsbwatchd update --repair" >&2
  fi
  exit 1
fi

if [ "$moved" -eq 1 ]; then
  mkdir -p "$DATA/alt"
  mv "$OLDCFG" "$DATA/alt/"
  if [ -f "$DATA/secrets.json" ]; then mv "$DATA/secrets.json" "$DATA/alt/"; fi
  cfg_note="Settings are now in $NEWCFG (old files: $DATA/alt/)."
fi

if [ "$result" = slow ]; then
  echo "The new version is installed but has not answered within 20 minutes. It goes on starting. Log:" >&2
  echo "  journalctl -u adsbwatchd -n 20" >&2
  exit 1
fi

sync
ip="$(hostname -I 2>/dev/null | awk '{print $1}')"
echo
echo "Installed:   $new_version"
echo "Address:     http://${ip:-<pi-ip>}:$P"
echo "Data folder: $DATADIR (group $USER_GROUP may read/write)"
[ -n "$manual_note" ] && echo "$manual_note"
[ -n "${cfg_note:-}" ] && echo "$cfg_note"
echo "Settings:    $NEWCFG (contains the mail password; backup: see README.txt)"
echo "$db_note"
[ -n "${receiver_note:-}" ] && echo "$receiver_note"
echo "Configure location, receiver, mail and alert rules in the web interface."
# Earlier versions wrote backups by themselves; before 2.0 the folder had hyphens.
for d in "$HOME_DIR/.adsbwatch_backups" "$HOME_DIR/.adsbwatch-backups"; do
  [ -d "$d" ] || continue
  echo "Old backups: $d ($(du -sh "$d" 2>/dev/null | cut -f1)) is no longer used: ADSBWatch does not write backups to the card any more."
  echo "             Download backups under Settings -> Databases. You can delete the folder: sudo rm -r $d"
done
if [ "${1:-}" != "--update" ]; then echo "The folder $HERE is no longer needed and can be deleted."; fi
