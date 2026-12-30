package bus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/nglong14/CodeDuel/internal/proto"
)

func jetStreamIntegration(t *testing.T, options JetStreamOptions) (*JetStream, string) {
	t.Helper()
	if os.Getenv("CODEDUEL_INTEGRATION") != "1" {
		t.Skip("set CODEDUEL_INTEGRATION=1 to run JetStream integration tests")
	}
	url := os.Getenv("NATS_TEST_URL")
	if url == "" {
		url = nats.DefaultURL
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	namespace := "test-" + uuid.NewString()
	b, err := openJetStream(ctx, url, options, namespace)
	if err != nil {
		t.Fatal(err)
	}
	// Use a separate connection because the contract tests close the adapter.
	t.Cleanup(func() {
		b.Close()
		conn, err := nats.Connect(url)
		if err != nil {
			t.Errorf("connect for JetStream cleanup: %v", err)
			return
		}
		defer conn.Close()
		js, err := jetstream.New(conn)
		if err != nil {
			t.Errorf("initialize JetStream cleanup: %v", err)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, name := range []string{Submissions, MatchEvents, UserEvents, advisoryStream, deadLetterStream} {
			if err := js.DeleteStream(ctx, b.stream(name)); err != nil {
				t.Errorf("delete test stream %s: %v", name, err)
			}
		}
	})
	return b, url
}

func TestJetStreamContract(t *testing.T) {
	b, _ := jetStreamIntegration(t, JetStreamOptions{WorkAckWait: 500 * time.Millisecond})
	testTransport(t, b, func() {}) // The next pull waits for the broker's acknowledgment timer.
}

func TestJetStreamWorkerCrashRedelivery(t *testing.T) {
	b, url := jetStreamIntegration(t, JetStreamOptions{WorkAckWait: 300 * time.Millisecond})
	work := submissionEvent(t)
	publishEvent(t, b, work)
	first := receive(t, b.Worker())
	b.Close() // Simulate loss of the worker connection before acknowledgment.
	replacement, err := openJetStream(t.Context(), url, JetStreamOptions{}, b.namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	retry := receive(t, replacement.Worker())
	if first.Attempt != 1 || retry.Attempt != 2 || retry.Event.EventID() != work.EventID() || !bytes.Equal(retry.Event.Payload, work.Payload) {
		t.Fatalf("unexpected redelivery %+v", retry)
	}
	if err := retry.Ack(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestJetStreamProvisionAndResume(t *testing.T) {
	initialLimits := JetStreamOptions{WorkAckWait: 3 * time.Minute, WorkMaxDeliver: 8}
	b, url := jetStreamIntegration(t, initialLimits)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	match := fixtureEvent(t, proto.EventMatchCreatedV1)
	user := fixtureEvent(t, proto.EventJudgeCompletedV1)
	work := submissionEvent(t)
	for _, event := range []proto.Event{match, user, work} {
		publishEvent(t, b, event)
	}
	publishEvent(t, b, work)

	options := SubscriptionOptions{Stream: MatchEvents, Durable: "resume", Filter: "match.>"}
	reader := openReader(t, b, options)
	first := receive(t, reader)
	if err := first.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	nextMatch := fixtureEvent(t, proto.EventMatchCreatedV1)
	publishEvent(t, b, nextMatch)

	b.Close()
	reopened, err := openJetStream(ctx, url, JetStreamOptions{}, b.namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()

	if err := reopened.ValidateWorkLease(ctx, initialLimits.WorkAckWait); err == nil {
		t.Fatal("accepted an attempt lease as long as the durable ack deadline")
	}
	if err := reopened.ValidateWorkLease(ctx, time.Minute); err != nil {
		t.Fatal(err)
	}
	config := reopened.work.CachedInfo().Config
	if config.AckWait != initialLimits.WorkAckWait || config.MaxDeliver != initialLimits.WorkMaxDeliver {
		t.Fatalf("opening with default options reset the worker limits to %s and %d", config.AckWait, config.MaxDeliver)
	}
	for _, name := range []string{Submissions, advisoryStream} {
		stream, err := reopened.js.Stream(ctx, b.stream(name))
		if err != nil {
			t.Fatal(err)
		}
		info := stream.CachedInfo()
		// Queued jobs never expire, and neither do the advisories that recover them.
		wantDiscard, wantMsgs, wantBytes := jetstream.DiscardNew, int64(streamMaxMsgs), int64(streamMaxBytes)
		if name == advisoryStream {
			wantDiscard, wantMsgs, wantBytes = jetstream.DiscardOld, -1, -1
		}
		if info.Config.MaxAge != 0 || info.Config.Discard != wantDiscard ||
			info.Config.MaxMsgs != wantMsgs || info.Config.MaxBytes != wantBytes {
			t.Fatalf("%s storage bounds = %s, %d, %d", name, info.Config.MaxAge, info.Config.MaxMsgs, info.Config.MaxBytes)
		}
	}
	updatedLimits := JetStreamOptions{WorkAckWait: 4 * time.Minute, WorkMaxDeliver: 9}
	if err := reopened.ConfigureWorkQueue(ctx, updatedLimits); err != nil {
		t.Fatal(err)
	}
	info, err := reopened.work.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Config.AckWait != updatedLimits.WorkAckWait || info.Config.MaxDeliver != updatedLimits.WorkMaxDeliver {
		t.Fatalf("explicit update set the worker limits to %s and %d", info.Config.AckWait, info.Config.MaxDeliver)
	}

	for _, tc := range []struct {
		stream string
		event  proto.Event
		count  uint64
	}{
		{MatchEvents, match, 2}, {UserEvents, user, 1}, {Submissions, work, 1},
	} {
		stream, err := reopened.js.Stream(ctx, b.stream(tc.stream))
		if err != nil {
			t.Fatal(err)
		}
		if info := stream.CachedInfo(); info.State.Msgs != tc.count {
			t.Fatalf("%s retained %d events, want %d", tc.stream, info.State.Msgs, tc.count)
		}
		raw, err := stream.GetMsg(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if raw.Subject != b.subject(tc.event.Name) || !bytes.Equal(raw.Data, tc.event.Payload) {
			t.Fatalf("%s routed unexpected message %+v", tc.stream, raw)
		}
	}

	next := receive(t, openReader(t, reopened, options))
	if next.Event.EventID() != nextMatch.EventID() {
		t.Fatalf("resume returned %s, want %s", next.Event.EventID(), nextMatch.EventID())
	}
	if err := next.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	job := receive(t, reopened.Worker())
	if err := job.Ack(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.jobs.GetMsg(ctx, 1); !errors.Is(err, jetstream.ErrMsgNotFound) {
		t.Fatalf("acknowledged job still in work queue: %v", err)
	}
}

// Reopening updates an existing work stream without losing queued jobs.
func TestJetStreamDisablesWorkExpiryInPlace(t *testing.T) {
	b, url := jetStreamIntegration(t, JetStreamOptions{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	config := b.jobs.CachedInfo().Config
	config.MaxAge, config.Discard = streamMaxAge, jetstream.DiscardOld
	if _, err := b.js.UpdateStream(ctx, config); err != nil {
		t.Fatal(err)
	}
	work := submissionEvent(t)
	publishEvent(t, b, work)
	b.Close()

	reopened, err := openJetStream(ctx, url, JetStreamOptions{}, b.namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got := reopened.jobs.CachedInfo().Config
	if got.MaxAge != 0 || got.Discard != jetstream.DiscardNew {
		t.Fatalf("work stream = age %s, discard %v", got.MaxAge, got.Discard)
	}
	job := receive(t, reopened.Worker())
	if job.Event.EventID() != work.EventID() || !bytes.Equal(job.Event.Payload, work.Payload) {
		t.Fatalf("queued job changed: %+v", job.Event)
	}
	if err := job.Ack(ctx); err != nil {
		t.Fatal(err)
	}
}

// The dead-letter handler can be offline for longer than any retention window.
// Losing an advisory would strand its job in the work queue.
func TestJetStreamRetainsAdvisoriesUntilHandled(t *testing.T) {
	options := JetStreamOptions{WorkAckWait: 150 * time.Millisecond, WorkMaxDeliver: 1}
	b, url := jetStreamIntegration(t, options)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	// The previous release aged advisories out after a day and dropped the oldest.
	old, err := b.js.Stream(ctx, b.stream(advisoryStream))
	if err != nil {
		t.Fatal(err)
	}
	config := old.CachedInfo().Config
	config.MaxAge, config.MaxMsgs, config.MaxBytes = streamMaxAge, streamMaxMsgs, streamMaxBytes
	if _, err := b.js.UpdateStream(ctx, config); err != nil {
		t.Fatal(err)
	}
	exhaust := func(b *JetStream) {
		t.Helper()
		publishEvent(t, b, submissionEvent(t))
		receive(t, b.Worker())
		// A pending pull prompts the broker to check the expired delivery.
		pull, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		defer stop()
		if _, err := b.Worker().Receive(pull); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected exhaustion, got %v", err)
		}
	}
	exhaust(b)
	b.Close()

	reopened, err := openJetStream(ctx, url, options, b.namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	advisories, err := reopened.js.Stream(ctx, b.stream(advisoryStream))
	if err != nil {
		t.Fatal(err)
	}
	if got := advisories.CachedInfo().Config; got.MaxAge != 0 || got.MaxMsgs != -1 || got.MaxBytes != -1 {
		t.Fatalf("advisory retention = age %s, messages %d, bytes %d", got.MaxAge, got.MaxMsgs, got.MaxBytes)
	}
	exhaust(reopened)

	handled := 0
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	err = reopened.RunDeadLetters(runCtx, func(context.Context, proto.Event) error {
		if handled++; handled == 2 {
			time.AfterFunc(500*time.Millisecond, stop) // let the source deletion and ack finish
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || handled != 2 {
		t.Fatalf("handled %d exhausted jobs: %v", handled, err)
	}
	jobs, err := reopened.jobs.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if jobs.State.Msgs != 0 {
		t.Fatalf("%d exhausted jobs still hold queue capacity", jobs.State.Msgs)
	}
}

func TestJetStreamDeadLetters(t *testing.T) {
	b, _ := jetStreamIntegration(t, JetStreamOptions{WorkAckWait: 150 * time.Millisecond, WorkMaxDeliver: 2})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	work := submissionEvent(t)
	publishEvent(t, b, work)
	worker := b.Worker()
	for want := uint64(1); want <= 2; want++ {
		if delivery := receive(t, worker); delivery.Attempt != want {
			t.Fatalf("got delivery %d, want %d", delivery.Attempt, want)
		}
	}
	// A pending pull prompts the broker to check the expired final delivery.
	exhausted, stopPull := context.WithTimeout(ctx, time.Second)
	_, err := worker.Receive(exhausted)
	stopPull()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected exhaustion after two attempts, got %v", err)
	}
	advisories, err := b.js.Stream(ctx, b.stream(advisoryStream))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := advisories.GetMsg(ctx, 1)
	if err != nil {
		t.Fatalf("advisory was not saved while handler was offline: %v", err)
	}
	var advisory maxDeliveryAdvisory
	if err := json.Unmarshal(raw.Data, &advisory); err != nil {
		t.Fatal(err)
	}

	dlq, err := b.js.Stream(ctx, b.stream(deadLetterStream))
	if err != nil {
		t.Fatal(err)
	}
	config := dlq.CachedInfo().Config
	rejecting := config
	rejecting.MaxMsgSize = 1
	if _, err := b.js.UpdateStream(ctx, rejecting); err != nil {
		t.Fatal(err)
	}
	if err := b.moveDeadLetter(ctx, raw.Data, nil); err == nil || !strings.Contains(err.Error(), "publish dead letter") {
		t.Fatalf("expected the handler to surface failed DLQ publish, got %v", err)
	}
	_, err = b.jobs.GetMsg(ctx, advisory.Sequence)
	if err != nil {
		t.Fatalf("failed DLQ publish lost original message: %v", err)
	}
	if _, err := b.js.UpdateStream(ctx, config); err != nil {
		t.Fatal(err)
	}
	// Failure after DLQ persistence must leave the advisory and source retryable.
	failed := errors.New("database offline")
	if err := b.moveDeadLetter(ctx, raw.Data, func(context.Context, proto.Event) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("callback failure: %v", err)
	}
	if _, err := b.jobs.GetMsg(ctx, advisory.Sequence); err != nil {
		t.Fatalf("source lost after callback failure: %v", err)
	}
	handler, stopHandler := context.WithCancel(ctx)
	defer stopHandler()
	done := make(chan error, 1)
	var handled proto.Event
	go func() {
		done <- b.RunDeadLetters(handler, func(_ context.Context, event proto.Event) error { handled = event; return nil })
	}()
	for {
		_, err := advisories.GetMsg(ctx, 1)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatalf("handler failed while retrying advisory: %v", err)
		case <-ctx.Done():
			t.Fatal("retry did not acknowledge advisory")
		case <-time.After(20 * time.Millisecond):
		}
	}
	stopHandler()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stop dead-letter handler: %v", err)
	}
	if _, err := b.jobs.GetMsg(ctx, advisory.Sequence); !errors.Is(err, jetstream.ErrMsgNotFound) {
		t.Fatalf("dead-lettered submission was not deleted: %v", err)
	}
	if handled.Metadata[HeaderSourceSequence] != strconv.FormatUint(advisory.Sequence, 10) || handled.EventID() != work.EventID() || !bytes.Equal(handled.Payload, work.Payload) {
		t.Fatalf("unexpected exhausted event: %+v", handled)
	}
	info, err := dlq.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Fatalf("DLQ contains %d records after retry", info.State.Msgs)
	}
	deadLetter, err := dlq.GetMsg(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if deadLetter.Subject != b.subject(SubmissionDeadLetterSubject) || !bytes.Equal(deadLetter.Data, work.Payload) {
		t.Fatalf("unexpected dead-letter subject or payload: %+v", deadLetter)
	}
	for key, want := range map[string]string{
		HeaderSourceStream:      b.stream(Submissions),
		HeaderSourceSequence:    strconv.FormatUint(advisory.Sequence, 10),
		HeaderDeliveryCount:     "2",
		HeaderOriginalEventID:   work.EventID(),
		proto.HeaderTraceparent: work.Metadata[proto.HeaderTraceparent],
		proto.HeaderTracestate:  work.Metadata[proto.HeaderTracestate],
	} {
		if got := headerValue(deadLetter.Header, key); got != want {
			t.Errorf("dead-letter header %s = %q, want %q", key, got, want)
		}
	}
}

func TestJetStreamPoisonJobDoesNotBlockDeadLetters(t *testing.T) {
	b, _ := jetStreamIntegration(t, JetStreamOptions{WorkAckWait: time.Minute, WorkMaxDeliver: 2})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	bad, good := submissionEvent(t), submissionEvent(t)
	bad.Payload = []byte("invalid")
	worker := b.Worker()
	for _, event := range []proto.Event{bad, good} {
		publishEvent(t, b, event)
		for want := uint64(1); want <= 2; want++ {
			delivery := receive(t, worker)
			if delivery.Attempt != want || delivery.Event.EventID() != event.EventID() {
				t.Fatalf("delivery = %+v", delivery)
			}
			if err := delivery.Retry(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertEmpty(t, worker)
	calls := make(chan string, 10)
	done := make(chan error, 1)
	go func() {
		done <- b.RunDeadLetters(ctx, func(_ context.Context, event proto.Event) error {
			select {
			case calls <- event.EventID():
			case <-ctx.Done():
				return ctx.Err()
			}
			if event.EventID() == bad.EventID() {
				return errors.New("persistent failure")
			}
			return nil
		})
	}()
	for _, want := range []string{bad.EventID(), good.EventID(), bad.EventID()} {
		select {
		case got := <-calls:
			if got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		case err := <-done:
			t.Fatalf("handler stopped early: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for retry")
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
