package bus_test

import (
	"context"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/infrastructure"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/submission"
)

func TestFullWorkStreamLeavesEventsInOutbox(t *testing.T) {
	broker, natsURL := bus.JetStreamIntegration(t, bus.JetStreamOptions{})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	conn, err := nats.Connect(natsURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	js, err := jetstream.New(conn)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.Stream(ctx, broker.StreamName(bus.Submissions))
	if err != nil {
		t.Fatal(err)
	}
	config := stream.CachedInfo().Config
	config.MaxMsgs = 1
	if _, err := js.UpdateStream(ctx, config); err != nil {
		t.Fatal(err)
	}

	pool, first, second := twoAcceptedSubmissions(t)
	relay, err := submission.NewRelay(slog.New(slog.DiscardHandler), pool, broker, 10*time.Millisecond, 32)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := func(wantPublished, wantBacklog int) {
		t.Helper()
		time.Sleep(20 * time.Millisecond) // past the retry interval
		published, err := relay.DispatchPending(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var backlog int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM submission_outbox`).Scan(&backlog); err != nil {
			t.Fatal(err)
		}
		if published != wantPublished || backlog != wantBacklog {
			t.Fatalf("published %d with backlog %d, want %d and %d", published, backlog, wantPublished, wantBacklog)
		}
	}
	consume := func(want uuid.UUID) {
		t.Helper()
		job, err := broker.Worker().Receive(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if data, err := proto.DecodeSubmissionCreatedV1(job.Event); err != nil || data.SubmissionID != want.String() {
			t.Fatalf("received %+v, want %s: %v", data, want, err)
		}
		if err := job.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}

	dispatch(1, 1)
	dispatch(0, 1) // still full: the queued job is kept and the new one waits
	consume(first)
	dispatch(1, 0)
	consume(second)
}

func twoAcceptedSubmissions(t *testing.T) (*pgxpool.Pool, uuid.UUID, uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	baseDSN := os.Getenv("POSTGRES_TEST_DSN")
	if baseDSN == "" {
		baseDSN = "postgres://codeduel:codeduel@localhost:5433/postgres?sslmode=disable"
	}
	admin, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	database := "codeduel_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+database); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+database+" WITH (FORCE)")
	})
	testURL, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatal(err)
	}
	testURL.Path = "/" + database
	if err := infrastructure.MigrateUp(ctx, testURL.String()); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, testURL.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	player, matchID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO users (id, email, display_name) VALUES ($1, 'outbox@bus.test', 'outbox')`, player); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO matches (id, problem_id, status, deadline)
		SELECT $1, id, 'active', now() + interval '1 hour' FROM problems LIMIT 1
	`, matchID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO match_players (match_id, user_id, slot) VALUES ($1, $2, 1)`, matchID, player); err != nil {
		t.Fatal(err)
	}
	service := submission.NewService(pool)
	var ids [2]uuid.UUID
	for i := range ids {
		ids[i], err = service.Accept(ctx, submission.Request{
			PlayerID: player, MatchID: matchID, RequestID: uuid.New(), Language: "python", Code: "print(1)",
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return pool, ids[0], ids[1]
}
