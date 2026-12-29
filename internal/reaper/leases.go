package reaper

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

func (s *service) reclaimLeases(ctx context.Context, conn *pgxpool.Conn) error {
	reset, poisoned := 0, 0
	err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, attempts FROM submissions
			WHERE status = 'running' AND (lease_until IS NULL OR lease_until <= clock_timestamp())
			ORDER BY lease_until NULLS FIRST, id
			LIMIT $1 FOR UPDATE SKIP LOCKED
		`, s.cfg.BatchSize)
		if err != nil {
			return err
		}
		type expiredLease struct {
			ID       uuid.UUID
			Attempts int
		}
		leases, err := pgx.CollectRows(rows, pgx.RowToStructByPos[expiredLease])
		if err != nil {
			return err
		}
		for _, lease := range leases {
			if lease.Attempts >= s.cfg.MaxAttempts {
				if err := failSubmission(ctx, tx, lease.ID); err != nil {
					return err
				}
				poisoned++
				continue
			}
			if _, err := tx.Exec(ctx, `
				UPDATE submissions SET status = 'pending', attempt_token = NULL,
				    lease_until = NULL, last_enqueued_at = NULL
				WHERE id = $1
			`, lease.ID); err != nil {
				return err
			}
			reset++
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("reclaim leases: %w", err)
	}
	telemetry.CountReaperActions(ctx, "lease_reset", reset)
	telemetry.CountReaperActions(ctx, "lease_poisoned", poisoned)
	if reset+poisoned > 0 {
		s.logger.InfoContext(ctx, "reclaimed expired leases", "reset", reset, "poisoned", poisoned)
	}
	return nil
}

// Only the latest stored message can exhaust a submission. A lease reset
// advances attempts relative to the original dispatch, even if a subsequent
// publish is deduplicated and returns the same stream sequence.
func (s *service) handleDeadLetter(ctx context.Context, event proto.Event) error {
	data, err := proto.DecodeSubmissionCreatedV1(event)
	if err != nil {
		s.logger.WarnContext(ctx, "malformed submission archived in DLQ", "err", err)
		return nil
	}
	seq, err := strconv.ParseUint(event.Metadata[bus.HeaderSourceSequence], 10, 63)
	if err != nil || seq == 0 {
		return errors.New("missing dead-letter source sequence")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var id uuid.UUID
		err := tx.QueryRow(ctx, `
			SELECT id FROM submissions
			WHERE id = $1 AND judge_sequence = $2 AND (
			  (status = 'pending' AND attempts = judge_dispatch_attempt) OR
			  (status = 'running' AND attempts = judge_dispatch_attempt + 1
			   AND (lease_until IS NULL OR lease_until <= clock_timestamp()))
			)
			FOR UPDATE
		`, data.SubmissionID, seq).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock exhausted submission: %w", err)
		}
		return failSubmission(ctx, tx, id)
	})
}

// The caller holds the submission row lock. Validate both notifications
// before changing the verdict and commit them in the same transaction.
func failSubmission(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	var request, match, player, opponent uuid.UUID
	var total int
	err := tx.QueryRow(ctx, `
		SELECT s.request_id, s.match_id, s.player_id, mp.user_id, jsonb_array_length(p.test_cases)
		FROM submissions s
		JOIN matches m ON m.id = s.match_id
		JOIN problems p ON p.id = m.problem_id
		JOIN match_players mp ON mp.match_id = s.match_id AND mp.user_id <> s.player_id
		WHERE s.id = $1
	`, id).Scan(&request, &match, &player, &opponent, &total)
	if err != nil {
		return fmt.Errorf("load failure recipients for %s: %w", id, err)
	}
	events, err := buildFailedResultEvents(ctx, id, request, match, player, [2]uuid.UUID{player, opponent}, total)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE submissions
		SET status = 'completed', result = 'failed', failure_kind = 'infrastructure_error',
		    attempt_token = NULL, lease_until = NULL, finished_at = clock_timestamp()
		WHERE id = $1
	`, id); err != nil {
		return err
	}
	for _, event := range events {
		if _, err := tx.Exec(ctx, `
			INSERT INTO judge_failure_outbox (submission_id, recipient_id, event)
			VALUES ($1, $2, $3)
		`, id, event.Recipients[0], event.Event); err != nil {
			return fmt.Errorf("queue failure notification: %w", err)
		}
	}
	return nil
}
