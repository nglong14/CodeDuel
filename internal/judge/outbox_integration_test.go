package judge

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/redis/go-redis/v9"

	"github.com/nglong14/CodeDuel/internal/app"
	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/config"
	"github.com/nglong14/CodeDuel/internal/reaper"
	"github.com/nglong14/CodeDuel/internal/submission"
)

// The broker accepts the event and fills the work stream, but the relay cannot
// commit. The submission must still be executed exactly once.
func TestStalledRelayFinalizationIntegration(t *testing.T) {
	for _, tc := range []struct {
		name string
		// spent exhausts the delivery budget before any worker claims the job.
		spent bool
		// expired moves past the broker's deduplication window, so that the full
		// stream rejects the relay's retries.
		expired bool
	}{
		{name: "first delivery runs past the dedup window", expired: true},
		{name: "spent budget with a retry inside the dedup window", spent: true},
		{name: "spent budget past the dedup window", spent: true, expired: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := judgeStoreIntegrationPostgres(t)
			store, err := newPostgresStore(pool)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			broker, stream := isolatedWorkStream(t, bus.JetStreamOptions{WorkAckWait: 500 * time.Millisecond, WorkMaxDeliver: 2}, tc.expired)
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
			recoverFinalization := func() {
				t.Helper()
				if _, err := pool.Exec(ctx, `DROP TRIGGER IF EXISTS reject_delete ON submission_outbox`); err != nil {
					t.Fatal(err)
				}
			}
			relay, err := submission.NewRelay(slog.New(slog.DiscardHandler), pool, broker, 10*time.Millisecond, 32)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := relay.DispatchPending(ctx); err == nil {
				t.Fatal("DispatchPending committed despite the injected failure")
			}
			time.Sleep(400 * time.Millisecond) // past the shortened dedup window

			executions := 0
			service := newTestJudgeService(broker.Worker(), store, executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
				executions++
				return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 2}, nil
			}), func(context.Context, bus.Notification) error { return nil })
			receive := func(wait time.Duration) (bus.Delivery, error) {
				pull, stop := context.WithTimeout(ctx, wait)
				defer stop()
				return broker.Worker().Receive(pull)
			}

			if tc.spent {
				for range 2 {
					if _, err := receive(5 * time.Second); err != nil {
						t.Fatal(err)
					}
				}
				// A pending pull prompts the broker to report exhaustion.
				if _, err := receive(time.Second); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("expected an exhausted budget, got %v", err)
				}
			}
			if tc.spent && !tc.expired {
				// The database recovers, and the relay records its publication
				// before Reaper gets to the advisory.
				recoverFinalization()
				if published, err := relay.DispatchPending(ctx); err != nil || published != 1 {
					t.Fatalf("published %d events: %v", published, err)
				}
			}
			if tc.expired {
				if published, err := relay.DispatchPending(ctx); err != nil || published != 0 {
					t.Fatalf("a full stream accepted %d events: %v", published, err)
				}
			}
			startReaper(t, pool, broker)

			if tc.spent {
				// Reaper starts a new generation and releases the source job.
				deadline := time.Now().Add(10 * time.Second)
				for {
					var generation uuid.UUID
					if err := pool.QueryRow(ctx, `SELECT dispatch_event_id FROM submissions WHERE id = $1`, fixture.submissionID).Scan(&generation); err != nil {
						t.Fatal(err)
					}
					info, err := stream.Info(ctx)
					if err != nil {
						t.Fatal(err)
					}
					if generation != eventID && info.State.Msgs == 0 {
						eventID = generation
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("Reaper did not recover the exhausted job")
					}
					time.Sleep(20 * time.Millisecond)
				}
				// Finalization may still be failing; the broker has the event either way.
				_, _ = relay.DispatchPending(ctx)
			}

			job, err := receive(5 * time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if job.Event.EventID() != eventID.String() {
				t.Fatalf("event ID = %q, want %s", job.Event.EventID(), eventID)
			}
			if err := service.processJob(ctx, job); err != nil {
				t.Fatal(err)
			}

			recoverFinalization()
			time.Sleep(20 * time.Millisecond)
			if published, err := relay.DispatchPending(ctx); err != nil || published != 0 {
				t.Fatalf("published %d events after completion: %v", published, err)
			}
			if extra, err := receive(time.Second); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("expected an empty queue, got event %q, err %v", extra.Event.EventID(), err)
			}
			var status, failure string
			var backlog int
			if err := pool.QueryRow(ctx, `
				SELECT status, failure_kind, (SELECT count(*) FROM submission_outbox) FROM submissions WHERE id = $1
			`, fixture.submissionID).Scan(&status, &failure, &backlog); err != nil {
				t.Fatal(err)
			}
			if executions != 1 || status != "completed" || failure != "wrong_answer" || backlog != 0 {
				t.Fatalf("executions %d, status %q, failure %q, backlog %d", executions, status, failure, backlog)
			}
		})
	}
}

// isolatedWorkStream opens a namespaced broker whose work stream holds one job.
func isolatedWorkStream(t *testing.T, options bus.JetStreamOptions, shortDedup bool) (*bus.JetStream, jetstream.Stream) {
	t.Helper()
	url := os.Getenv("NATS_TEST_URL")
	if url == "" {
		url = nats.DefaultURL
	}
	namespace := "test-" + uuid.NewString()
	broker, err := bus.OpenIsolatedJetStream(t.Context(), url, options, namespace)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		broker.Close()
		defer conn.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		names := js.StreamNames(ctx)
		for name := range names.Name() {
			if strings.HasPrefix(name, namespace) {
				if err := js.DeleteStream(ctx, name); err != nil {
					t.Errorf("delete test stream %s: %v", name, err)
				}
			}
		}
	})
	stream, err := js.Stream(t.Context(), namespace+"_"+bus.Submissions)
	if err != nil {
		t.Fatal(err)
	}
	config := stream.CachedInfo().Config
	config.MaxMsgs = 1
	if shortDedup {
		config.Duplicates = 200 * time.Millisecond
	}
	if _, err := js.UpdateStream(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	return broker, stream
}

// startReaper runs the Reaper role until the test ends.
func startReaper(t *testing.T, pool *pgxpool.Pool, broker *bus.JetStream) {
	t.Helper()
	client := redis.NewClient(&redis.Options{Addr: os.Getenv("REDIS_TEST_ADDR")})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- reaper.Run(ctx, &app.Dependencies{
			Config:   &config.Config{Reaper: config.ReaperConfig{Interval: 50 * time.Millisecond, MaxAttempts: 3, BatchSize: 32}},
			Logger:   slog.New(slog.DiscardHandler),
			Postgres: pool,
			Redis:    client,
			Bus:      broker,
		})
	}()
	t.Cleanup(func() {
		cancel()
		if err := receiveJudgeTest(t, done, "reaper stop"); !errors.Is(err, context.Canceled) {
			t.Errorf("reaper.Run: %v", err)
		}
		_ = client.Close()
	})
}
