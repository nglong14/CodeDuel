package redisx

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/nglong14/CodeDuel/internal/bus"
	"github.com/nglong14/CodeDuel/internal/proto"
)

// PublishNotification adapts a logical event to the existing per-user channel
// and WebSocket envelope. Attempt every recipient even if one publish fails.
func PublishNotification(client redis.Cmdable) bus.PublishNotification {
	return func(ctx context.Context, notification bus.Notification) error {
		payload, err := notification.ClientPayload()
		if err != nil {
			return err
		}
		if notification.Event.Name == proto.EventJudgeCompletedV1 {
			payload, err = EncodeUserEvent(ctx, payload)
			if err != nil {
				return err
			}
		}
		var publishErrors []error
		for _, recipient := range notification.Recipients {
			if err := client.Publish(ctx, UserChannel(recipient), payload).Err(); err != nil {
				publishErrors = append(publishErrors, fmt.Errorf("publish to %s: %w", recipient, err))
			}
		}
		return errors.Join(publishErrors...)
	}
}

// SubscribeUser confirms the subscription before returning. The caller owns
// its lifetime independently of the context used to establish it.
func SubscribeUser(client *redis.Client) bus.SubscribeUser {
	return func(ctx context.Context, userID uuid.UUID) (bus.UserSubscription, error) {
		sub := client.Subscribe(ctx, UserChannel(userID))
		if _, err := sub.Receive(ctx); err != nil {
			_ = sub.Close()
			return nil, fmt.Errorf("subscribe user channel: %w", err)
		}
		subscription := &userSubscription{
			sub:      sub,
			messages: make(chan bus.UserDelivery),
			done:     make(chan struct{}),
		}
		ch := sub.Channel()
		go subscription.forward(ch)
		return subscription, nil
	}
}

type userSubscription struct {
	sub      *redis.PubSub
	messages chan bus.UserDelivery
	done     chan struct{}
	once     sync.Once
	closeErr error
}

func (s *userSubscription) Messages() <-chan bus.UserDelivery {
	return s.messages
}

func (s *userSubscription) Close() error {
	s.once.Do(func() {
		close(s.done)
		s.closeErr = s.sub.Close()
	})
	return s.closeErr
}

func (s *userSubscription) forward(ch <-chan *redis.Message) {
	defer close(s.messages)
	for {
		select {
		case <-s.done:
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			delivery := decodeUserDelivery([]byte(msg.Payload))
			select {
			case s.messages <- delivery:
			case <-s.done:
				return
			}
		}
	}
}
