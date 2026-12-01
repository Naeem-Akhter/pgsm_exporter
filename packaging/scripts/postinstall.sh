#!/bin/sh
# Not enabled or started here: it needs a DSN first.
set -e
if [ -d /run/systemd/system ]; then
    systemctl daemon-reload || true
    # On upgrade, restart a running instance so it uses the new binary.
    systemctl try-restart pgsm-exporter.service || true
fi
echo "pgsm-exporter: set PGSM_EXPORTER_DSN in /etc/default/pgsm-exporter, then run"
echo "  systemctl enable --now pgsm-exporter"
