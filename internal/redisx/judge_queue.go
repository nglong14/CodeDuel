package redisx

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

const (
	judgeJobSchemaVersion  = "1"
	tracedJudgeJobVersion  = "2"
	maxJudgeReadBlock      = 250 * time.Millisecond
	finalizeJudgeJobSource = `
local acknowledged = redis.call('XACK', KEYS[1], ARGV[1], ARGV[2])
if acknowledged == 0 then
    local existing = redis.call('XRANGE', KEYS[1], ARGV[2], ARGV[2])
    if #existing == 0 then
        return 1
    end
    return 0
end
redis.call('XDEL', KEYS[1], ARGV[2])
return 1
`
)

var finalizeJudgeJobScript = redis.NewScript(finalizeJudgeJobSource)

// JudgeQueue owns the versioned Redis Stream contract for Judge jobs.
type JudgeQueue struct {
	client redis.Cmdable
}

func NewJudgeQueue(client redis.Cmdable) *JudgeQueue {
	return &JudgeQueue{client: client}
}

func (q *JudgeQueue) EnsureGroup(ctx context.Context) error {
	if q == nil || q.client == nil {
		return errors.New("create judge group: missing Redis client")
	}
	err := q.client.XGroupCreateMkStream(ctx, JudgeJobsKey, JudgeConsumerGroup, "0").Err()
	if err != nil && !strings.Contains(err.Error(), "BUSYGROUP") {
		return fmt.Errorf("create judge group: %w", err)
	}
	return nil
}

// Enqueue carries the submission ID and optional trace metadata.
func (q *JudgeQueue) Enqueue(ctx context.Context, submissionID uuid.UUID) (string, error) {
	if q == nil || q.client == nil {
		return "", errors.New("enqueue judge job: missing Redis client")
	}
	if submissionID == uuid.Nil {
		return "", errors.New("enqueue judge job: missing submission ID")
	}
	ctx, span := telemetry.Tracer.Start(ctx, "submission.enqueue",
		trace.WithSpanKind(trace.SpanKindProducer),
		trace.WithAttributes(attribute.String("submission.id", submissionID.String())))
	defer span.End()
	data := proto.SubmissionCreatedV1Data{SubmissionID: submissionID.String()}
	event, err := proto.EncodeSubmissionCreatedV1(ctx, data)
	if err != nil {
		return "", err
	}
	fields := map[string]any{
		"schema_version": judgeJobSchemaVersion,
		"submission_id":  data.SubmissionID,
	}
	for _, key := range []string{proto.HeaderTraceparent, proto.HeaderTracestate} {
		if value, ok := event.Metadata[key]; ok {
			fields["schema_version"] = tracedJudgeJobVersion
			fields[key] = value
		}
	}
	entryID, err := q.client.XAdd(ctx, &redis.XAddArgs{Stream: JudgeJobsKey, Values: fields}).Result()
	if err != nil {
		span.SetStatus(codes.Error, "enqueue failed")
		return "", fmt.Errorf("enqueue judge job: %w", err)
	}
	return entryID, nil
}

// Read receives only new jobs. Entries with DecodeErr retain their IDs so callers can
// decide whether malformed work should be acknowledged.
func (q *JudgeQueue) Read(ctx context.Context, consumer string, count int64, block time.Duration) ([]bus.JudgeJob, error) {
	if q == nil || q.client == nil {
		return nil, errors.New("read judge jobs: missing Redis client")
	}
	if consumer == "" || count <= 0 || block < 0 {
		return nil, errors.New("read judge jobs: invalid read arguments")
	}
	if block > maxJudgeReadBlock {
		block = maxJudgeReadBlock
	}
	streams, err := q.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    JudgeConsumerGroup,
		Consumer: consumer,
		Streams:  []string{JudgeJobsKey, ">"},
		Count:    count,
		Block:    block,
	}).Result()
	if errors.Is(err, redis.Nil) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read judge jobs: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	jobs := make([]bus.JudgeJob, 0)
	for _, stream := range streams {
		if stream.Stream != JudgeJobsKey {
			return nil, fmt.Errorf("read judge jobs: unexpected stream %q", stream.Stream)
		}
		for _, message := range stream.Messages {
			job := decodeJudgeJob(message)
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

// RecoverIdle claims a batch of abandoned deliveries for recovery. An empty
// cursor starts a scan, and an empty returned cursor marks its end.
func (q *JudgeQueue) RecoverIdle(ctx context.Context, consumer string, minIdle time.Duration, cursor string, count int64) ([]bus.JudgeJob, string, error) {
	if cursor == "" {
		cursor = "0-0"
	}
	jobs, next, err := q.ReclaimIdle(ctx, consumer, minIdle, cursor, count)
	if next == "0-0" {
		next = ""
	}
	return jobs, next, err
}

// ReclaimIdle claims abandoned PEL entries whose idle time meets minIdle.
// start should be "0-0" for the first page; next is the cursor for the next page.
func (q *JudgeQueue) ReclaimIdle(
	ctx context.Context,
	consumer string,
	minIdle time.Duration,
	start string,
	count int64,
) ([]bus.JudgeJob, string, error) {
	if q == nil || q.client == nil {
		return nil, "", errors.New("reclaim idle judge jobs: missing Redis client")
	}
	if consumer == "" || minIdle < 0 || start == "" || count <= 0 {
		return nil, "", errors.New("reclaim idle judge jobs: invalid arguments")
	}
	messages, next, err := q.client.XAutoClaim(ctx, &redis.XAutoClaimArgs{
		Stream:   JudgeJobsKey,
		Group:    JudgeConsumerGroup,
		Consumer: consumer,
		MinIdle:  minIdle,
		Start:    start,
		Count:    count,
	}).Result()
	if errors.Is(err, redis.Nil) {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "0-0", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("reclaim idle judge jobs: %w", err)
	}
	if next == "" {
		next = "0-0"
	}
	jobs := make([]bus.JudgeJob, 0, len(messages))
	for _, message := range messages {
		jobs = append(jobs, decodeJudgeJob(message))
	}
	return jobs, next, nil
}

// Finalize atomically acknowledges and removes one successfully processed entry.
func (q *JudgeQueue) Finalize(ctx context.Context, entryID string) error {
	if q == nil || q.client == nil {
		return errors.New("finalize judge job: missing Redis client")
	}
	if entryID == "" {
		return errors.New("finalize judge job: missing entry ID")
	}
	finalized, err := finalizeJudgeJobScript.Run(
		ctx,
		q.client,
		[]string{JudgeJobsKey},
		JudgeConsumerGroup,
		entryID,
	).Int64()
	if err != nil {
		return fmt.Errorf("finalize judge job: %w", err)
	}
	if finalized != 1 {
		return fmt.Errorf("finalize judge job: entry %q was not pending", entryID)
	}
	return nil
}

func decodeJudgeJob(message redis.XMessage) bus.JudgeJob {
	job := bus.JudgeJob{DeliveryID: message.ID}
	version, ok := judgeJobField(message.Values, "schema_version")
	if !ok || (version != judgeJobSchemaVersion && version != tracedJudgeJobVersion) {
		job.DecodeErr = errors.New("invalid judge job schema version")
		return job
	}
	submissionRaw, ok := judgeJobField(message.Values, "submission_id")
	if !ok {
		job.DecodeErr = errors.New("invalid judge job submission ID")
		return job
	}
	data := proto.SubmissionCreatedV1Data{SubmissionID: submissionRaw}
	if err := data.Validate(); err != nil {
		job.DecodeErr = errors.New("invalid judge job submission ID")
		return job
	}
	for key := range message.Values {
		switch key {
		case "schema_version", "submission_id":
			continue
		case "traceparent", "tracestate":
			if version == tracedJudgeJobVersion {
				continue
			}
		}
		job.DecodeErr = errors.New("unexpected judge job field")
		return job
	}
	job.SubmissionID, _ = uuid.Parse(data.SubmissionID)
	if version == tracedJudgeJobVersion {
		parent, _ := judgeJobField(message.Values, "traceparent")
		state, _ := judgeJobField(message.Values, "tracestate")
		job.Trace = propagation.MapCarrier{"traceparent": parent, "tracestate": state}
	}
	return job
}

func judgeJobField(fields map[string]any, key string) (string, bool) {
	value, ok := fields[key]
	if !ok {
		return "", false
	}
	switch value := value.(type) {
	case string:
		return value, true
	case []byte:
		return string(value), true
	default:
		return "", false
	}
}
