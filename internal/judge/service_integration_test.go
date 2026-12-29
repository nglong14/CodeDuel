package judge

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

func TestJudgeServiceIntegration(t *testing.T) {
	pool := judgeStoreIntegrationPostgres(t)

	store, err := newPostgresStore(pool)
	if err != nil {
		t.Fatalf("newPostgresStore: %v", err)
	}
	ctx := context.Background()

	t.Run("pass persists winner publishes and reconstructs duplicate", func(t *testing.T) {
		fixture := judgeStoreIntegrationFixtureForTest(t, pool, "active")
		queue := bus.NewMemory()
		publishJob(t, queue, fixture.submissionID)

		var mu sync.Mutex
		var published []bus.Notification
		executeCalls := 0
		service, err := newJudgeService(
			slog.New(slog.DiscardHandler),
			queue.Worker(),
			store,
			executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
				executeCalls++
				return ExecutionOutcome{Kind: OutcomePass, TestsPassed: 3}, nil
			}),
			func(_ context.Context, event bus.Notification) error {
				mu.Lock()
				defer mu.Unlock()
				published = append(published, event)
				return nil
			},
			"integration-consumer",
			time.Minute, time.Second,
			testLimits(),
		)
		if err != nil {
			t.Fatalf("newJudgeService: %v", err)
		}

		job := readOneJudgeJob(t, queue)
		if err := service.processJob(ctx, job); err != nil {
			t.Fatalf("processJob: %v", err)
		}
		if executeCalls != 1 || len(published) != 2 {
			t.Fatalf("execute calls = %d, published events = %d", executeCalls, len(published))
		}
		for index, event := range published {
			data := decodeResultEvent(t, notificationPayload(t, event))
			if event.Recipients[0] != fixture.players[index] || data.Verdict != proto.VerdictPass ||
				data.WinnerID != fixture.players[0].String() || data.TotalTests != 3 ||
				data.RequestID != fixture.requestID.String() {
				t.Fatalf("published event %d = recipient %s, data %#v", index, event.Recipients[0], data)
			}
		}
		assertCompletedJudgeState(t, pool, fixture.submissionID, fixture.matchID, "pass", fixture.players[0])
		assertSettlement(t, queue, true)

		firstPayloads := [][]byte{bytes.Clone(notificationPayload(t, published[0])), bytes.Clone(notificationPayload(t, published[1]))}
		publishJob(t, queue, fixture.submissionID)
		duplicate := readOneJudgeJob(t, queue)
		if err := service.processJob(ctx, duplicate); err != nil {
			t.Fatalf("process completed duplicate: %v", err)
		}
		if executeCalls != 1 || len(published) != 4 {
			t.Fatalf("after duplicate, execute calls = %d, published events = %d", executeCalls, len(published))
		}
		if !bytes.Equal(firstPayloads[0], notificationPayload(t, published[2])) || !bytes.Equal(firstPayloads[1], notificationPayload(t, published[3])) {
			t.Fatal("completed duplicate did not reconstruct identical result payloads")
		}
		assertSettlement(t, queue, true)
	})

	t.Run("wrong answer persists and publishes to both players", func(t *testing.T) {
		fixture := judgeStoreIntegrationFixtureForTest(t, pool, "active")
		queue := bus.NewMemory()
		publishJob(t, queue, fixture.submissionID)

		var published []bus.Notification
		service, err := newJudgeService(
			slog.New(slog.DiscardHandler),
			queue.Worker(),
			store,
			executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
				return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 1}, nil
			}),
			func(_ context.Context, event bus.Notification) error {
				published = append(published, event)
				return nil
			},
			"integration-consumer",
			time.Minute, time.Second,
			testLimits(),
		)
		if err != nil {
			t.Fatalf("newJudgeService: %v", err)
		}
		if err := service.processJob(ctx, readOneJudgeJob(t, queue)); err != nil {
			t.Fatalf("processJob: %v", err)
		}
		if len(published) != 2 || published[0].Recipients[0] != fixture.players[0] || published[1].Recipients[0] != fixture.players[1] {
			t.Fatalf("published events = %#v", published)
		}
		data := decodeResultEvent(t, notificationPayload(t, published[0]))
		if data.Verdict != proto.VerdictFail || data.TestsPassed != 1 || data.WinnerID != "" || data.Outcome != "" ||
			data.RequestID != fixture.requestID.String() {
			t.Fatalf("wrong-answer result = %#v", data)
		}
		assertCompletedJudgeState(t, pool, fixture.submissionID, fixture.matchID, "fail", uuid.Nil)
		assertSettlement(t, queue, true)
	})

	t.Run("concurrent duplicate entries execute and complete once", func(t *testing.T) {
		fixture := judgeStoreIntegrationFixtureForTest(t, pool, "active")
		queue := bus.NewMemory()
		firstJob := testDelivery(t, queue, fixture.submissionID)
		queue.Advance(3 * time.Minute)
		secondJob := readOneJudgeJob(t, queue)
		if secondJob.Attempt != 2 {
			t.Fatalf("delivery attempt = %d", secondJob.Attempt)
		}
		var executeCalls atomic.Int32
		executorStarted := make(chan struct{})
		releaseExecutor := make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() { close(releaseExecutor) })
		}
		defer release()
		executor := executorFunc(func(executeCtx context.Context, _ ExecutionRequest) (ExecutionOutcome, error) {
			if executeCalls.Add(1) == 1 {
				close(executorStarted)
				select {
				case <-releaseExecutor:
				case <-executeCtx.Done():
					return ExecutionOutcome{}, executeCtx.Err()
				}
			}
			return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 1}, nil
		})

		var publishMu sync.Mutex
		var publishedChannels []string
		var publishedPayloads [][]byte
		publish := func(_ context.Context, event bus.Notification) error {
			publishMu.Lock()
			defer publishMu.Unlock()
			publishedChannels = append(publishedChannels, event.Recipients[0].String())
			payload, err := event.ClientPayload()
			if err != nil {
				return err
			}
			publishedPayloads = append(publishedPayloads, payload)
			return nil
		}
		newService := func(consumer string) *judgeService {
			service, err := newJudgeService(
				slog.New(slog.DiscardHandler), queue.Worker(), store, executor, publish,
				consumer, time.Minute, time.Second, testLimits(),
			)
			if err != nil {
				t.Fatalf("newJudgeService %q: %v", consumer, err)
			}
			return service
		}
		firstService := newService("duplicate-consumer-one")
		secondService := newService("duplicate-consumer-two")

		firstDone := make(chan error, 1)
		go func() {
			firstDone <- firstService.processJob(ctx, firstJob)
		}()
		select {
		case <-executorStarted:
		case err := <-firstDone:
			t.Fatalf("first processJob finished before executor blocked: %v", err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for first executor")
		}

		secondDone := make(chan error, 1)
		go func() {
			secondDone <- secondService.processJob(ctx, secondJob)
		}()
		secondErr := receiveJudgeTest(t, secondDone, "duplicate job completion")
		release()
		firstErr := receiveJudgeTest(t, firstDone, "original job completion")
		if firstErr != nil || secondErr != nil {
			t.Fatalf("processJob errors = first %v, second %v", firstErr, secondErr)
		}
		if calls := executeCalls.Load(); calls != 1 {
			t.Fatalf("executor calls = %d, want 1", calls)
		}

		publishMu.Lock()
		channels := append([]string(nil), publishedChannels...)
		payloads := append([][]byte(nil), publishedPayloads...)
		publishMu.Unlock()
		if len(channels) != 2 || channels[0] != fixture.players[0].String() || channels[1] != fixture.players[1].String() || len(payloads) != 2 {
			t.Fatalf("published channels/payloads = %v/%d", channels, len(payloads))
		}
		data := decodeResultEvent(t, payloads[0])
		if data.SubmissionID != fixture.submissionID.String() || data.Verdict != proto.VerdictFail ||
			data.TestsPassed != 1 || data.TotalTests != len(judgeStoreIntegrationTests()) ||
			data.RequestID != fixture.requestID.String() {
			t.Fatalf("terminal result event = %#v", data)
		}

		var attempts, testsPassed int
		var failureKind string
		if err := pool.QueryRow(ctx, `
			SELECT attempts, tests_passed, failure_kind
			FROM submissions
			WHERE id = $1
		`, fixture.submissionID).Scan(&attempts, &testsPassed, &failureKind); err != nil {
			t.Fatalf("query duplicate submission result: %v", err)
		}
		if attempts != 1 || testsPassed != 1 || failureKind != "wrong_answer" {
			t.Fatalf("attempts/tests/failure = %d/%d/%q", attempts, testsPassed, failureKind)
		}
		assertCompletedJudgeState(t, pool, fixture.submissionID, fixture.matchID, "fail", uuid.Nil)
		assertSettlement(t, queue, true)
	})

	t.Run("publication failure leaves completed entry pending", func(t *testing.T) {
		fixture := judgeStoreIntegrationFixtureForTest(t, pool, "active")
		queue := bus.NewMemory()
		publishJob(t, queue, fixture.submissionID)
		executeCalls := 0
		publishCalls := 0
		publishErr := errors.New("result publication unavailable")
		service, err := newJudgeService(
			slog.New(slog.DiscardHandler),
			queue.Worker(),
			store,
			executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
				executeCalls++
				return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 2}, nil
			}),
			func(context.Context, bus.Notification) error {
				publishCalls++
				return publishErr
			},
			"publication-failure-consumer",
			time.Minute, time.Second,
			testLimits(),
		)
		if err != nil {
			t.Fatalf("newJudgeService: %v", err)
		}
		job := readOneJudgeJob(t, queue)
		if err := service.processJob(ctx, job); !errors.Is(err, publishErr) {
			t.Fatalf("processJob error = %v, want publication failure", err)
		}
		if executeCalls != 1 || publishCalls != 2 {
			t.Fatalf("execute/publish calls = %d/%d, want 1/2", executeCalls, publishCalls)
		}

		queue.Advance(3 * time.Minute)
		retry := readOneJudgeJob(t, queue)
		if retry.Attempt != 2 {
			t.Fatalf("attempt = %d", retry.Attempt)
		}
		service.publish = func(context.Context, bus.Notification) error { publishCalls++; return nil }
		if err := service.processJob(ctx, retry); err != nil {
			t.Fatal(err)
		}
		if executeCalls != 1 || publishCalls != 4 {
			t.Fatalf("execute/publish calls = %d/%d", executeCalls, publishCalls)
		}
		assertSettlement(t, queue, true)
		var attempts, testsPassed int
		var failureKind string
		if err := pool.QueryRow(ctx, `
			SELECT attempts, tests_passed, failure_kind
			FROM submissions
			WHERE id = $1
		`, fixture.submissionID).Scan(&attempts, &testsPassed, &failureKind); err != nil {
			t.Fatalf("query publication-failure submission result: %v", err)
		}
		if attempts != 1 || testsPassed != 2 || failureKind != "wrong_answer" {
			t.Fatalf("attempts/tests/failure = %d/%d/%q", attempts, testsPassed, failureKind)
		}
		assertCompletedJudgeState(t, pool, fixture.submissionID, fixture.matchID, "fail", uuid.Nil)
	})
}

func assertCompletedJudgeState(
	t *testing.T,
	pool *pgxpool.Pool,
	submissionID, matchID uuid.UUID,
	verdict string,
	winnerID uuid.UUID,
) {
	t.Helper()
	var submissionStatus, storedVerdict, matchStatus string
	var storedWinner uuid.NullUUID
	if err := pool.QueryRow(context.Background(), `
		SELECT s.status, s.result, m.status, m.winner_id
		FROM submissions s
		JOIN matches m ON m.id = s.match_id
		WHERE s.id = $1 AND m.id = $2
	`, submissionID, matchID).Scan(&submissionStatus, &storedVerdict, &matchStatus, &storedWinner); err != nil {
		t.Fatalf("query completed Judge state: %v", err)
	}
	if submissionStatus != "completed" || storedVerdict != verdict {
		t.Fatalf("submission state = %q/%q", submissionStatus, storedVerdict)
	}
	if winnerID == uuid.Nil {
		if matchStatus != "active" || storedWinner.Valid {
			t.Fatalf("non-winning match state = %q/%v", matchStatus, storedWinner)
		}
	} else if matchStatus != "finished" || !storedWinner.Valid || storedWinner.UUID != winnerID {
		t.Fatalf("winning match state = %q/%v, want winner %s", matchStatus, storedWinner, winnerID)
	}
}
