#!/bin/sh
# Install the Karabas Go update mirror on Debian (or any systemd distribution).
# Run from the directory with mirror.py, as root:
#
#     sudo ./install-debian.sh
#
# The service listens on port 8095 by default.  The port is kept in
# /etc/default/karabas-mirror; edit it there and restart the service.
set -eu

PREFIX=/opt/karabas-mirror
DATA=/var/lib/karabas-mirror
SERVICE=karabas-mirror.service
UNIT=/etc/systemd/system/$SERVICE
ENVFILE=/etc/default/karabas-mirror
DEFAULT_PORT=8095

if [ "$(id -u)" -ne 0 ]; then
    echo "run as root: sudo $0" >&2
    exit 1
fi

SRC=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
if [ ! -f "$SRC/mirror.py" ]; then
    echo "$SRC/mirror.py not found" >&2
    exit 1
fi
if ! command -v python3 >/dev/null 2>&1; then
    echo "Python 3 is not installed. Run: apt-get update && apt-get install -y python3" >&2
    exit 1
fi
if ! command -v systemctl >/dev/null 2>&1; then
    echo "systemd is not available" >&2
    exit 1
fi

# The unprivileged account that owns the mirror data.
if ! id karabas >/dev/null 2>&1; then
    useradd --system --home "$DATA" --shell /usr/sbin/nologin karabas
fi

install -d -o root -g root -m 0755 "$PREFIX"
install -d -o karabas -g karabas -m 0750 "$DATA"
chown karabas:karabas "$DATA"
chmod 0750 "$DATA"

install -m 0755 "$SRC/mirror.py" "$PREFIX/mirror.py"
install -m 0644 "$SRC/README.md" "$PREFIX/README.md" 2>/dev/null || true

# The port is a setting, not part of the code: an existing file is never overwritten.
if [ ! -f "$ENVFILE" ]; then
    install -d -o root -g root -m 0755 /etc/default
    cat > "$ENVFILE" <<EOF
KARABAS_MIRROR_PORT=$DEFAULT_PORT
# Optional: use one upstream only (e.g. when only karabas.uk goes through a VPN):
#KARABAS_MIRROR_UPSTREAM=http://karabas.uk/dl/cores/
# More patient downloads on a slow link:
#KARABAS_MIRROR_TIMEOUT=120
#KARABAS_MIRROR_RETRIES=5
EOF
    chmod 0644 "$ENVFILE"
fi
PORT=$(sed -n 's/^KARABAS_MIRROR_PORT=//p' "$ENVFILE" | tail -n 1 | tr -d '"')
PORT=${PORT:-$DEFAULT_PORT}

install -m 0644 "$SRC/$SERVICE" "$UNIT"

systemctl daemon-reload
systemctl enable "$SERVICE"
if ! systemctl restart "$SERVICE"; then
    systemctl --no-pager --full status "$SERVICE" || true
    echo "the service did not start; see: journalctl -u $SERVICE" >&2
    exit 1
fi

sleep 1
systemctl --no-pager --full status "$SERVICE" || true

ADDR=$(hostname -I 2>/dev/null | awk '{print $1}')
echo
echo "Mirror: http://${ADDR:-<debian-host>}:${PORT}/dl/cores/"
echo "Port:   ${PORT} (${ENVFILE})"
echo "Data:   $DATA"
echo "Logs:   journalctl -u $SERVICE -f"
echo
echo "The first sync downloads about 170 MB in the background."
