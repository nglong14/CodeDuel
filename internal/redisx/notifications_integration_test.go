package redisx

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
	"github.com/nglong14/CodeDuel/internal/telemetry"
)

func TestNotificationAdaptersIntegration(t *testing.T) {
	client := integrationRedis(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first, second := uuid.New(), uuid.New()
	subscribe := SubscribeUser(client)
	firstSub, err := subscribe(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = firstSub.Close() })
	secondSub, err := subscribe(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = secondSub.Close() })
	publish := PublishNotification(client)
	match := proto.MatchStartData{
		MatchID: uuid.NewString(), ProblemID: uuid.NewString(),
		Deadline: time.Now().UTC().Add(time.Minute),
	}
	created, err := proto.EncodeMatchCreatedV1(ctx, proto.MatchCreatedV1Data{
		MatchStartData: match, RecipientIDs: []string{first.String(), second.String()},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := publish(ctx, bus.Notification{Recipients: []uuid.UUID{first, second}, Event: created}); err != nil {
		t.Fatal(err)
	}
	wantMatch, err := proto.Encode(proto.TypeMatchStart, match)
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []bus.UserSubscription{firstSub, secondSub} {
		delivery := receiveNotification(t, ctx, sub)
		if !bytes.Equal(delivery.Payload, wantMatch) {
			t.Fatalf("match payload = %s, want %s", delivery.Payload, wantMatch)
		}
	}

	provider := sdktrace.NewTracerProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })
	publishCtx, span := provider.Tracer("test").Start(ctx, "publish")
	defer span.End()
	result := proto.ResultData{
		EventID: uuid.NewString(), RequestID: uuid.NewString(), SubmissionID: uuid.NewString(),
		MatchID: match.MatchID, PlayerID: first.String(), Verdict: proto.VerdictFail,
		TestsPassed: 1, TotalTests: 3,
	}
	event, err := proto.EncodeJudgeCompletedV1(publishCtx, proto.JudgeCompletedV1Data{
		ResultData: result, RecipientID: first.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := publish(publishCtx, bus.Notification{Recipients: []uuid.UUID{first}, Event: event}); err != nil {
		t.Fatal(err)
	}
	delivery := receiveNotification(t, ctx, firstSub)
	wantResult, err := proto.Encode(proto.TypeResult, result)
	if err != nil {
		t.Fatal(err)
	}
	parent := trace.SpanContextFromContext(telemetry.Extract(ctx, delivery.Trace))
	if !bytes.Equal(delivery.Payload, wantResult) || !delivery.Traced || parent.SpanID() != span.SpanContext().SpanID() {
		t.Fatalf("result delivery = %#v, parent = %v", delivery, parent)
	}

	// A raw message from an older publisher must still arrive exactly as sent.
	// It also verifies that the second player received no first-player result.
	legacy, err := proto.Encode(proto.TypeError, proto.ErrorData{Message: "already in match"})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Publish(ctx, UserChannel(second), legacy).Err(); err != nil {
		t.Fatal(err)
	}
	if got := receiveNotification(t, ctx, secondSub); !bytes.Equal(got.Payload, legacy) || got.Traced {
		t.Fatalf("legacy delivery = %#v, want %s", got, legacy)
	}

	// Closing a subscription must unblock its forwarding goroutine.
	if err := firstSub.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case _, ok := <-firstSub.Messages():
		if ok {
			t.Fatal("subscription remained open")
		}
	case <-ctx.Done():
		t.Fatal("subscription did not close")
	}
}

func receiveNotification(t *testing.T, ctx context.Context, sub bus.UserSubscription) bus.UserDelivery {
	t.Helper()
	select {
	case delivery, ok := <-sub.Messages():
		if !ok || delivery.DecodeErr != nil {
			t.Fatalf("delivery = %#v, open = %t", delivery, ok)
		}
		return delivery
	case <-ctx.Done():
		t.Fatal("timed out receiving notification")
		return bus.UserDelivery{}
	}
}

func TestNotificationImmediateCloseIntegration(t *testing.T) {
	client := integrationRedis(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for range 20 {
		sub, err := SubscribeUser(client)(ctx, uuid.New())
		if err != nil {
			t.Fatal(err)
		}
		if err := sub.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case _, ok := <-sub.Messages():
			if ok {
				t.Fatal("subscription remained open")
			}
		case <-ctx.Done():
			t.Fatal("subscription did not close")
		}
	}
}
