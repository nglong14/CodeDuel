BEGIN;

DROP TABLE submission_outbox;
ALTER TABLE submissions DROP COLUMN dispatch_event_id;

COMMIT;
