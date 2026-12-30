BEGIN;

-- The current dispatch generation. NULL marks work published before the outbox.
ALTER TABLE submissions ADD COLUMN dispatch_event_id UUID;

CREATE TABLE submission_outbox (
    submission_id UUID PRIMARY KEY REFERENCES submissions(id) ON DELETE CASCADE,
    event_id UUID NOT NULL UNIQUE,
    event JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX submission_outbox_due ON submission_outbox (next_attempt_at);

-- Give every pending submission a new generation. Messages published before this
-- migration are then superseded.
UPDATE submissions
SET dispatch_event_id = gen_random_uuid(),
    judge_sequence = NULL,
    judge_dispatch_attempt = NULL,
    last_enqueued_at = NULL
WHERE status = 'pending';

-- The event column holds a JSON proto.Event, whose Payload is base64.
INSERT INTO submission_outbox (submission_id, event_id, event, next_attempt_at)
SELECT id, dispatch_event_id, jsonb_build_object(
           'Name', 'submission.created.v1',
           'Payload', replace(encode(convert_to(jsonb_build_object('submission_id', id)::text, 'UTF8'), 'base64'), E'\n', ''),
           'Metadata', jsonb_build_object('Nats-Msg-Id', dispatch_event_id)
       ), created_at
FROM submissions
WHERE status = 'pending';

COMMIT;
