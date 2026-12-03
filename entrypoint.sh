#!/bin/sh
# Starts as root only to hand /data to the app user: a host folder bind-mounted there belongs to
# root (Docker creates it) or to whoever made it, and Docker never changes its owner. Files left by
# `docker exec` without `-u app` are fixed here too, on the next start. Then drops privileges.
set -e
if [ "$(id -u)" = "0" ]; then
    find /data \( ! -user app -o ! -group app \) -exec chown app:app {} +
    exec su-exec app "$@"
fi
exec "$@"
