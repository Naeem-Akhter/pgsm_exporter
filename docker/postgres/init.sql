CREATE EXTENSION IF NOT EXISTS pg_stat_monitor;

-- Least-privilege login for the exporter. pg_read_all_stats lets it see
-- statistics for every user's queries, not only its own.
CREATE ROLE pgsm_exporter LOGIN PASSWORD 'pgsm_exporter';
GRANT pg_read_all_stats TO pgsm_exporter;
