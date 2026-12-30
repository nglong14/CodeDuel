package bus

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/proto"
)

type testBus interface {
	SequencedPublisher
	Publisher
	Subscriber
	WorkQueue
	Close()
}

func TestMemoryContract(t *testing.T) {
	b := NewMemory()
	t.Cleanup(b.Close)
	testTransport(t, b, func() { b.Advance(defaultWorkAckWait) })
}

func testTransport(t *testing.T, b testBus, expireWork func()) {
	t.Helper()
	ctx := t.Context()

	match := fixtureEvent(t, proto.EventMatchCreatedV1)
	user := fixtureEvent(t, proto.EventJudgeCompletedV1)
	publishEvent(t, b, match)
	publishEvent(t, b, user)
	publishEvent(t, b, user)

	allUsers := openReader(t, b, SubscriptionOptions{Stream: UserEvents, Durable: "history", Filter: "judge.*.v1"})
	gotUser := receive(t, allUsers)
	if !bytes.Equal(gotUser.Event.Payload, user.Payload) || gotUser.Subject != user.Name || gotUser.Event.EventID() != user.EventID() {
		t.Fatalf("unexpected user delivery: %+v", gotUser)
	}
	if err := gotUser.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, allUsers) // The duplicate publish was accepted once.

	// A separate durable can replay the acknowledged event. A filter scoped
	// to another stream cannot be attached to this durable.
	replay := openReader(t, b, SubscriptionOptions{Stream: UserEvents, Durable: "replay"})
	if got := receive(t, replay); got.Event.EventID() != user.EventID() {
		t.Fatalf("replay returned %q", got.Event.EventID())
	}
	if _, err := b.Subscribe(ctx, SubscriptionOptions{Stream: UserEvents, Durable: "bad", Filter: match.Name}); err == nil {
		t.Fatal("expected error for mismatched stream and filter")
	}
	if _, err := b.Subscribe(ctx, SubscriptionOptions{Stream: UserEvents, Durable: "history"}); err == nil {
		t.Fatal("expected error for changed durable filter")
	}

	live := openReader(t, b, SubscriptionOptions{Stream: MatchEvents, Durable: "live", Start: StartNew})
	assertEmpty(t, live)
	second := match
	second.Metadata = map[string]string{proto.HeaderEventID: uuid.NewString()}
	publishEvent(t, b, second)
	fromSecond := openReader(t, b, SubscriptionOptions{Stream: MatchEvents, Durable: "sequence", Start: StartSequence, Sequence: 2})
	for _, reader := range []Receiver{live, fromSecond} {
		delivery := receive(t, reader)
		if delivery.Event.EventID() != second.EventID() {
			t.Fatalf("expected second match, got %q", delivery.Event.EventID())
		}
		if err := delivery.Ack(ctx); err != nil {
			t.Fatal(err)
		}
	}

	work := submissionEvent(t)
	seq, duplicate, err := b.PublishWithSequence(ctx, work.Name, work)
	if err != nil || seq == 0 || duplicate {
		t.Fatalf("publish sequence %d, duplicate %t: %v", seq, duplicate, err)
	}
	again, duplicate, err := b.PublishWithSequence(ctx, work.Name, work)
	if err != nil || again != seq || !duplicate {
		t.Fatalf("republish sequence %d, duplicate %t, want %d: %v", again, duplicate, seq, err)
	}
	firstWorker, secondWorker := b.Worker(), b.Worker()
	first := receive(t, firstWorker)
	if first.Attempt != 1 || first.Sequence != seq {
		t.Fatalf("first delivery: attempt %d, sequence %d, want 1 and %d", first.Attempt, first.Sequence, seq)
	}
	if err := first.Retry(ctx); err != nil {
		t.Fatal(err)
	}
	secondAttempt := receive(t, secondWorker)
	if secondAttempt.Attempt != 2 || secondAttempt.Event.EventID() != work.EventID() {
		t.Fatalf("unrecognized retry: %+v", secondAttempt)
	}
	expireWork()
	third := receive(t, firstWorker)
	if third.Attempt != 3 || third.Event.EventID() != work.EventID() || !bytes.Equal(third.Event.Payload, work.Payload) {
		t.Fatalf("unrecognized redelivery: %+v", third)
	}
	span := trace.SpanContextFromContext(third.Context(ctx))
	if !span.IsRemote() || span.TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" ||
		span.SpanID().String() != "00f067aa0ba902b7" || span.TraceState().String() != "vendor=value" {
		t.Fatalf("trace did not round-trip: %+v", span)
	}
	decoded, err := proto.DecodeSubmissionCreatedV1(third.Event)
	if err != nil || decoded.SubmissionID != work.EventID() {
		t.Fatalf("submission codec: %+v, %v", decoded, err)
	}
	if err := third.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	// A stale dispatcher scan after settlement must also deduplicate.
	publishEvent(t, b, work)
	assertEmpty(t, secondWorker)
	delayed := submissionEvent(t)
	publishEvent(t, b, delayed)
	delivery := receive(t, firstWorker)
	if err := delivery.RetryAfter(ctx, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	assertEmpty(t, secondWorker)
	expireWork()
	retry := receive(t, secondWorker)
	if retry.Attempt != 2 || retry.Event.EventID() != delayed.EventID() {
		t.Fatalf("delayed retry: %+v", retry)
	}
	if err := retry.Ack(ctx); err != nil {
		t.Fatal(err)
	}

	pending := make(chan error, 1)
	go func() {
		_, err := firstWorker.Receive(ctx)
		pending <- err
	}()
	b.Close()
	select {
	case err := <-pending:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("receive after shutdown: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("receive did not stop after shutdown")
	}
	if err := b.Publish(ctx, work.Name, work); !errors.Is(err, ErrClosed) {
		t.Fatalf("publish after shutdown: %v", err)
	}
}

func fixtureEvent(t *testing.T, name string) proto.Event {
	t.Helper()
	payload, err := os.ReadFile("../proto/testdata/fixtures/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	event := proto.Event{Name: name, Payload: payload, Metadata: map[string]string{proto.HeaderEventID: uuid.NewString()}}
	if _, err := proto.DecodeEvent(event); err != nil {
		t.Fatal(err)
	}
	return event
}

func submissionEvent(t *testing.T) proto.Event {
	t.Helper()
	traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	if err != nil {
		t.Fatal(err)
	}
	spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
	if err != nil {
		t.Fatal(err)
	}
	state, err := trace.ParseTraceState("vendor=value")
	if err != nil {
		t.Fatal(err)
	}
	ctx := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: traceID, SpanID: spanID, TraceState: state, TraceFlags: trace.FlagsSampled,
	}))
	event, err := proto.EncodeSubmissionCreatedV1(ctx, proto.SubmissionCreatedV1Data{SubmissionID: uuid.NewString()})
	if err != nil {
		t.Fatal(err)
	}
	return event
}

func publishEvent(t *testing.T, b Publisher, event proto.Event) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := b.Publish(ctx, event.Name, event); err != nil {
		t.Fatal(err)
	}
}

func openReader(t *testing.T, b Subscriber, options SubscriptionOptions) Receiver {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	reader, err := b.Subscribe(ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	return reader
}

func receive(t *testing.T, reader Receiver) Delivery {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := reader.Receive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func assertEmpty(t *testing.T, reader Receiver) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if delivery, err := reader.Receive(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("empty receiver returned %+v, %v", delivery, err)
	}
}
