-- A full scan, so shared block hits/reads are visible on the dashboard.
SELECT count(*), avg(abalance) FROM pgbench_accounts;
