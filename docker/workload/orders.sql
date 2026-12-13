-- A selective filter on an unindexed column: the index advisor proposes
-- an index on customer_id (see docs/index-advisor.md).
\set cid random(0, 4999)
SELECT id, created_at FROM orders WHERE customer_id = :cid AND status = 'open' /*route='%2Forders',controller='orders'*/;
