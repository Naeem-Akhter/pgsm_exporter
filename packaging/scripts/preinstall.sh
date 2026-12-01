#!/bin/sh
# Runs before the files are unpacked, so the config file can be owned by
# the service's group. Works on both Debian (dpkg) and RPM systems.
set -e
if ! getent group pgsm-exporter >/dev/null; then
    groupadd --system pgsm-exporter
fi
if ! getent passwd pgsm-exporter >/dev/null; then
    useradd --system --gid pgsm-exporter --no-create-home \
        --home-dir /nonexistent --shell /usr/sbin/nologin \
        --comment "pgsm_exporter service" pgsm-exporter
fi
