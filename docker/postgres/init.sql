CREATE EXTENSION IF NOT EXISTS pg_stat_monitor;
-- Only usable when pg_wait_sampling is in shared_preload_libraries, as
-- in compose.yaml; creating it is harmless otherwise.
CREATE EXTENSION IF NOT EXISTS pg_wait_sampling;
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;

-- Least-privilege login for the exporter. pg_read_all_stats lets it see
-- statistics for every user's queries, not only its own.
CREATE ROLE pgsm_exporter LOGIN PASSWORD 'pgsm_exporter';
GRANT pg_read_all_stats TO pgsm_exporter;
