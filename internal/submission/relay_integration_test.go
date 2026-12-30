package submission

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

func TestAcceptEnqueuesAtomicallyIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	ctx := t.Context()
	matchID := createMatch(t, pool, "active", time.Hour, integrationPlayerOne)
	service := NewService(pool)
	request := dispatchRequest(matchID)

	injectFailure(t, pool, "BEFORE INSERT")
	if _, err := service.Accept(ctx, request); err == nil {
		t.Fatal("Accept succeeded without queuing its event")
	}
	assertCount(t, pool, "submissions", 0)
	removeFailure(t, pool)

	id, err := service.Accept(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	var eventID, generation uuid.UUID
	var event proto.Event
	if err := pool.QueryRow(ctx, `
		SELECT o.event_id, s.dispatch_event_id, o.event
		FROM submission_outbox o JOIN submissions s ON s.id = o.submission_id
		WHERE o.submission_id = $1
	`, id).Scan(&eventID, &generation, &event); err != nil {
		t.Fatal(err)
	}
	data, err := proto.DecodeSubmissionCreatedV1(event)
	if err != nil {
		t.Fatal(err)
	}
	if eventID != id || generation != id || event.EventID() != id.String() || data.SubmissionID != id.String() {
		t.Fatalf("submission %s queued event %s, generation %s, payload %+v", id, eventID, generation, data)
	}

	// A retry neither requeues a waiting event nor one already published.
	queue := bus.NewMemory()
	relay := newTestRelay(t, pool, queue)
	for _, waiting := range []int{1, 0} {
		if retried, err := service.Accept(ctx, request); err != nil || retried != id {
			t.Fatalf("retry = %s, %v", retried, err)
		}
		assertCount(t, pool, "submission_outbox", waiting)
		if _, err := relay.DispatchPending(ctx); err != nil {
			t.Fatal(err)
		}
	}
	assertQueued(t, queue, id)
}

func TestRelayBrokerRecoveryIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	ctx := t.Context()
	id := acceptForRelay(t, pool)

	broken := newTestRelay(t, pool, publisherFunc(func(context.Context, string, proto.Event) (uint64, bool, error) {
		return 0, false, errors.New("broker unavailable")
	}))
	if published, err := broken.DispatchPending(ctx); err != nil || published != 0 {
		t.Fatalf("published %d events: %v", published, err)
	}
	var deferred, unmarked bool
	if err := pool.QueryRow(ctx, `
		SELECT o.next_attempt_at > clock_timestamp(), s.last_enqueued_at IS NULL AND s.judge_sequence IS NULL
		FROM submission_outbox o JOIN submissions s ON s.id = o.submission_id
		WHERE o.submission_id = $1
	`, id).Scan(&deferred, &unmarked); err != nil {
		t.Fatal(err)
	}
	if !deferred || !unmarked {
		t.Fatalf("after a failed publish: deferred %t, unmarked %t", deferred, unmarked)
	}

	queue := bus.NewMemory()
	relay := newTestRelay(t, pool, queue)
	if published, err := relay.DispatchPending(ctx); err != nil || published != 0 {
		t.Fatalf("published %d events before they were due: %v", published, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE submission_outbox SET next_attempt_at = clock_timestamp()`); err != nil {
		t.Fatal(err)
	}
	if published, err := relay.DispatchPending(ctx); err != nil || published != 1 {
		t.Fatalf("published %d events: %v", published, err)
	}
	assertPublicationRecorded(t, pool, id)
	assertQueued(t, queue, id)
}

func TestRelayCommitFailureAfterPublishIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	ctx := t.Context()
	id := acceptForRelay(t, pool)
	queue := bus.NewMemory()
	relay := newTestRelay(t, pool, queue)

	injectFailure(t, pool, "BEFORE DELETE")
	if published, err := relay.DispatchPending(ctx); err == nil || published != 0 {
		t.Fatalf("published %d events: %v", published, err)
	}
	var unmarked bool
	if err := pool.QueryRow(ctx, `SELECT last_enqueued_at IS NULL AND judge_sequence IS NULL FROM submissions WHERE id = $1`, id).Scan(&unmarked); err != nil {
		t.Fatal(err)
	}
	if !unmarked {
		t.Fatal("publication was recorded without removing the outbox row")
	}
	assertCount(t, pool, "submission_outbox", 1)
	removeFailure(t, pool)

	// The retry carries the same event ID, so the broker keeps one copy. Its
	// deliveries may already be spent, so no sequence is recorded for Reaper.
	if published, err := relay.DispatchPending(ctx); err != nil || published != 1 {
		t.Fatalf("published %d events: %v", published, err)
	}
	var unproven bool
	if err := pool.QueryRow(ctx, `
		SELECT last_enqueued_at IS NOT NULL AND judge_sequence IS NULL AND judge_dispatch_attempt IS NULL
		FROM submissions WHERE id = $1
	`, id).Scan(&unproven); err != nil {
		t.Fatal(err)
	}
	if !unproven {
		t.Fatal("a deduplicated publish was recorded as a new delivery budget")
	}
	assertCount(t, pool, "submission_outbox", 0)
	assertQueued(t, queue, id)
}

func TestRelayConcurrencyIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	ctx := t.Context()
	matchID := createMatch(t, pool, "active", time.Hour, integrationPlayerOne)
	service := NewService(pool)
	want := map[string]int{}
	for range 6 {
		id, err := service.Accept(ctx, dispatchRequest(matchID))
		if err != nil {
			t.Fatal(err)
		}
		want[id.String()] = 1
	}
	var mu sync.Mutex
	got := map[string]int{}
	queue := publisherFunc(func(_ context.Context, _ string, event proto.Event) (uint64, bool, error) {
		mu.Lock()
		got[event.EventID()]++
		sequence := len(got)
		mu.Unlock()
		time.Sleep(20 * time.Millisecond) // keep the row locked while the other relay looks
		return uint64(sequence), false, nil
	})

	var wg sync.WaitGroup
	for range 2 {
		relay := newTestRelay(t, pool, queue)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := relay.DispatchPending(ctx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(got) != len(want) {
		t.Fatalf("published %d events, want %d", len(got), len(want))
	}
	for id, count := range got {
		if count != want[id] {
			t.Fatalf("event %s published %d times", id, count)
		}
	}
	assertCount(t, pool, "submission_outbox", 0)
}

func TestRelayDropsFinishedSubmissionsIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	ctx := t.Context()
	id := acceptForRelay(t, pool)
	if _, err := pool.Exec(ctx, `
		UPDATE submissions SET status = 'completed', result = 'fail', failure_kind = 'wrong_answer', finished_at = clock_timestamp()
		WHERE id = $1
	`, id); err != nil {
		t.Fatal(err)
	}
	queue := bus.NewMemory()
	if published, err := newTestRelay(t, pool, queue).DispatchPending(ctx); err != nil || published != 0 {
		t.Fatalf("published %d events: %v", published, err)
	}
	assertCount(t, pool, "submission_outbox", 0)
	assertQueued(t, queue)
}

func TestObserveBacklogIntegration(t *testing.T) {
	pool := integrationPostgres(t)
	ctx := t.Context()
	reader := metricReader()
	registration, err := ObserveBacklog(pool)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = registration.Unregister() }()

	acceptForRelay(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE submission_outbox SET created_at = clock_timestamp() - interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	var collected metricdata.ResourceMetrics
	if err := reader.Collect(ctx, &collected); err != nil {
		t.Fatal(err)
	}
	values := map[string]float64{}
	for _, scope := range collected.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				values[m.Name] = float64(data.DataPoints[0].Value)
			case metricdata.Gauge[float64]:
				values[m.Name] = data.DataPoints[0].Value
			}
		}
	}
	if values["codeduel_submission_outbox_backlog"] != 1 || values["codeduel_submission_outbox_oldest_age"] < 60 {
		t.Fatalf("outbox metrics = %v", values)
	}
}

// The global instruments bind to the first meter provider only.
var metricReader = sync.OnceValue(func() *sdkmetric.ManualReader {
	reader := sdkmetric.NewManualReader()
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)))
	return reader
})

type publisherFunc func(context.Context, string, proto.Event) (uint64, bool, error)

func (f publisherFunc) PublishWithSequence(ctx context.Context, subject string, event proto.Event) (uint64, bool, error) {
	return f(ctx, subject, event)
}

func newTestRelay(t *testing.T, pool *pgxpool.Pool, queue bus.SequencedPublisher) *Relay {
	t.Helper()
	relay, err := NewRelay(slog.New(slog.DiscardHandler), pool, queue, time.Hour, DefaultDispatchBatchSize)
	if err != nil {
		t.Fatal(err)
	}
	return relay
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

func acceptForRelay(t *testing.T, pool *pgxpool.Pool) uuid.UUID {
	t.Helper()
	matchID := createMatch(t, pool, "active", time.Hour, integrationPlayerOne)
	id, err := NewService(pool).Accept(t.Context(), dispatchRequest(matchID))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// injectFailure makes the given outbox write fail until removeFailure.
func injectFailure(t *testing.T, pool *pgxpool.Pool, timing string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
		CREATE FUNCTION reject_outbox_write() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$;
		CREATE TRIGGER reject_outbox_write `+timing+` ON submission_outbox
		FOR EACH ROW EXECUTE FUNCTION reject_outbox_write();
	`); err != nil {
		t.Fatal(err)
	}
}

func removeFailure(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `DROP FUNCTION reject_outbox_write() CASCADE`); err != nil {
		t.Fatal(err)
	}
}

func assertCount(t *testing.T, pool *pgxpool.Pool, table string, want int) {
	t.Helper()
	var count int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM `+table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("%s holds %d rows, want %d", table, count, want)
	}
}

func assertPublicationRecorded(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	var sequence int64
	var attempt int
	var enqueued bool
	if err := pool.QueryRow(t.Context(), `
		SELECT judge_sequence, judge_dispatch_attempt, last_enqueued_at IS NOT NULL FROM submissions WHERE id = $1
	`, id).Scan(&sequence, &attempt, &enqueued); err != nil {
		t.Fatal(err)
	}
	if sequence != 1 || attempt != 0 || !enqueued {
		t.Fatalf("publication = sequence %d, attempt %d, enqueued %t", sequence, attempt, enqueued)
	}
	assertCount(t, pool, "submission_outbox", 0)
}

// assertQueued drains the work queue and expects exactly these submissions.
func assertQueued(t *testing.T, queue *bus.Memory, ids ...uuid.UUID) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for _, id := range ids {
		job, err := queue.Worker().Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		data, err := proto.DecodeSubmissionCreatedV1(job.Event)
		if err != nil || data.SubmissionID != id.String() || job.Event.EventID() != id.String() {
			t.Fatalf("queued %+v (event ID %q): %v", data, job.Event.EventID(), err)
		}
		if err := job.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}
	empty, stop := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stop()
	if extra, err := queue.Worker().Receive(empty); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected empty queue, got event %q, err %v", extra.Event.EventID(), err)
	}
}
