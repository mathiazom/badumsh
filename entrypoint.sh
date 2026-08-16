#!/bin/sh
# Entrypoint for the badumsh container.
#
# Env vars (all optional, defaults set in the Dockerfile):
#   CONFIG_PATH    path to config.yml inside the container (default /config/config.yml)
#   CRON_SCHEDULE  standard 5-field cron expression (default "*/15 * * * *")
#   RUN_ON_START   "true"/"false" - run one backup immediately at container
#                  start, in addition to the schedule (default "true").
#                  Without this, the first backup only happens at the next
#                  scheduled tick, which could be a full interval away.
#   TZ             timezone CRON_SCHEDULE is interpreted in (default UTC)
set -eu

BIN=/usr/local/bin/badumsh
CONFIG_PATH="${CONFIG_PATH:-/config/config.yml}"
CRON_SCHEDULE="${CRON_SCHEDULE:-*/15 * * * *}"
RUN_ON_START="${RUN_ON_START:-true}"
CRONTAB_DIR=/etc/crontabs

log() {
	echo "[entrypoint] $*"
}

if [ ! -f "$CONFIG_PATH" ]; then
	log "No config file found at $CONFIG_PATH"
	log "Mount your config there, e.g.: -v \$(pwd)/config.yml:$CONFIG_PATH:ro"
	mkdir -p "$(dirname "$CONFIG_PATH")" 2>/dev/null || true
	if [ ! -e "$(dirname "$CONFIG_PATH")/.example-written" ]; then
		"$BIN" -init -config "$CONFIG_PATH.example" 2>/dev/null || true
		log "Wrote an example to $CONFIG_PATH.example for reference"
	fi
	exit 1
fi

if ! "$BIN" -validate -config "$CONFIG_PATH"; then
	log "Config at $CONFIG_PATH failed validation (see above) - fix it and restart the container."
	exit 1
fi

# SSH material must be mounted somewhere OTHER than /root/.ssh directly
# (default: /ssh-keys, read-only) and gets copied in here instead. This is
# deliberate: OpenSSH refuses to use key/config files unless they're owned
# by the running user with strict permissions, and a `:ro` bind mount can't
# be chmod'd (or chown'd) in place - that attempt fails silently, which is
# exactly what caused "Bad owner or permissions on /root/.ssh/config"
# errors when files were bind-mounted straight into /root/.ssh. Copying
# gives us fresh, root-owned files we can set correct permissions on,
# without ever touching anything on the host.
SSH_SOURCE_DIR="${SSH_SOURCE_DIR:-/ssh-keys}"
if [ -d "$SSH_SOURCE_DIR" ]; then
	mkdir -p /root/.ssh
	find "$SSH_SOURCE_DIR" -maxdepth 1 -type f -exec cp {} /root/.ssh/ \;
	chmod 700 /root/.ssh
	find /root/.ssh -maxdepth 1 -type f -exec chmod 600 {} \;
	log "Copied SSH material from $SSH_SOURCE_DIR into /root/.ssh"
fi

mkdir -p "$CRONTAB_DIR"
# Redirecting job output to /proc/1/fd/1 and /proc/1/fd/2 is the standard
# trick for getting cron job output into `docker logs`: since crond itself
# becomes PID 1 below, its own stdout/stderr *is* the container's.
echo "$CRON_SCHEDULE $BIN -config $CONFIG_PATH -backup >>/proc/1/fd/1 2>>/proc/1/fd/2" > "$CRONTAB_DIR/root"

log "Config OK. Schedule: '$CRON_SCHEDULE' (TZ=${TZ:-UTC})"

if [ "$RUN_ON_START" = "true" ]; then
	log "RUN_ON_START=true - running an initial backup now, then following the schedule..."
	"$BIN" -config "$CONFIG_PATH" -backup || log "Initial backup reported an issue (see above) - continuing on schedule regardless."
fi

log "Starting cron scheduler in the foreground."
exec crond -f -l 8 -L /dev/stdout -c "$CRONTAB_DIR"