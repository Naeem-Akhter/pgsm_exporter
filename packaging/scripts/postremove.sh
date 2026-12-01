#!/bin/sh
# The system user is kept on removal, as Debian policy recommends, so file
# ownership stays consistent if the package is installed again.
set -e
if [ -d /run/systemd/system ]; then
    systemctl daemon-reload || true
fi
