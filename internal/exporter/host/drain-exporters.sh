#!/usr/bin/bash
# Drains the Jumpstarter exporters of a host before Flight Control reboots it into a new OS image.
#
# The Flight Control agent runs "drain" as a beforeRebooting hook, after it staged the image and
# right before it reboots. Every running exporter gets SIGHUP: an idle one exits at once, and a
# leased one exits once its lease and its afterLease hook are done. A runtime drop-in keeps an
# exporter that exited from restarting. It lives in /run, so the reboot ends the drain and the
# exporters start on the new image.
#
# A drain that runs out of time releases the exporters and fails, and the agent then fails the
# update instead of rebooting. Two timers release the exporters when the drain cannot: one armed
# when the drain starts, for a drain that is killed, and one armed when it succeeds, for an agent
# that does not reboot after all. The reboot removes both.
set -euo pipefail
shopt -s nullglob
# The agent runs hooks without an environment
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin

readonly dropin=50-jumpstarter-drain.conf
# The timers run a copy of the script: when the update fails after the drain, the agent rolls the
# files back, and a script that came with the update is gone with them.
readonly script_copy=/run/jumpstarter-drain/drain-exporters.sh
readonly timer_prefix=jumpstarter-drain-
# How long after its own timeout a drain that was killed releases the exporters
readonly backstop_delay=600
# How long after a drain that succeeded the exporters are released if the reboot does not come
readonly release_delay=600
# How long an exporter has to run before it gets the signal: while it starts, it can miss it
readonly startup_grace=60

# When each exporter that got the signal had started, by unit
declare -A signaled=()

# release lets every exporter that a drain holds restart, and starts it.
release() {
	local paths=(/run/systemd/system/*.service.d/"$dropin") path unit
	rm -f -- "${paths[@]}"
	# Without the drop-ins no later release finds the exporters, so start them even if this fails
	systemctl daemon-reload || echo "reloading systemd failed" >&2
	for path in "${paths[@]}"; do
		unit=${path%/*}
		unit=${unit##*/}
		unit=${unit%.d}
		# An exporter that is gone by now does not keep the others stopped
		systemctl start --no-block -- "$unit" || echo "starting $unit failed" >&2
	done
}

# arm_release starts the timer $1 that releases the exporters in $2 seconds.
arm_release() {
	systemd-run --quiet --collect --unit="$1" --on-active="$2" /usr/bin/bash "$script_copy" release
}

# signal asks the exporter of a unit to exit once it is not leased.
signal() {
	local unit=$1 found
	local -a containers
	if [[ ! -e /etc/containers/systemd/${unit%.service}.container ]]; then
		systemctl kill --kill-whom=main --signal=SIGHUP -- "$unit"
		return
	fi
	# Podman labels the container of a quadlet with its unit, whatever the container is called
	found=$(podman ps --quiet --filter "label=PODMAN_SYSTEMD_UNIT=$unit") || return
	[[ -n $found ]] || return
	mapfile -t containers <<<"$found"
	podman kill --signal HUP -- "${containers[@]}" >/dev/null
}

# signal_once signals the exporter of an active unit unless it did so since the exporter started. The
# exporter passes the signal on to the processes that its drivers run, such as QEMU, which die of it:
# signaling a leased exporter again would break its lease.
signal_once() {
	local unit=$1 started uptime
	started=$(systemctl show --property=ActiveEnterTimestampMonotonic --value -- "$unit") || return
	[[ ${signaled[$unit]-} != "$started" ]] || return 0
	read -r uptime _ </proc/uptime
	((${uptime%.*} - started / 1000000 >= startup_grace)) || return 0
	signal "$unit" || return
	signaled[$unit]=$started
}

active_state() {
	systemctl show --property=ActiveState --value -- "$1"
}

# abort ends a drain that failed. The timers go last: they are the way out if this is killed halfway.
abort() {
	release
	systemctl stop -- "$timer_prefix*.timer"
}

drain() {
	local timeout=$1 units=() unit config state pending
	local id=$EPOCHSECONDS-$$
	local backstop=${timer_prefix}backstop-$id

	# From here on a failure also releases what an earlier drain still holds, whose timers go now:
	# they would end this drain
	trap abort EXIT
	systemctl stop -- "$timer_prefix*.timer"
	install -D -m 0755 -- "${BASH_SOURCE[0]}" "$script_copy"
	arm_release "$backstop" $((timeout + backstop_delay))

	# Hold the exporters that run now. An exporter that is stopped stays as it is.
	for config in /etc/jumpstarter/exporters/*.yaml; do
		unit=${config##*/}
		unit=${unit%.yaml}.service
		# A state that cannot be read counts as running: the drain finds out on its next look
		state=$(active_state "$unit") || state=unknown
		if [[ $state != inactive && $state != failed ]]; then
			units+=("$unit")
			mkdir -p "/run/systemd/system/$unit.d"
			printf '[Service]\nRestart=no\n' >"/run/systemd/system/$unit.d/$dropin"
		fi
	done
	systemctl daemon-reload

	local deadline=$((SECONDS + timeout))
	while :; do
		pending=()
		for unit in "${units[@]}"; do
			state=$(active_state "$unit") || state=unknown
			case $state in
			inactive | failed) continue ;;
			active) signal_once "$unit" || echo "signaling $unit failed" >&2 ;;
			esac
			pending+=("$unit")
		done
		((${#pending[@]})) || break
		if ((SECONDS >= deadline)); then
			echo "exporters still leased after ${timeout}s: ${pending[*]}" >&2
			exit 1
		fi
		sleep 5
	done

	arm_release "${timer_prefix}release-$id" "$release_delay"
	systemctl stop -- "$backstop.timer"
	trap - EXIT
	echo "drained ${#units[@]} exporters: ${units[*]}"
}

case ${1-} in
drain) drain "$2" ;;
release) release ;;
*)
	echo "usage: $0 drain TIMEOUT_SECONDS | release" >&2
	exit 2
	;;
esac
