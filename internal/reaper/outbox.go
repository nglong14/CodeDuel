package reaper

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

// Retire each recipient independently. A crash between Redis accepting a
// publish and PostgreSQL committing its deletion can replay the stable ID.
func (s *service) publishFailures(ctx context.Context, conn *pgxpool.Conn) error {
	for range 2 * s.cfg.BatchSize {
		err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			var submission, recipient uuid.UUID
			var event proto.Event
			err := tx.QueryRow(ctx, `
				SELECT submission_id, recipient_id, event FROM judge_failure_outbox
				WHERE next_attempt_at <= statement_timestamp()
				ORDER BY next_attempt_at LIMIT 1 FOR UPDATE SKIP LOCKED
			`).Scan(&submission, &recipient, &event)
			if err != nil {
				return err
			}
			if err := s.publish(event.Context(ctx), bus.Notification{Recipients: []uuid.UUID{recipient}, Event: event}); err != nil {
				s.logger.WarnContext(ctx, "retry failure notification", "submission_id", submission, "recipient", recipient, "err", err)
				_, err = tx.Exec(ctx, `
					UPDATE judge_failure_outbox
					SET next_attempt_at = clock_timestamp() + $3 * interval '1 microsecond'
					WHERE submission_id = $1 AND recipient_id = $2
				`, submission, recipient, s.cfg.Interval.Microseconds())
				return err
			}
			_, err = tx.Exec(ctx, `DELETE FROM judge_failure_outbox WHERE submission_id = $1 AND recipient_id = $2`, submission, recipient)
			return err
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("deliver failure notification: %w", err)
		}
	}
	return nil
}
