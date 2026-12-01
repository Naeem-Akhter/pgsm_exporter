#!/bin/sh
# Debian passes "remove" (or "upgrade"); RPM passes the number of
# versions that will remain: 0 means a real removal.
set -e
case "$1" in
    remove|0)
        if [ -d /run/systemd/system ]; then
            systemctl disable --now pgsm-exporter.service || true
        fi
        ;;
esac
