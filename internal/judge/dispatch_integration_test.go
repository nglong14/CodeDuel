package judge

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/submission"
)

func TestClaimDispatchGenerationIntegration(t *testing.T) {
	pool := judgeStoreIntegrationPostgres(t)
	store, err := newPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	fixture := judgeStoreIntegrationFixtureForTest(t, pool, "active")
	claim := func(eventID uuid.UUID, want claimKind) {
		t.Helper()
		got, err := store.Claim(ctx, fixture.submissionID, deliveredEvent{ID: eventID.String(), Sequence: 7}, uuid.New(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if got.Kind != want {
			t.Fatalf("claim kind = %d, want %d", got.Kind, want)
		}
	}
	current := uuid.New()
	enqueueForTest(t, pool, fixture.submissionID, current)
	claim(uuid.New(), claimSuperseded)
	claim(fixture.submissionID, claimSuperseded) // published before the migration
	// The delivery itself records a publication the relay has not committed.
	claim(current, claimAcquired)
	assertRecorded(t, pool, fixture.submissionID, 7, 0)
	claim(current, claimRunning)

	if _, err := pool.Exec(ctx, `UPDATE submissions SET status = 'pending', attempt_token = NULL, lease_until = NULL WHERE id = $1`, fixture.submissionID); err != nil {
		t.Fatal(err)
	}
	next := uuid.New()
	enqueueForTest(t, pool, fixture.submissionID, next)
	claim(current, claimSuperseded)
	claim(next, claimAcquired)
	assertRecorded(t, pool, fixture.submissionID, 7, 1)
}

func assertRecorded(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, wantSequence int64, wantAttempt int) {
	t.Helper()
	var sequence int64
	var attempt int
	if err := pool.QueryRow(t.Context(), `SELECT judge_sequence, judge_dispatch_attempt FROM submissions WHERE id = $1`, id).Scan(&sequence, &attempt); err != nil {
		t.Fatal(err)
	}
	if sequence != wantSequence || attempt != wantAttempt {
		t.Fatalf("recorded sequence %d at attempt %d, want %d at %d", sequence, attempt, wantSequence, wantAttempt)
	}
}

// The broker accepts the event, the relay fails to commit, and the retry lands
// after the broker has forgotten the event ID.
func TestRepublishBeyondDedupWindowExecutesOnceIntegration(t *testing.T) {
	pool := judgeStoreIntegrationPostgres(t)
	store, err := newPostgresStore(pool)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	fixture := judgeStoreIntegrationFixtureForTest(t, pool, "active")
	eventID := uuid.New()
	enqueueForTest(t, pool, fixture.submissionID, eventID)
	if _, err := pool.Exec(ctx, `
		CREATE FUNCTION reject_delete() RETURNS trigger LANGUAGE plpgsql
		AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$;
		CREATE TRIGGER reject_delete BEFORE DELETE ON submission_outbox
		FOR EACH ROW EXECUTE FUNCTION reject_delete();
	`); err != nil {
		t.Fatal(err)
	}
	queue := bus.NewMemory()
	relay, err := submission.NewRelay(slog.New(slog.DiscardHandler), pool, queue, time.Second, 32)
	if err != nil {
		t.Fatal(err)
	}
	// The second failed attempt stores another copy of the same event.
	for range 2 {
		queue.Advance(11 * time.Minute)
		if _, err := relay.DispatchPending(ctx); err == nil {
			t.Fatal("DispatchPending committed despite the injected failure")
		}
	}
	if _, err := pool.Exec(ctx, `DROP TRIGGER reject_delete ON submission_outbox`); err != nil {
		t.Fatal(err)
	}
	if published, err := relay.DispatchPending(ctx); err != nil || published != 1 {
		t.Fatalf("republished %d events: %v", published, err)
	}

	executions := 0
	service := newTestJudgeService(queue.Worker(), store, executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
		executions++
		return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 2}, nil
	}), func(context.Context, bus.Notification) error { return nil })
	for _, job := range []bus.Delivery{readOneJudgeJob(t, queue), readOneJudgeJob(t, queue)} {
		if job.Event.EventID() != eventID.String() {
			t.Fatalf("event ID = %q, want %s", job.Event.EventID(), eventID)
		}
		if err := service.processJob(ctx, job); err != nil {
			t.Fatal(err)
		}
	}
	if executions != 1 {
		t.Fatalf("executions = %d, want 1", executions)
	}
	assertSettlement(t, queue, true)
}

func enqueueForTest(t *testing.T, pool *pgxpool.Pool, submissionID, eventID uuid.UUID) {
	t.Helper()
	if err := pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
		return submission.Enqueue(t.Context(), tx, submissionID, eventID)
	}); err != nil {
		t.Fatal(err)
	}
}
