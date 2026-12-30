package submission

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/nglong14/CodeDuel/internal/proto"
)

// Enqueue starts a new dispatch generation for a pending submission. The event
// commits with the caller's transaction, which must own the submission row.
// Deliveries of earlier generations become superseded.
func Enqueue(ctx context.Context, tx pgx.Tx, submissionID, eventID uuid.UUID) error {
	event, err := proto.EncodeSubmissionCreatedV1(ctx, proto.SubmissionCreatedV1Data{SubmissionID: submissionID.String()})
	if err != nil {
		return err
	}
	event.Metadata[proto.HeaderEventID] = eventID.String()
	if _, err := tx.Exec(ctx, `
		UPDATE submissions
		SET dispatch_event_id = $2, judge_sequence = NULL,
		    judge_dispatch_attempt = NULL, last_enqueued_at = NULL
		WHERE id = $1
	`, submissionID, eventID); err != nil {
		return fmt.Errorf("record dispatch generation: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO submission_outbox (submission_id, event_id, event)
		VALUES ($1, $2, $3)
		ON CONFLICT (submission_id) DO UPDATE
		SET event_id = EXCLUDED.event_id, event = EXCLUDED.event,
		    created_at = EXCLUDED.created_at, next_attempt_at = EXCLUDED.next_attempt_at
	`, submissionID, eventID, event); err != nil {
		return fmt.Errorf("queue submission event: %w", err)
	}
	return nil
}
