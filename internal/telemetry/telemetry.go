// Package telemetry defines the application instruments and trace propagation.
package telemetry

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const Scope = "github.com/nglong14/CodeDuel"

var (
	Tracer = otel.Tracer(Scope)
	meter  = otel.Meter(Scope)

	// The instrument definitions are static and use valid names and units.
	SubmissionsAccepted, _    = meter.Int64Counter("codeduel_submissions_accepted")
	MatchesCreated, _         = meter.Int64Counter("codeduel_matches_created")
	JudgingOutcomes, _        = meter.Int64Counter("codeduel_judging_outcomes")
	JudgeExecutionDuration, _ = meter.Float64Histogram("codeduel_judge_execution_duration",
		metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60))
	ReaperActions, _ = meter.Int64Counter("codeduel_reaper_actions")

	outboxBacklog, _   = meter.Int64ObservableGauge("codeduel_submission_outbox_backlog")
	outboxOldestAge, _ = meter.Float64ObservableGauge("codeduel_submission_outbox_oldest_age", metric.WithUnit("s"))
)

// ObserveSubmissionOutbox reports the values from read at each metric collection.
func ObserveSubmissionOutbox(read func(context.Context) (backlog int64, oldestSeconds float64, err error)) (metric.Registration, error) {
	return meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		backlog, oldestSeconds, err := read(ctx)
		if err != nil {
			return err
		}
		observer.ObserveInt64(outboxBacklog, backlog)
		observer.ObserveFloat64(outboxOldestAge, oldestSeconds)
		return nil
	}, outboxBacklog, outboxOldestAge)
}

func CountReaperActions(ctx context.Context, action string, count int) {
	if count > 0 {
		ReaperActions.Add(ctx, int64(count), metric.WithAttributes(attribute.String("action", action)))
	}
}

// Inject adds transport metadata only when this process created a local span.
// This keeps producers compatible with older readers when export is disabled.
func Inject(ctx context.Context) propagation.MapCarrier {
	span := trace.SpanContextFromContext(ctx)
	if !span.IsValid() || span.IsRemote() {
		return nil
	}
	fields := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, fields)
	return fields
}

func Extract(ctx context.Context, fields propagation.MapCarrier) context.Context {
	return propagation.TraceContext{}.Extract(ctx, fields)
}
