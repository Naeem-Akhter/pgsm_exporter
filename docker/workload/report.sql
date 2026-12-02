-- A full scan, so shared block hits/reads are visible on the dashboard.
-- The trailing comment is a sqlcommenter tag, as an ORM would add it.
SELECT count(*), avg(abalance) FROM pgbench_accounts /*route='%2Freports',controller='reports'*/;
