CREATE EXTENSION IF NOT EXISTS pg_stat_monitor;
-- Only usable when pg_wait_sampling is in shared_preload_libraries, as
-- in compose.yaml; creating it is harmless otherwise.
CREATE EXTENSION IF NOT EXISTS pg_wait_sampling;
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;

-- Least-privilege login for the exporter. pg_read_all_stats lets it see
-- statistics for every user's queries, not only its own.
CREATE ROLE pgsm_exporter LOGIN PASSWORD 'pgsm_exporter';
GRANT pg_read_all_stats TO pgsm_exporter;

-- For the optional index advisor (--advisor.index-dsn): hypopg, and a
-- second login that may read tables. Planning a query needs SELECT on its
-- tables, which the exporter's own role must not have.
CREATE EXTENSION IF NOT EXISTS hypopg;
CREATE ROLE pgsm_index_advisor LOGIN PASSWORD 'pgsm_index_advisor';
GRANT pg_read_all_data TO pgsm_index_advisor;
