BEGIN;

ALTER TABLE submissions
    ADD COLUMN judge_sequence BIGINT,
    ADD COLUMN judge_dispatch_attempt INTEGER;

CREATE TABLE judge_failure_outbox (
    submission_id UUID NOT NULL REFERENCES submissions(id) ON DELETE CASCADE,
    recipient_id UUID NOT NULL,
    event JSONB NOT NULL,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (submission_id, recipient_id)
);
CREATE INDEX judge_failure_due ON judge_failure_outbox (next_attempt_at);

COMMIT;
