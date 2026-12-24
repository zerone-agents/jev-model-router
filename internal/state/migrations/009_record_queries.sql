ALTER TABLE routing_records ADD COLUMN query_id TEXT;
CREATE INDEX routing_records_query ON routing_records(COALESCE(query_id,request_id),sequence);
