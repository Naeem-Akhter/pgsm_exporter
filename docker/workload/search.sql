-- A filter on an unindexed column: pg_stat_monitor captures a
-- "Seq Scan ... Filter:" plan, which the query.seq_scan advisor reports.
\set bid random(1, :scale)
SELECT count(*) FROM pgbench_accounts WHERE bid = :bid AND abalance <> 0 /*route='%2Fsearch',controller='accounts'*/;
