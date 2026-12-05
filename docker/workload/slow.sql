-- A deliberately slow query, so the dashboard has an obvious outlier.
-- Its length comes from pgbench -D checkout_sleep (CHECKOUT_SLEEP in compose.yaml).
SELECT pg_sleep(:checkout_sleep) /*route='%2Fcheckout',controller='orders'*/;
