package judge

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

func TestProcessJobClaimHandling(t *testing.T) {
	completed := testCompletedSubmission()
	claimed := testClaimedSubmission()
	tests := []struct {
		name         string
		malformed    bool
		claim        claimResult
		wantClaim    int
		wantExecute  int
		wantComplete int
		wantPublish  int
		wantAck      bool
	}{
		{
			name:      "malformed",
			malformed: true,
		}, {
			name:      "missing",
			claim:     claimResult{Kind: claimMissing},
			wantClaim: 1,
			wantAck:   true,
		},
		{
			name:      "live running",
			claim:     claimResult{Kind: claimRunning, LeaseUntil: time.Unix(100, 0)},
			wantClaim: 1,
		},
		{
			name:      "expired",
			claim:     claimResult{Kind: claimExpired},
			wantClaim: 1,
		},
		{
			name:      "superseded generation",
			claim:     claimResult{Kind: claimSuperseded},
			wantClaim: 1,
			wantAck:   true,
		},
		{
			name:        "completed duplicate",
			claim:       claimResult{Kind: claimCompleted, Completed: completed},
			wantClaim:   1,
			wantPublish: 2,
			wantAck:     true,
		},
		{
			name:         "acquired",
			claim:        claimResult{Kind: claimAcquired, Claimed: claimed},
			wantClaim:    1,
			wantExecute:  1,
			wantComplete: 1,
			wantPublish:  2,
			wantAck:      true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			queue := bus.NewMemory()
			store := &fakeSubmissionStore{
				claim: test.claim,
				completion: completionResult{
					Kind:      completionApplied,
					Completed: completed,
				},
			}
			executeCalls := 0
			publishCalls := 0
			service := newTestJudgeService(queue.Worker(), store, executorFunc(func(_ context.Context, request ExecutionRequest) (ExecutionOutcome, error) {
				executeCalls++
				if request.Language != claimed.Language || string(request.Source) != string(claimed.Source) || len(request.Tests) != len(claimed.Tests) {
					t.Fatalf("execution request = %#v", request)
				}
				return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 2}, nil
			}), func(context.Context, bus.Notification) error {
				publishCalls++
				return nil
			})

			job := testDelivery(t, queue, claimed.SubmissionID)
			if test.malformed {
				job.Event.Payload = nil
			}
			if err := service.processJob(t.Context(), job); (err != nil) != test.malformed {
				t.Fatalf("processJob: %v", err)
			}
			switch {
			case test.malformed:
				if retry := readOneJudgeJob(t, queue); retry.Attempt != 2 {
					t.Fatal("malformed job was not immediately retried")
				}
			case test.claim.Kind == claimRunning || test.claim.Kind == claimExpired:
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
				defer cancel()
				if _, err := queue.Worker().Receive(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("premature retry: %v", err)
				}
				queue.Advance(service.recoveryInterval)
				if retry := readOneJudgeJob(t, queue); retry.Attempt != 2 {
					t.Fatal("expected delayed retry")
				}
			default:
				assertSettlement(t, queue, test.wantAck)
			}
			if store.claimCalls != test.wantClaim || executeCalls != test.wantExecute ||
				store.completeCalls != test.wantComplete || publishCalls != test.wantPublish {
				t.Fatalf("calls claim/execute/complete/publish = %d/%d/%d/%d, want %d/%d/%d/%d",
					store.claimCalls, executeCalls, store.completeCalls, publishCalls,
					test.wantClaim, test.wantExecute, test.wantComplete, test.wantPublish)
			}
			if test.wantComplete == 1 {
				want := terminalResult{Verdict: proto.VerdictFail, FailureKind: "wrong_answer", TestsPassed: 2}
				if store.terminal != want {
					t.Fatalf("terminal result = %#v, want %#v", store.terminal, want)
				}
			}
		})
	}
}

func TestProcessJobExecutorErrorDoesNotAck(t *testing.T) {
	queue := bus.NewMemory()
	store := &fakeSubmissionStore{claim: claimResult{Kind: claimAcquired, Claimed: testClaimedSubmission()}}
	service := newTestJudgeService(queue.Worker(), store, executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
		return ExecutionOutcome{}, errors.New("executor unavailable")
	}), func(context.Context, bus.Notification) error {
		t.Fatal("publish called")
		return nil
	})

	err := service.processJob(context.Background(), testDelivery(t, queue, testClaimedSubmission().SubmissionID))
	if err == nil {
		t.Fatal("processJob returned nil error")
	}
	if store.completeCalls != 0 {
		t.Fatalf("complete calls = %d", store.completeCalls)
	}
	assertSettlement(t, queue, false)
}

func TestProcessJobLostCompletionOwnershipDoesNotPublishOrAck(t *testing.T) {
	claimed := testClaimedSubmission()
	queue := bus.NewMemory()
	store := &fakeSubmissionStore{
		claim:      claimResult{Kind: claimAcquired, Claimed: claimed},
		completion: completionResult{Kind: completionLostOwnership},
	}
	service := newTestJudgeService(queue.Worker(), store, executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
		return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 1}, nil
	}), func(context.Context, bus.Notification) error {
		t.Fatal("publish called")
		return nil
	})

	err := service.processJob(context.Background(), testDelivery(t, queue, claimed.SubmissionID))
	if !errors.Is(err, errCompletionOwnershipLost) {
		t.Fatalf("processJob error = %v, want %v", err, errCompletionOwnershipLost)
	}
	assertSettlement(t, queue, false)
}

func TestProcessJobCompletionErrorDoesNotPublishOrAck(t *testing.T) {
	claimed := testClaimedSubmission()
	queue := bus.NewMemory()
	completionErr := errors.New("completion transaction failed")
	store := &fakeSubmissionStore{
		claim:       claimResult{Kind: claimAcquired, Claimed: claimed},
		completeErr: completionErr,
	}
	service := newTestJudgeService(queue.Worker(), store, executorFunc(func(context.Context, ExecutionRequest) (ExecutionOutcome, error) {
		return ExecutionOutcome{Kind: OutcomeWrongAnswer, TestsPassed: 1}, nil
	}), func(context.Context, bus.Notification) error {
		t.Fatal("publish called")
		return nil
	})

	err := service.processJob(context.Background(), testDelivery(t, queue, claimed.SubmissionID))
	if !errors.Is(err, completionErr) {
		t.Fatalf("processJob error = %v, want %v", err, completionErr)
	}
	assertSettlement(t, queue, false)
}

func TestPublishAndFinalizePublishesAllBeforeFinalizing(t *testing.T) {
	queue := bus.NewMemory()
	completed := testCompletedSubmission()
	completed.WinnerID = completed.Players[0]
	var channels []string
	service := newTestJudgeService(queue.Worker(), &fakeSubmissionStore{}, executorFunc(nil), func(_ context.Context, event bus.Notification) error {
		channels = append(channels, event.Recipients[0].String())
		if len(channels) == 1 {
			return errors.New("publish failed")
		}
		return nil
	})

	if err := service.publishAndFinalize(t.Context(), testDelivery(t, queue, completed.SubmissionID), completed); err == nil {
		t.Fatal("publishAndFinalize returned nil error")
	}
	wantChannels := []string{completed.Players[0].String(), completed.Players[1].String()}
	if !equalStrings(channels, wantChannels) {
		t.Fatalf("published channels = %v, want %v", channels, wantChannels)
	}
	assertSettlement(t, queue, false)
}

func publishJob(t *testing.T, queue *bus.Memory, id uuid.UUID) {
	t.Helper()
	event, err := proto.EncodeSubmissionCreatedV1(t.Context(), proto.SubmissionCreatedV1Data{SubmissionID: id.String()})
	if err != nil {
		t.Fatal(err)
	}
	if err := queue.Publish(t.Context(), event.Name, event); err != nil {
		t.Fatal(err)
	}
}

func readOneJudgeJob(t *testing.T, queue *bus.Memory) bus.Delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	delivery, err := queue.Worker().Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return delivery
}

func testDelivery(t *testing.T, queue *bus.Memory, id uuid.UUID) bus.Delivery {
	t.Helper()
	publishJob(t, queue, id)
	return readOneJudgeJob(t, queue)
}

// After expiry, outstanding work precedes a newly published marker.
func assertSettlement(t *testing.T, queue *bus.Memory, acked bool) {
	t.Helper()
	queue.Advance(time.Hour)
	marker := uuid.New()
	next := testDelivery(t, queue, marker)
	if (next.Event.EventID() == marker.String()) != acked {
		t.Fatalf("next event %q (attempt %d), expected prior work acknowledged = %t", next.Event.EventID(), next.Attempt, acked)
	}
	if err := next.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type fakeSubmissionStore struct {
	claim         claimResult
	claimErr      error
	completion    completionResult
	completeErr   error
	claimCalls    int
	completeCalls int
	terminal      terminalResult
}

func (s *fakeSubmissionStore) Claim(context.Context, uuid.UUID, deliveredEvent, uuid.UUID, time.Duration) (claimResult, error) {
	s.claimCalls++
	return s.claim, s.claimErr
}

func (s *fakeSubmissionStore) Complete(_ context.Context, _ claimedSubmission, terminal terminalResult) (completionResult, error) {
	s.completeCalls++
	s.terminal = terminal
	return s.completion, s.completeErr
}

type executorFunc func(context.Context, ExecutionRequest) (ExecutionOutcome, error)

func (f executorFunc) Execute(ctx context.Context, request ExecutionRequest) (ExecutionOutcome, error) {
	return f(ctx, request)
}

func (f executorFunc) Close() error { return nil }

func newTestJudgeService(
	queue bus.Receiver,
	store submissionStore,
	executor Executor,
	publish func(context.Context, bus.Notification) error,
) *judgeService {
	return &judgeService{
		logger:           slog.New(slog.DiscardHandler),
		queue:            queue,
		store:            store,
		executor:         executor,
		publish:          publish,
		consumer:         "test-consumer",
		lease:            time.Minute,
		recoveryInterval: time.Second,
		limits:           testLimits(),
	}
}

func testClaimedSubmission() claimedSubmission {
	completed := testCompletedSubmission()
	return claimedSubmission{
		SubmissionID: completed.SubmissionID,
		MatchID:      completed.MatchID,
		PlayerID:     completed.PlayerID,
		ProblemID:    uuid.MustParse("55555555-5555-5555-5555-555555555555"),
		RequestID:    completed.RequestID,
		Language:     LanguagePython,
		Source:       []byte("print('ok')"),
		Tests: []TestCase{
			{Expected: []byte("one")},
			{Expected: []byte("two")},
			{Expected: []byte("three")},
		},
		Players:      completed.Players,
		AttemptToken: uuid.MustParse("66666666-6666-6666-6666-666666666666"),
	}
}

func equalStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
