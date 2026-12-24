package redisx

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

type failingPublisher struct {
	redis.Cmdable
	channels []string
	err      error
}

func (p *failingPublisher) Publish(_ context.Context, channel string, _ any) *redis.IntCmd {
	p.channels = append(p.channels, channel)
	if len(p.channels) == 1 {
		return redis.NewIntResult(0, p.err)
	}
	return redis.NewIntResult(1, nil)
}

func TestPublishNotificationAttemptsEveryRecipient(t *testing.T) {
	first, second := uuid.New(), uuid.New()
	client := &failingPublisher{err: errors.New("publish failed")}
	notification, err := bus.ClientNotification(first, proto.TypeError, proto.ErrorData{Message: "test"})
	if err != nil {
		t.Fatal(err)
	}
	notification.Recipients = []uuid.UUID{first, second}
	err = PublishNotification(client)(t.Context(), notification)
	if !errors.Is(err, client.err) || !strings.Contains(err.Error(), first.String()) {
		t.Fatalf("publish error = %v, want failure with recipient ID", err)
	}
	if len(client.channels) != 2 || client.channels[0] != UserChannel(first) || client.channels[1] != UserChannel(second) {
		t.Fatalf("published channels = %v, want both recipients", client.channels)
	}
}

func TestUserChannel(t *testing.T) {
	userID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	got := UserChannel(userID)
	want := "codeduel:user:11111111-1111-1111-1111-111111111111"
	if got != want {
		t.Fatalf("userChannel = %q, want %q", got, want)
	}
}

func TestSubscribeUserFailureDoesNotReturnSubscription(t *testing.T) {
	rdb := redis.NewClient(&redis.Options{
		Addr: "unused",
		Dialer: func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("subscription unavailable")
		},
	})
	t.Cleanup(func() { _ = rdb.Close() })

	sub, err := SubscribeUser(rdb)(context.Background(), uuid.New())
	if err == nil {
		t.Fatal("subscribeUser returned nil error")
	}
	if sub != nil {
		t.Fatal("subscribeUser returned a subscription after confirmation failure")
	}
}
