BEGIN;

DROP TABLE judge_failure_outbox;
ALTER TABLE submissions DROP COLUMN judge_sequence, DROP COLUMN judge_dispatch_attempt;

COMMIT;
