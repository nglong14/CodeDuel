package submission

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

func TestImmediateDispatchIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	queue := bus.NewMemory()
	ctx := context.Background()
	matchID := createMatch(t, pool, "active", time.Hour, integrationPlayerOne)
	dispatcher, err := NewDispatcher(pool, queue, time.Minute, DefaultDispatchBatchSize)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}
	service := NewServiceWithDispatcher(pool, dispatcher)

	id, err := service.Accept(ctx, dispatchRequest(matchID))
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}
	assertDispatched(t, queue, id)
	var enqueuedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT last_enqueued_at FROM submissions WHERE id = $1`, id).Scan(&enqueuedAt); err != nil {
		t.Fatalf("query submission: %v", err)
	}
	if enqueuedAt == nil {
		t.Fatal("last_enqueued_at is NULL after successful publish")
	}
}

func TestDispatchRecoveryAfterBrokerFailureIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	queue := bus.NewMemory()
	ctx := context.Background()
	matchID := createMatch(t, pool, "active", time.Hour, integrationPlayerOne)
	failing, err := NewDispatcher(pool, failingJobQueue{}, time.Minute, DefaultDispatchBatchSize)
	if err != nil {
		t.Fatalf("NewDispatcher failing: %v", err)
	}
	service := NewServiceWithDispatcher(pool, failing)

	id, err := service.Accept(ctx, dispatchRequest(matchID))
	if err != nil {
		t.Fatalf("Accept during Broker failure: %v", err)
	}
	var enqueuedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT last_enqueued_at FROM submissions WHERE id = $1`, id).Scan(&enqueuedAt); err != nil {
		t.Fatalf("query durable submission: %v", err)
	}
	if enqueuedAt != nil {
		t.Fatal("last_enqueued_at was set despite failed publish")
	}

	recovered, err := NewDispatcher(pool, queue, time.Minute, DefaultDispatchBatchSize)
	if err != nil {
		t.Fatalf("NewDispatcher recovered: %v", err)
	}
	count, err := recovered.DispatchPending(ctx)
	if err != nil {
		t.Fatalf("DispatchPending: %v", err)
	}
	if count != 1 {
		t.Fatalf("recovered %d jobs", count)
	}
	assertDispatched(t, queue, id)
}

func TestDispatchPendingConcurrentAndDuplicateIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	queue := bus.NewMemory()
	ctx := context.Background()
	matchID := createMatch(t, pool, "active", time.Hour, integrationPlayerOne)
	service := NewService(pool)
	ids := []uuid.UUID{}
	for range 2 {
		id, err := service.Accept(ctx, dispatchRequest(matchID))
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		ids = append(ids, id)
	}
	dispatcher, err := NewDispatcher(pool, queue, time.Hour, DefaultDispatchBatchSize)
	if err != nil {
		t.Fatalf("NewDispatcher: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, dispatchErr := dispatcher.DispatchPending(ctx)
			errs <- dispatchErr
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent DispatchPending: %v", err)
		}
	}
	assertDispatched(t, queue, ids...)
	if _, err := pool.Exec(ctx, `UPDATE submissions SET last_enqueued_at = now() - interval '2 hours' WHERE id = $1`, ids[0]); err != nil {
		t.Fatalf("make dispatch stale: %v", err)
	}
	count, err := dispatcher.DispatchPending(ctx)
	if err != nil {
		t.Fatalf("DispatchPending stale row: %v", err)
	}
	if count != 1 {
		t.Fatalf("stale count = %d", count)
	}
	assertDispatched(t, queue)
}

type failingJobQueue struct{}

func (failingJobQueue) PublishWithSequence(context.Context, string, proto.Event) (uint64, error) {
	return 0, errors.New("broker unavailable")
}

func dispatchRequest(matchID uuid.UUID) Request {
	return Request{
		PlayerID:  integrationPlayerOne,
		MatchID:   matchID,
		RequestID: uuid.New(),
		Language:  "python",
		Code:      "print(1)",
	}
}

func assertDispatched(t *testing.T, queue *bus.Memory, ids ...uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	expected := map[string]bool{}
	for _, id := range ids {
		expected[id.String()] = true
	}
	for range ids {
		job, err := queue.Worker().Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		data, err := proto.DecodeSubmissionCreatedV1(job.Event)
		if err != nil || !expected[data.SubmissionID] || job.Event.EventID() != data.SubmissionID {
			t.Fatalf("unexpected submission %+v (event ID %q): %v", data, job.Event.EventID(), err)
		}
		delete(expected, data.SubmissionID)
		if err := job.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	emptyCtx, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stop()
	if extra, err := queue.Worker().Receive(emptyCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected empty queue, got event %q, err %v", extra.Event.EventID(), err)
	}
}
