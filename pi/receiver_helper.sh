#!/bin/bash
# Installs, switches and sets our receiver dump1090-aw for ADSBWatch, as root. systemd starts it
# for each connection to /run/adsbwatch_receiver.sock, which only the service may open. It reads
# one line and answers with one line of JSON; nothing of the line ever reaches a shell.
#   status | enable | disable | remove | update | gain <dB> | location <lat> <lon> |
#   push [<host>,<port>,beast_out|beast_reduce_out ...]
# All but status run in the background after the answer; their state is in $JOBS.
# Two more are about ADSBWatch itself. They only start a service that loads and checks the version, or ask it to end:
#   self_update <version> | self_update_cancel
set -u
export LC_ALL=C

LIB=/usr/local/lib/adsbwatch
PACKAGE=$LIB/dump1090-aw-installer
PROGRAM=/usr/local/bin/dump1090-aw
INSTALLED_SWITCH=/usr/local/bin/dump1090-aw-switch
SETTINGS=/etc/default/dump1090-aw
FA_SETTINGS=/etc/default/dump1090-fa
READSB_SETTINGS=/etc/default/readsb
AIRCRAFT=/run/dump1090-fa/aircraft.json
JOBS=/run/adsbwatch_receiver
UPDATE=/run/adsbwatch_update
GAINS=" 0.0 0.9 1.4 2.7 3.7 7.7 8.7 12.5 14.4 15.7 16.6 19.7 20.7 22.9 25.4 28.0 29.7 32.8 33.8 36.4 37.2 38.6 40.2 42.1 43.4 43.9 44.5 48.0 49.6 "

json() { # <text>, as a JSON string
    printf '"'
    printf '%s' "$1" | tr -d '\000-\010\013-\037' | sed 's/\\/\\\\/g; s/"/\\"/g; s/\t/ /g' | awk '{ printf "%s%s", sep, $0; sep = "\\n" }'
    printf '"'
}
refuse() { printf '{"error":"%s"}\n' "$1"; exit 0; }

setting() { # <file> <name>
    (
        set +u
        unset "$2"
        . "$1" >/dev/null 2>&1
        printf '%s' "${!2}"
    )
}
installed() { [ -x "$PROGRAM" ] && [ -x "$INSTALLED_SWITCH" ]; }
# Asks the switch that is ready to be installed: an older one that is installed does not know all questions.
switch() { if [ -f "$PACKAGE/dump1090-aw-switch" ]; then bash "$PACKAGE/dump1090-aw-switch" "$@"; else "$INSTALLED_SWITCH" "$@"; fi; }
ready() { sed -n '1s/^dump1090-aw \([0-9][0-9.]*\) .*/\1/p' "$PACKAGE/README.txt" 2>/dev/null; }

# The receiver that runs again without ours, empty if there is none.
previous() {
    local fa readsb
    { read -r fa; read -r readsb; } < <(switch without_us)
    case "$fa" in *" active") echo dump1090-fa; return ;; esac
    case "$readsb" in *" active") echo readsb ;; esac
}

status() {
    local ready version="" update=false used running=false previous gain="" extra="" possible=true reason="" text="" serial="" connectors=""
    ready=$(ready)
    if [ -z "$ready" ] && ! installed; then
        printf '{"installed":"","ready":"","possible":false,"reason":"no_package"}\n'
        return
    fi
    used=$(switch in_use)
    # Without a stick systemd starts it again and again, which counts as in use.
    if [ "$used" != none ] && [ "$(systemctl is-active "$used")" = active ]; then running=true; fi
    previous=$(previous)
    if installed; then
        version=$("$PROGRAM" --version | sed -n 's/^dump1090-aw //p')
        gain=$(setting "$SETTINGS" RECEIVER_GAIN)
        serial=$(setting "$SETTINGS" RECEIVER_SERIAL)
        connectors=$(setting "$SETTINGS" NET_CONNECTORS)
        if [ -n "$ready" ] && [ "$ready" != "$version" ] &&
            [ "$(printf '%s\n' "$version" "$ready" | sort -V | tail -n 1)" = "$ready" ]; then update=true; fi
    elif [ "$used" = readsb ]; then
        serial=$(. "$PACKAGE/install.sh"; set +eu; RECEIVER_SERIAL=""; eval "$(readsb_settings "$READSB_SETTINGS" 2>/dev/null)"; printf '%s' "$RECEIVER_SERIAL")
    elif [ -f "$FA_SETTINGS" ]; then
        serial=$(setting "$FA_SETTINGS" RECEIVER_SERIAL)
    fi
    if [ -f "$FA_SETTINGS" ]; then extra=$(setting "$FA_SETTINGS" EXTRA_OPTIONS); fi
    if ! installed && ! (. "$PACKAGE/install.sh" && binary_for "$(dpkg --print-architecture)" /proc/cpuinfo) >/dev/null 2>&1; then
        possible=false reason=too_old
    elif flock -n "$JOBS/lock" true && ! text=$(switch check "$serial" 2>&1); then
        possible=false reason=check
    fi
    printf '{"installed":"%s","ready":"%s","update":%s,"in_use":"%s","running":%s,"previous":"%s","gain":%s,"extra_options":%s,"possible":%s,"reason":"%s","text":%s,"connectors":%s}\n' \
        "$version" "$ready" "$update" "$used" "$running" "$previous" "$(json "$gain")" "$(json "$extra")" "$possible" "$reason" "$(json "$text")" "$(json "$connectors")"
}

job_state() { # <running true|false> <exit code>
    printf '{"action":"%s","started_ms":%s,"running":%s,"code":%s}\n' "$action" "$started" "$1" "$2" > "$JOBS/job.json.new"
    chmod 0644 "$JOBS/job.json.new"
    mv "$JOBS/job.json.new" "$JOBS/job.json"
}

# Answers, then does the work without the connection: a restart of ADSBWatch ends nothing.
start_job() { # <command> [argument ...]
    code=1 # not local: the trap at the end needs it
    exec 9> "$JOBS/lock"
    flock -w 1 9 || refuse busy # status holds it for a moment
    trap '' HUP PIPE
    started=$(date +%s)000
    : > "$JOBS/job.log"
    chmod 0644 "$JOBS/job.log"
    trap 'job_state false "$code"' EXIT
    trap 'exit 1' INT TERM
    job_state true null
    echo '{"ok":true}'
    exec < /dev/null > "$JOBS/job.log" 2>&1
    RECEIVER_LOCK_FD=9 "$@" # the switch and the installer take the same lock
    code=$?
}

is_changed() { # <name> <value>: is the number in the settings another one?
    local old
    old=$(setting "$SETTINGS" "$1")
    [ -z "$old" ] || ! awk -v a="$old" -v b="$2" 'BEGIN { exit !(a + 0 == b + 0) }'
}
write_setting() { # <name> <checked value, without / and &>
    if grep -q "^$1=" "$SETTINGS"; then
        sed "s/^$1=.*/$1=\"$2\"/" "$SETTINGS" > "$SETTINGS.new"
    else # awk also ends a last line that has no line break
        { awk 1 "$SETTINGS" && echo "$1=\"$2\""; } > "$SETTINGS.new"
    fi && mv "$SETTINGS.new" "$SETTINGS"
}
# Takes over changed settings, and waits until the receiver writes its files again.
restart() {
    local end
    case "$(switch state dump1090-aw)" in *" active") ;; *) return 0 ;; esac
    systemctl restart dump1090-aw || return 1
    end=$((SECONDS + 20))
    while [ "$SECONDS" -lt "$end" ]; do
        if [ -f "$AIRCRAFT" ] && [ "$(systemctl is-active dump1090-aw)" = active ]; then return 0; fi
        sleep 0.5
    done
    echo "dump1090-aw does not run after its restart."
    return 1
}
set_gain() { write_setting RECEIVER_GAIN "$1" && restart; }
set_push() { write_setting NET_CONNECTORS "$1" && restart; }
# The receiver checks the targets itself: with one it does not take, it would not start any more.
takes() { # <target> ...
    local target
    local -a options=()
    for target in "$@"; do options+=(--net-connector "$target"); done
    "$PROGRAM" run "${options[@]}" --help >/dev/null 2>&1
}
set_location() { write_setting RECEIVER_LAT "$1" && write_setting RECEIVER_LON "$2" && restart; }

mkdir -p "$JOBS"
chmod 0755 "$JOBS"
line=""
# Five targets with the longest names take less than 1500 characters, everything else less than 100.
IFS= read -r -t 5 -n 1501 line
case "$line" in "push "*) longest=1500 ;; *) longest=100 ;; esac
[ "${#line}" -le "$longest" ] || refuse unknown
target='(\[[0-9A-Fa-f:.]{2,45}\]|[A-Za-z0-9._-]{1,253}),[0-9]{1,5},(beast_out|beast_reduce_out)'
number='-?[0-9]{1,3}(\.[0-9]{1,10})?'
action=${line%% *}
case "$line" in
    status) status ;;
    enable)
        if installed; then
            start_job "$INSTALLED_SWITCH" dump1090-aw
        else
            [ -n "$(ready)" ] || refuse no_package
            start_job bash "$PACKAGE/install.sh"
        fi
        ;;
    disable)
        installed || refuse not_installed
        target=$(previous)
        [ -n "$target" ] || refuse no_previous
        start_job "$INSTALLED_SWITCH" "$target"
        ;;
    remove | update)
        installed || refuse not_installed
        [ -n "$(ready)" ] || refuse no_package
        if [ "$line" = remove ]; then start_job bash "$PACKAGE/install.sh" --uninstall; else start_job bash "$PACKAGE/install.sh"; fi
        ;;
    "gain "*)
        value=${line#gain }
        case "$value" in *[!0-9.]* | "") refuse unknown ;; esac
        case "$GAINS" in *" $value "*) ;; *) refuse unknown ;; esac
        installed || refuse not_installed
        if is_changed RECEIVER_GAIN "$value"; then start_job set_gain "$value"; else echo '{"ok":true,"unchanged":true}'; fi
        ;;
    "location "*)
        [[ "$line" =~ ^location\ ($number)\ ($number)$ ]] || refuse unknown
        lat=${BASH_REMATCH[1]} lon=${BASH_REMATCH[3]}
        awk -v a="$lat" -v b="$lon" 'BEGIN { exit !(a >= -90 && a <= 90 && b >= -180 && b <= 180) }' || refuse unknown
        installed || refuse not_installed
        if is_changed RECEIVER_LAT "$lat" || is_changed RECEIVER_LON "$lon"; then
            start_job set_location "$lat" "$lon"
        else
            echo '{"ok":true,"unchanged":true}'
        fi
        ;;
    push | "push "*)
        value=${line#push}
        [[ "$value" =~ ^(\ $target){0,5}$ ]] || refuse unknown
        value=${value# }
        installed || refuse not_installed
        if [ "$value" = "$(setting "$SETTINGS" NET_CONNECTORS)" ]; then
            echo '{"ok":true,"unchanged":true}'
        else
            read -r -a targets <<< "$value"
            if [ -n "$value" ]; then takes "${targets[@]}" || refuse unknown; fi
            start_job set_push "$value"
        fi
        ;;
    "self_update "*)
        value=${line#self_update }
        [[ "$value" =~ ^[0-9]{1,4}\.[0-9]{1,4}\.[0-9]{1,4}(-test[0-9]{1,4})?$ ]] || refuse unknown
        flock -w 1 "$JOBS/lock" true || refuse busy
        # From here on it can be cancelled; what is there was meant for the one before.
        install -d -m 0755 "$UPDATE" && rm -f "$UPDATE/cancel"
        systemctl start --no-block "adsbwatch_update@$value.service" >&2 || refuse failed
        echo '{"ok":true}'
        ;;
    self_update_cancel)
        # Heeded only while the package is downloaded.
        [ -d "$UPDATE" ] || refuse not_running
        : > "$UPDATE/cancel"
        echo '{"ok":true}'
        ;;
    *) refuse unknown ;;
esac
