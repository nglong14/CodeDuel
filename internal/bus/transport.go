package bus

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nglong14/CodeDuel/internal/proto"
)

const (
	Submissions = "SUBMISSIONS"
	MatchEvents = "MATCH_EVENTS"
	UserEvents  = "USER_EVENTS"

	defaultWorkAckWait    = 2 * time.Minute
	defaultWorkMaxDeliver = 5
	eventAckWait          = 30 * time.Second
	dedupWindow           = 10 * time.Minute
)

var ErrClosed = errors.New("message bus closed")

// Publisher returns nil once the transport accepts the event. A timeout can
// leave acceptance unknown. Retry with the same event ID and metadata so the
// broker can deduplicate the publish. The subject is the versioned event name.
type Publisher interface {
	Publish(ctx context.Context, subject string, event proto.Event) error
}

// SequencedPublisher identifies the stored record. duplicate reports that the
// broker had already accepted this event ID, so the record may have been
// delivered since then.
type SequencedPublisher interface {
	PublishWithSequence(context.Context, string, proto.Event) (sequence uint64, duplicate bool, err error)
}

// Subscriber opens independent durable readers of retained events.
type Subscriber interface {
	Subscribe(ctx context.Context, options SubscriptionOptions) (Receiver, error)
}

// WorkQueue gives each worker a reader on the same submission consumer.
type WorkQueue interface {
	Worker() Receiver
}

// Receiver pulls one delivery per call without prefetching. Cancel ctx to stop
// waiting. A delivery interrupted by cancellation may be retried by the broker.
// The owning bus closes all its receivers without deleting their durable state.
type Receiver interface {
	Receive(ctx context.Context) (Delivery, error)
}

// Delivery is one attempt to deliver an event. Ack and Retry act on this
// delivery handle, not on Event.EventID(), which is stable across attempts.
// Use one successful settlement per delivery. Leaving it unsettled allows
// redelivery after the acknowledgment deadline. Retry requests immediate redelivery.
type Delivery struct {
	Subject string
	Event   proto.Event
	Attempt uint64
	// Sequence is the event's position in its stream.
	Sequence uint64

	ack   func(context.Context) error
	retry func(context.Context, time.Duration) error
}

func (d Delivery) Ack(ctx context.Context) error   { return d.ack(ctx) }
func (d Delivery) Retry(ctx context.Context) error { return d.retry(ctx, 0) }

// RetryAfter releases this delivery until delay elapses. The next delivery
// still counts toward the consumer's maximum.
func (d Delivery) RetryAfter(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return errors.New("retry delay must be positive")
	}
	return d.retry(ctx, delay)
}

// Context extracts the producer's trace context.
func (d Delivery) Context(ctx context.Context) context.Context { return d.Event.Context(ctx) }

type StartPosition uint8

const (
	StartEarliest StartPosition = iota
	StartNew
	StartSequence
)

// SubscriptionOptions selects one retained stream and a NATS-style subject
// filter. An empty filter selects the whole stream. Stream and Durable identify
// a durable reader. Reopening it with the same filter resumes its saved
// position. Start and Sequence only apply when creating the durable reader.
type SubscriptionOptions struct {
	Stream   string
	Filter   string
	Durable  string
	Start    StartPosition
	Sequence uint64
}

func streamForSubject(subject string) (string, error) {
	switch subject {
	case proto.EventSubmissionCreatedV1:
		return Submissions, nil
	case proto.EventMatchCreatedV1:
		return MatchEvents, nil
	case proto.EventJudgeCompletedV1:
		return UserEvents, nil
	default:
		return "", fmt.Errorf("unsupported bus subject %q", subject)
	}
}

func publishStream(subject string, event proto.Event) (string, error) {
	if subject != event.Name {
		return "", fmt.Errorf("subject %q does not match event name %q", subject, event.Name)
	}
	return streamForSubject(subject)
}

func (o SubscriptionOptions) validate() error {
	var subject string
	switch o.Stream {
	case MatchEvents:
		subject = proto.EventMatchCreatedV1
	case UserEvents:
		subject = proto.EventJudgeCompletedV1
	default:
		return fmt.Errorf("unsupported subscription stream %q", o.Stream)
	}
	if o.Durable == "" || strings.ContainsAny(o.Durable, ".*/>\\ \t\n\r") {
		return fmt.Errorf("invalid durable name %q", o.Durable)
	}
	if o.Filter != "" && !matchesSubject(o.Filter, subject) {
		return fmt.Errorf("filter %q does not match stream %s", o.Filter, o.Stream)
	}
	if o.Start > StartSequence || (o.Start == StartSequence) != (o.Sequence != 0) {
		return errors.New("invalid subscription start position or sequence")
	}
	return nil
}

func matchesSubject(filter, subject string) bool {
	if filter == "" {
		return true
	}
	pattern, tokens := strings.Split(filter, "."), strings.Split(subject, ".")
	for i, token := range pattern {
		if i >= len(tokens) {
			return false
		}
		if token == ">" {
			return i == len(pattern)-1
		}
		if token != "*" && token != tokens[i] {
			return false
		}
	}
	return len(pattern) == len(tokens)
}

var eventHeaderKeys = [...]string{proto.HeaderEventID, proto.HeaderTraceparent, proto.HeaderTracestate}
