-- Partial expression index for WorkerByRef lookups by worker ID so they seek
-- instead of scanning sessions and parsing worker JSON on every row.
CREATE INDEX sessions_worker_id ON sessions (CASE WHEN json_valid(worker) THEN json_extract(worker, '$.id') END) WHERE worker <> '';
