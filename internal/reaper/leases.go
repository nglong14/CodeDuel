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
	"github.com/nglong14/CodeDuel/internal/submission"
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
				UPDATE submissions SET status = 'pending', attempt_token = NULL, lease_until = NULL
				WHERE id = $1
			`, lease.ID); err != nil {
				return err
			}
			if err := submission.Enqueue(ctx, tx, lease.ID, uuid.New()); err != nil {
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

// Only the current generation's recorded message can exhaust a submission.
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
		var dispatchID uuid.NullUUID
		var unrecorded, exhausted bool
		err := tx.QueryRow(ctx, `
			SELECT id, dispatch_event_id, status = 'pending' AND judge_sequence IS NULL, COALESCE(judge_sequence = $2 AND (
			  (status = 'pending' AND attempts = judge_dispatch_attempt) OR
			  (status = 'running' AND attempts = judge_dispatch_attempt + 1
			   AND (lease_until IS NULL OR lease_until <= clock_timestamp()))
			), false)
			FROM submissions
			WHERE id = $1
			FOR UPDATE
		`, data.SubmissionID, seq).Scan(&id, &dispatchID, &unrecorded, &exhausted)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock exhausted submission: %w", err)
		}
		if dispatchID.Valid {
			if dispatchID.UUID.String() != event.EventID() {
				return nil
			}
			// The broker accepted this generation, but no worker claimed it and the
			// relay did not record it. Waiting for the relay can deadlock: this
			// message may be what keeps the work stream full.
			if unrecorded {
				s.logger.WarnContext(ctx, "requeue exhausted submission with unrecorded publication",
					"submission_id", id, "event_id", event.EventID())
				return submission.Enqueue(ctx, tx, id, uuid.New())
			}
		}
		if !exhausted {
			return nil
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
