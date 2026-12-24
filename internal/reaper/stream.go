package reaper

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

func (s *service) sweepStream(ctx context.Context, conn *pgxpool.Conn) error {
	if s == nil || s.queue == nil || conn == nil {
		return errors.New("sweep stream: missing dependency")
	}
	jobs, next, err := s.queue.RecoverIdle(ctx, s.consumer, s.cfg.StreamMinIdle, s.streamCursor, int64(s.cfg.BatchSize))
	if err != nil {
		return fmt.Errorf("sweep stream: reclaim idle jobs: %w", err)
	}
	// Continue the scan on the next tick, even when this page contains no idle
	// jobs. This keeps each sweep bounded by BatchSize without starving later entries.
	s.streamCursor = next
	if len(jobs) == 0 {
		return nil
	}

	var firstErr error
	finalized := 0
	for _, job := range jobs {
		if err := s.handleReclaimedJob(ctx, conn, job); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			s.logger.Warn("reclaim stream job failed",
				"entry_id", job.DeliveryID,
				"submission_id", job.SubmissionID,
				"err", err,
			)
			continue
		}
		finalized++
	}
	if finalized > 0 {
		s.logger.Info("swept abandoned judge jobs", "count", finalized)
	}
	return firstErr
}

func (s *service) handleReclaimedJob(ctx context.Context, conn *pgxpool.Conn, job bus.JudgeJob) error {
	if job.DeliveryID == "" {
		return errors.New("reclaim stream job: missing entry ID")
	}
	if job.DecodeErr != nil {
		s.logger.Warn("discard malformed reclaimed judge job", "entry_id", job.DeliveryID, "err", job.DecodeErr)
		return s.queue.Finalize(ctx, job.DeliveryID)
	}

	status, found, err := lookupSubmissionStatus(ctx, conn, job.SubmissionID)
	if err != nil {
		return err
	}
	if !found {
		s.logger.Warn("discard reclaimed job for missing submission",
			"entry_id", job.DeliveryID,
			"submission_id", job.SubmissionID,
		)
		return s.queue.Finalize(ctx, job.DeliveryID)
	}
	switch status {
	case "pending", "completed":
		ctx = telemetry.Extract(ctx, job.Trace)
		if err := s.dispatcher.Dispatch(ctx, job.SubmissionID); err != nil {
			return fmt.Errorf("dispatch replacement job %s: %w", job.SubmissionID, err)
		}
		telemetry.CountReaperActions(ctx, "stream_redispatched", 1)
		return s.queue.Finalize(ctx, job.DeliveryID)
	case "running":
		return nil
	default:
		return fmt.Errorf("reclaim stream job %s: invalid status %q", job.SubmissionID, status)
	}
}

func lookupSubmissionStatus(ctx context.Context, conn *pgxpool.Conn, submissionID uuid.UUID) (string, bool, error) {
	if conn == nil || submissionID == uuid.Nil {
		return "", false, errors.New("lookup submission status: invalid arguments")
	}
	var status string
	err := conn.QueryRow(ctx, `SELECT status FROM submissions WHERE id = $1`, submissionID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("lookup submission status: %w", err)
	}
	return status, true, nil
}
