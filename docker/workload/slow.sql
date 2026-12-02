-- A deliberately slow query, so the dashboard has an obvious outlier.
SELECT pg_sleep(0.2) /*route='%2Fcheckout',controller='orders'*/;
