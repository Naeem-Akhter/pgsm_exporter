# PostgreSQL with pg_stat_monitor built from a pinned upstream release.
# (pg_stat_monitor is not in the PGDG apt repo used by the official image.)
# pg_wait_sampling is built the same way, for the wait_sampling module.
ARG PG_MAJOR=18
FROM postgres:${PG_MAJOR}

ARG PGSM_VERSION=2.4.1
ARG PG_WAIT_SAMPLING_VERSION=1.1.11

RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends \
        build-essential curl ca-certificates libkrb5-dev "postgresql-server-dev-${PG_MAJOR}" \
        "postgresql-${PG_MAJOR}-hypopg"; \
    curl -fsSL "https://github.com/percona/pg_stat_monitor/archive/refs/tags/${PGSM_VERSION}.tar.gz" \
        | tar -xz -C /tmp; \
    make -C "/tmp/pg_stat_monitor-${PGSM_VERSION}" USE_PGXS=1 install; \
    curl -fsSL "https://github.com/postgrespro/pg_wait_sampling/archive/refs/tags/v${PG_WAIT_SAMPLING_VERSION}.tar.gz" \
        | tar -xz -C /tmp; \
    make -C "/tmp/pg_wait_sampling-${PG_WAIT_SAMPLING_VERSION}" USE_PGXS=1 install; \
    apt-get purge -y --auto-remove build-essential curl libkrb5-dev "postgresql-server-dev-${PG_MAJOR}"; \
    rm -rf /tmp/pg_stat_monitor-* /tmp/pg_wait_sampling-* /var/lib/apt/lists/*

# Runs once, on first start with an empty data directory.
COPY init.sql /docker-entrypoint-initdb.d/
