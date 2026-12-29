package submission

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

const DefaultDispatchBatchSize = 32

type immediateDispatcher interface {
	Dispatch(context.Context, uuid.UUID) error
}

// Dispatcher bridges durable pending submissions to the judge work queue.
type Dispatcher struct {
	db         *pgxpool.Pool
	queue      bus.SequencedPublisher
	staleAfter time.Duration
	batchSize  int
}

func NewDispatcher(db *pgxpool.Pool, queue bus.SequencedPublisher, staleAfter time.Duration, batchSize int) (*Dispatcher, error) {
	if db == nil || queue == nil {
		return nil, errors.New("initialize submission dispatcher: missing dependency")
	}
	if staleAfter <= 0 {
		return nil, errors.New("initialize submission dispatcher: stale interval must be positive")
	}
	if batchSize <= 0 {
		return nil, errors.New("initialize submission dispatcher: batch size must be positive")
	}
	return &Dispatcher{db: db, queue: queue, staleAfter: staleAfter, batchSize: batchSize}, nil
}

func (d *Dispatcher) publish(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
	ctx, span := telemetry.Tracer.Start(ctx, "submission.enqueue",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(attribute.String("submission.id", id.String())))
	defer span.End()
	event, err := proto.EncodeSubmissionCreatedV1(ctx, proto.SubmissionCreatedV1Data{SubmissionID: id.String()})
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "encode failed")
		return err
	}
	seq, err := d.queue.PublishWithSequence(ctx, event.Name, event)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, "enqueue failed")
		return err
	}
	// A deduplicated publish returns the old sequence. It must not give
	// an exhausted delivery authority over a reset execution attempt.
	_, err = tx.Exec(ctx, `
		UPDATE submissions
		SET last_enqueued_at = clock_timestamp(),
		    judge_sequence = $2,
		    judge_dispatch_attempt = CASE WHEN judge_sequence = $2 THEN judge_dispatch_attempt ELSE attempts END
		WHERE id = $1 AND status = 'pending'
	`, id, seq)
	return err
}

// Dispatch immediately enqueues one durable submission and marks it only after the queue accepts it.
func (d *Dispatcher) Dispatch(ctx context.Context, submissionID uuid.UUID) error {
	if d == nil || d.db == nil || d.queue == nil {
		return errors.New("dispatch submission: missing dependency")
	}
	if submissionID == uuid.Nil {
		return errors.New("dispatch submission: missing submission ID")
	}
	return pgx.BeginFunc(ctx, d.db, func(tx pgx.Tx) error {
		var id uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id FROM submissions WHERE id = $1 AND status = 'pending' FOR UPDATE`, submissionID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("lock pending submission: %w", err)
		}
		return d.publish(ctx, tx, id)
	})
}

// DispatchPending recovers pending rows that have never been enqueued or are stale.
// The transaction deliberately spans enqueueing so competing Match replicas skip its rows.
func (d *Dispatcher) DispatchPending(ctx context.Context) (int, error) {
	if d == nil || d.db == nil || d.queue == nil {
		return 0, errors.New("dispatch pending submissions: missing dependency")
	}
	tx, err := d.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("dispatch pending submissions: begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
		SELECT id
		FROM submissions
		WHERE status = 'pending'
		  AND (
			last_enqueued_at IS NULL
			OR last_enqueued_at <= clock_timestamp() - ($1 * interval '1 microsecond')
		  )
		ORDER BY created_at, id
		LIMIT $2
		FOR UPDATE SKIP LOCKED
	`, d.staleAfter.Microseconds(), d.batchSize)
	if err != nil {
		return 0, fmt.Errorf("dispatch pending submissions: select candidates: %w", err)
	}
	ids := make([]uuid.UUID, 0, d.batchSize)
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("dispatch pending submissions: scan candidate: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("dispatch pending submissions: iterate candidates: %w", err)
	}
	rows.Close()

	for _, id := range ids {
		if err := d.publish(ctx, tx, id); err != nil {
			return 0, fmt.Errorf("dispatch pending submissions: enqueue judge job: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("dispatch pending submissions: commit transaction: %w", err)
	}
	return len(ids), nil
}
