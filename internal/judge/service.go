package judge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

const judgeRetryInterval = 500 * time.Millisecond

var errCompletionOwnershipLost = errors.New("submission completion ownership lost")

type judgeService struct {
	logger           *slog.Logger
	queue            bus.Receiver
	store            submissionStore
	executor         Executor
	publish          bus.PublishNotification
	consumer         string
	lease            time.Duration
	limits           Limits
	retryInterval    time.Duration
	recoveryInterval time.Duration
}

func newJudgeService(
	logger *slog.Logger,
	queue bus.Receiver,
	store submissionStore,
	executor Executor,
	publish bus.PublishNotification,
	consumer string,
	lease, recoveryInterval time.Duration,
	limits Limits,
) (*judgeService, error) {
	if logger == nil || queue == nil || store == nil || executor == nil || publish == nil || consumer == "" || lease <= 0 || recoveryInterval <= 0 {
		return nil, errors.New("initialize judge service: missing dependency")
	}
	if err := limits.Validate(); err != nil {
		return nil, fmt.Errorf("initialize judge service limits: %w", err)
	}
	return &judgeService{
		logger:           logger,
		queue:            queue,
		store:            store,
		executor:         executor,
		publish:          publish,
		consumer:         consumer,
		lease:            lease,
		recoveryInterval: recoveryInterval,
		limits:           limits,
		retryInterval:    judgeRetryInterval,
	}, nil
}

func (s *judgeService) run(readCtx, workCtx context.Context) error {
	for {
		if err := readCtx.Err(); err != nil {
			return err
		}
		job, err := s.queue.Receive(readCtx)
		if err != nil {
			if readCtx.Err() != nil {
				return readCtx.Err()
			}
			s.logger.Error("read judge jobs failed", "consumer", s.consumer, "err", err)
			if err := waitJudgeRetry(readCtx, s.retryInterval); err != nil {
				return err
			}
			continue
		}
		if err := s.processJob(workCtx, job); err != nil {
			s.logger.Error("process judge job failed",
				"consumer", s.consumer,
				"event_id", job.Event.EventID(),
				"delivery_attempt", job.Attempt,
				"err", err,
			)
		}
	}
}

func (s *judgeService) processJob(ctx context.Context, job bus.Delivery) (resultErr error) {
	data, err := proto.DecodeSubmissionCreatedV1(job.Event)
	if err != nil {
		// NAK preserves max-delivery advisories, unlike Term.
		return errors.Join(fmt.Errorf("decode judge job: %w", err), job.Retry(ctx))
	}
	id := uuid.MustParse(data.SubmissionID) // Validated by the v1 decoder.
	ctx, span := telemetry.Tracer.Start(job.Context(ctx), "judge.process",
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(attribute.String("submission.id", id.String())))
	defer func() {
		if resultErr != nil {
			span.SetStatus(codes.Error, "judge job failed")
		}
		span.End()
	}()

	attemptToken := uuid.New()
	claim, err := s.store.Claim(ctx, id, deliveredEvent{ID: job.Event.EventID(), Sequence: job.Sequence}, attemptToken, s.lease)
	if err != nil {
		return fmt.Errorf("claim submission %s: %w", id, err)
	}
	switch claim.Kind {
	case claimMissing:
		s.logger.Warn("discard judge job for missing submission", "delivery_attempt", job.Attempt, "submission_id", id)
		return job.Ack(ctx)
	case claimSuperseded:
		s.logger.Info("discard superseded judge delivery",
			"delivery_attempt", job.Attempt, "submission_id", id, "event_id", job.Event.EventID())
		return job.Ack(ctx)
	case claimRunning:
		s.logger.Info("defer judge delivery owned by live attempt",
			"delivery_attempt", job.Attempt,
			"submission_id", id,
			"lease_until", claim.LeaseUntil,
		)
		// This may be the only copy. Give Reaper a tick after the lease
		// expires instead of consuming the retry budget during execution.
		return job.RetryAfter(ctx, max(time.Until(claim.LeaseUntil), 0)+s.recoveryInterval)
	case claimExpired:
		s.logger.Warn("leave expired judge attempt for reaper", "delivery_attempt", job.Attempt, "submission_id", id)
		return job.RetryAfter(ctx, s.recoveryInterval)
	case claimCompleted:
		return s.publishAndFinalize(ctx, job, claim.Completed)
	case claimAcquired:
	default:
		return fmt.Errorf("claim submission %s: unknown disposition %d", id, claim.Kind)
	}

	request := ExecutionRequest{
		Language: claim.Claimed.Language,
		Source:   claim.Claimed.Source,
		Tests:    claim.Claimed.Tests,
		Limits:   s.limits,
	}
	execCtx, execution := telemetry.Tracer.Start(ctx, "judge.execute")
	start := time.Now()
	outcome, err := s.executor.Execute(execCtx, request)
	telemetry.JudgeExecutionDuration.Record(execCtx, time.Since(start).Seconds())
	if err != nil {
		execution.SetStatus(codes.Error, "executor failed")
	}
	execution.End()
	if err != nil {
		return fmt.Errorf("execute submission %s: %w", id, err)
	}
	terminal, err := terminalResultFromOutcome(outcome, len(claim.Claimed.Tests))
	if err != nil {
		return fmt.Errorf("classify submission %s: %w", id, err)
	}
	completion, err := s.store.Complete(ctx, claim.Claimed, terminal)
	if err != nil {
		return fmt.Errorf("complete submission %s: %w", id, err)
	}
	if completion.Kind != completionApplied {
		return fmt.Errorf("complete submission %s: %w", id, errCompletionOwnershipLost)
	}
	span.SetAttributes(attribute.String("match.id", completion.Completed.MatchID.String()))
	telemetry.JudgingOutcomes.Add(ctx, 1, metric.WithAttributes(attribute.String("verdict", completion.Completed.Verdict)))
	s.logger.InfoContext(ctx, "submission completed",
		"submission_id", completion.Completed.SubmissionID,
		"match_id", completion.Completed.MatchID,
		"verdict", completion.Completed.Verdict,
		"tests_passed", completion.Completed.TestsPassed,
		"winner_id", completion.Completed.WinnerID,
	)
	return s.publishAndFinalize(ctx, job, completion.Completed)
}

func (s *judgeService) publishAndFinalize(ctx context.Context, job bus.Delivery, completed completedSubmission) error {
	publishCtx, span := telemetry.Tracer.Start(ctx, "judge.result.publish", trace.WithSpanKind(trace.SpanKindProducer))
	events, err := buildResultEvents(publishCtx, completed)
	if err != nil {
		span.SetStatus(codes.Error, "result encoding failed")
		span.End()
		return err
	}
	var publishErrors []error
	for _, event := range events {
		if err := s.publish(publishCtx, event); err != nil {
			publishErrors = append(publishErrors, fmt.Errorf("publish result to %s: %w", event.Recipients, err))
		}
	}
	if len(publishErrors) > 0 {
		span.SetStatus(codes.Error, "result publication failed")
		span.End()
		return errors.Join(publishErrors...)
	}
	span.End()
	return job.Ack(ctx)
}

func waitJudgeRetry(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
