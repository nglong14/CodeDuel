package submission

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

const (
	DefaultDispatchBatchSize = 32

	publishTimeout = 5 * time.Second
	// Leaves time to record the outcome of a publish that timed out.
	rowTimeout     = 10 * time.Second
	observeTimeout = 2 * time.Second
)

// Relay moves submission events from the outbox to the judge work queue.
type Relay struct {
	logger     *slog.Logger
	db         *pgxpool.Pool
	queue      bus.SequencedPublisher
	retryAfter time.Duration
	batchSize  int
}

func NewRelay(logger *slog.Logger, db *pgxpool.Pool, queue bus.SequencedPublisher, retryAfter time.Duration, batchSize int) (*Relay, error) {
	if logger == nil || db == nil || queue == nil {
		return nil, errors.New("initialize submission relay: missing dependency")
	}
	if retryAfter <= 0 {
		return nil, errors.New("initialize submission relay: retry interval must be positive")
	}
	if batchSize <= 0 {
		return nil, errors.New("initialize submission relay: batch size must be positive")
	}
	return &Relay{logger: logger, db: db, queue: queue, retryAfter: retryAfter, batchSize: batchSize}, nil
}

// DispatchPending publishes up to one batch of due events, one transaction per
// event, and returns how many were published and finalized. A rejected publish
// is logged and rescheduled without returning an error.
func (r *Relay) DispatchPending(ctx context.Context) (int, error) {
	published := 0
	for range r.batchSize {
		found, sent, err := r.dispatchNext(ctx)
		if err != nil {
			return published, fmt.Errorf("dispatch submission event: %w", err)
		}
		if !found {
			break
		}
		if sent {
			published++
		}
	}
	return published, nil
}

// The row locks span the publish so competing relays skip the event, and so
// Judge cannot claim the submission before the outcome is committed.
func (r *Relay) dispatchNext(ctx context.Context) (found, sent bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, rowTimeout)
	defer cancel()
	err = pgx.BeginFunc(ctx, r.db, func(tx pgx.Tx) error {
		var id, eventID uuid.UUID
		var event proto.Event
		var status string
		err := tx.QueryRow(ctx, `
			SELECT o.submission_id, o.event_id, o.event, s.status
			FROM submission_outbox o
			JOIN submissions s ON s.id = o.submission_id
			WHERE o.next_attempt_at <= statement_timestamp()
			ORDER BY o.next_attempt_at
			LIMIT 1
			FOR UPDATE OF o, s SKIP LOCKED
		`).Scan(&id, &eventID, &event, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock outbox row: %w", err)
		}
		found = true
		if status == "pending" {
			sequence, duplicate, err := r.publish(ctx, id, event)
			if err != nil {
				r.logger.WarnContext(ctx, "retry submission publish",
					"submission_id", id, "event_id", eventID, "retry_in", r.retryAfter, "err", err)
				_, err = tx.Exec(ctx, `
					UPDATE submission_outbox
					SET next_attempt_at = clock_timestamp() + ($2 * interval '1 microsecond')
					WHERE submission_id = $1
				`, id, r.retryAfter.Microseconds())
				return err
			}
			// A duplicate was accepted by an attempt that was never recorded, and
			// its deliveries may already be spent. Leaving the sequence unrecorded
			// makes Reaper start a new generation instead of failing the submission.
			if _, err := tx.Exec(ctx, `
				UPDATE submissions
				SET last_enqueued_at = clock_timestamp(),
				    judge_sequence = CASE WHEN $3 THEN judge_sequence ELSE $2 END,
				    judge_dispatch_attempt = CASE WHEN $3 THEN judge_dispatch_attempt ELSE attempts END
				WHERE id = $1
			`, id, int64(sequence), duplicate); err != nil {
				return fmt.Errorf("record publication: %w", err)
			}
			sent = true
		}
		_, err = tx.Exec(ctx, `DELETE FROM submission_outbox WHERE submission_id = $1`, id)
		return err
	})
	return found, sent && err == nil, err
}

func (r *Relay) publish(ctx context.Context, id uuid.UUID, event proto.Event) (uint64, bool, error) {
	// Continue the trace of whoever queued the event.
	ctx, span := telemetry.Tracer.Start(event.Context(ctx), "submission.enqueue",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(attribute.String("submission.id", id.String())))
	defer span.End()
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	sequence, duplicate, err := r.queue.PublishWithSequence(ctx, event.Name, event)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "enqueue failed")
	}
	return sequence, duplicate, err
}

// ObserveBacklog reports the outbox size and the age of its oldest event at
// each metric collection, including while the relay is stalled.
func ObserveBacklog(db *pgxpool.Pool) (metric.Registration, error) {
	return telemetry.ObserveSubmissionOutbox(func(ctx context.Context) (int64, float64, error) {
		ctx, cancel := context.WithTimeout(ctx, observeTimeout)
		defer cancel()
		var backlog int64
		var oldestSeconds float64
		err := db.QueryRow(ctx, `
			SELECT count(*), COALESCE(EXTRACT(EPOCH FROM clock_timestamp() - min(created_at)), 0)::float8
			FROM submission_outbox
		`).Scan(&backlog, &oldestSeconds)
		return backlog, oldestSeconds, err
	})
}
