package redisx

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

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
