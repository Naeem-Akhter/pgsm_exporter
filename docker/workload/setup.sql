-- A table without the index its queries need, for the index advisor.
CREATE TABLE IF NOT EXISTS orders AS
SELECT i AS id, (i * 7919) % 5000 AS customer_id, (ARRAY['open','paid','sent'])[1 + i % 3] AS status,
       now() - i * interval '1 minute' AS created_at, repeat('x', 100) AS note
FROM generate_series(1, 50000) AS i;
ANALYZE orders;
