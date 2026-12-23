# Stands in for the host commands that drain-exporters.sh runs. The test puts it in front of the script:
# functions win over commands, so nothing here reaches the systemd or podman of the machine.
#
# The state of the host is in $FAKE_ROOT/fake, one file per unit:
#   state/UNIT    its ActiveState
#   entered/UNIT  when it became active, in seconds since boot
#   lease/UNIT    when its lease ends, in seconds since boot
#   hup/UNIT      one line for every SIGHUP it got: when, in seconds since boot
#   timers/TIMER  after how many seconds it fires
# and "now" has the time, in seconds since boot. The PID of an exporter is the name of its unit.
fake=$FAKE_ROOT/fake

now() { cat "$fake/now"; }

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
	if (($(now) - $(cat "$fake/entered/$1") >= 10)); then
		now >>"$fake/hup/$1"
	fi
	settle
}

# sleep passes the time at once.
sleep() {
	echo $(($(now) + $1)) >"$fake/now"
	SECONDS=$((SECONDS + $1))
	settle
}

systemctl() {
	local unit=${*: -1}
	case "$1 ${2-}" in
	"show --property=ActiveState") cat "$fake/state/$unit" 2>/dev/null || echo inactive ;;
	"show --property=MainPID")
		# The main process of a quadlet is not the exporter but conmon, outside of the container
		if [[ -e $FAKE_ROOT/etc/containers/systemd/${unit%.service}.container ]]; then
			echo conmon
		else
			echo "$unit"
		fi
		;;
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

podman() {
	case "$1 $2 $4 $5" in
	"ps --filter --format {{.Pid}}") echo "${3##*=}" ;;
	*)
		echo "unexpected: podman $*" >&2
		return 1
		;;
	esac
}

# pkill only takes the signal for the child of "jmp run". Any other way to send it kills the
# processes of the drivers.
pkill() {
	if [[ "$1 $2 $3 $5 $6" != "--signal HUP --parent --full jmp run" || ! -e $fake/state/$4 ]]; then
		echo "unexpected: pkill $*" >&2
		return 1
	fi
	hangup "$4"
}

if [[ ${FAKE_INSTALL_FAILS-} ]]; then
	install() {
		echo "install: no space left on device" >&2
		return 1
	}
fi
