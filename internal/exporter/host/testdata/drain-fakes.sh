# Stands in for the host commands that drain-exporters.sh runs. The test puts it in front of the script:
# functions win over commands, so nothing here reaches the systemd or podman of the machine.
#
# The state of the host is in $FAKE_ROOT/fake, one file per unit:
#   state/UNIT    its ActiveState
#   entered/UNIT  when it became active, in seconds since boot
#   lease/UNIT    when its lease ends, in seconds since boot
#   hup/UNIT      one line for every SIGHUP it got: when, in seconds since boot
#   timers/TIMER  after how many seconds it fires
fake=$FAKE_ROOT/fake

now() { cut -d. -f1 "$FAKE_ROOT/proc/uptime"; }

# settle lets every exporter that got SIGHUP exit once its lease is over.
settle() {
	local path unit lease
	for path in "$fake"/hup/*; do
		unit=${path##*/}
		lease=$(cat "$fake/lease/$unit" 2>/dev/null || echo 0)
		if (($(now) >= lease)); then
			echo failed >"$fake/state/$unit"
		fi
	done
}

# hangup delivers SIGHUP. An exporter that started less than 10 seconds ago is not ready for it.
hangup() {
	now >>"$fake/hup-sent"
	if (($(now) - $(cat "$fake/entered/$1") >= 10)); then
		now >>"$fake/hup/$1"
	fi
	settle
}

# sleep passes the time at once.
sleep() {
	echo "$(($(now) + $1)).00 0.00" >"$FAKE_ROOT/proc/uptime"
	SECONDS=$((SECONDS + $1))
	settle
}

systemctl() {
	local unit=${*: -1}
	case "$1 ${2-}" in
	"show --property=ActiveState") cat "$fake/state/$unit" 2>/dev/null || echo inactive ;;
	"show --property=ActiveEnterTimestampMonotonic") echo "$(cat "$fake/entered/$unit")000000" ;;
	"kill --kill-whom=main") hangup "$unit" ;;
	"stop --") (cd "$fake/timers" && rm -f -- $unit) ;;
	"start --no-block") echo active >"$fake/state/$unit" ;;
	"daemon-reload ") [[ -z ${FAKE_RELOAD_FAILS-} ]] ;;
	*)
		echo "unexpected: systemctl $*" >&2
		return 1
		;;
	esac
}

systemd-run() {
	local arg timer after
	for arg in "$@"; do
		case $arg in
		--unit=*) timer=${arg#*=}.timer ;;
		--on-active=*) after=${arg#*=} ;;
		esac
	done
	echo "$after" >"$fake/timers/$timer"
}

# The ID of a container is that of its unit with "id-" in front.
podman() {
	local arg=${*: -1}
	case $1 in
	ps) echo "id-${arg##*=}" ;;
	kill) hangup "${arg#id-}" ;;
	esac
}

if [[ ${FAKE_INSTALL_FAILS-} ]]; then
	install() {
		echo "install: no space left on device" >&2
		return 1
	}
fi
