package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/nglong14/CodeDuel/internal/proto"
)

const (
	SubmissionDeadLetterSubject = "submission.created.v1.dlq"
	HeaderSourceStream          = "CodeDuel-Source-Stream"
	HeaderSourceSequence        = "CodeDuel-Source-Sequence"
	HeaderDeliveryCount         = "CodeDuel-Delivery-Count"
	HeaderOriginalEventID       = "CodeDuel-Original-Event-Id"
)

type maxDeliveryAdvisory struct {
	Stream   string `json:"stream"`
	Consumer string `json:"consumer"`
	Sequence uint64 `json:"stream_seq"`
	Attempts uint64 `json:"deliveries"`
}

var errInvalidAdvisory = errors.New("invalid max-delivery advisory")

// OnDeadLetter runs after DLQ persistence and before source deletion. It may
// be called more than once when a transfer is interrupted.
type OnDeadLetter func(context.Context, proto.Event) error

// RunDeadLetters transfers exhausted submission jobs until ctx is canceled
// or the consumer fails. A failed transfer is delayed so other advisories
// can still make progress.
func (b *JetStream) RunDeadLetters(ctx context.Context, handle OnDeadLetter) error {
	for {
		msg, err := b.next(ctx, b.advisory)
		if err != nil {
			return err
		}
		if err := b.moveDeadLetter(ctx, msg.Data(), handle); err != nil {
			if errors.Is(err, errInvalidAdvisory) {
				if ackErr := msg.DoubleAck(ctx); ackErr != nil {
					return fmt.Errorf("acknowledge invalid max-delivery advisory: %w", ackErr)
				}
				slog.Warn("discarded invalid max-delivery advisory", "error", err)
				continue
			}
			if stopped := b.check(ctx); stopped != nil {
				return stopped
			}
			if nakErr := msg.NakWithDelay(time.Second); nakErr != nil {
				return errors.Join(err, nakErr)
			}
			slog.WarnContext(ctx, "retrying failed dead-letter transfer", "err", err)
			continue
		}
		if err := msg.DoubleAck(ctx); err != nil {
			return fmt.Errorf("acknowledge max-delivery advisory: %w", err)
		}
	}
}

func (b *JetStream) moveDeadLetter(ctx context.Context, payload []byte, handle OnDeadLetter) error {
	var advisory maxDeliveryAdvisory
	if err := json.Unmarshal(payload, &advisory); err != nil {
		return fmt.Errorf("%w: decode payload: %w", errInvalidAdvisory, err)
	}
	if advisory.Stream != b.stream(Submissions) || advisory.Consumer != workDurable || advisory.Sequence == 0 || advisory.Attempts == 0 {
		return fmt.Errorf("%w: unexpected fields: %+v", errInvalidAdvisory, advisory)
	}
	job, err := b.jobs.GetMsg(ctx, advisory.Sequence)
	if errors.Is(err, jetstream.ErrMsgNotFound) {
		// A previous handler may have completed the transfer before acking
		// the advisory, or a late submission acknowledgment removed the job.
		return nil
	}
	if err != nil {
		return fmt.Errorf("read exhausted submission %d: %w", advisory.Sequence, err)
	}
	if err := b.publishDeadLetter(ctx, advisory, job); err != nil {
		return err
	}
	if handle != nil {
		event := proto.Event{Name: proto.EventSubmissionCreatedV1, Payload: job.Data, Metadata: readEventHeaders(job.Header)}
		event.Metadata[HeaderSourceSequence] = strconv.FormatUint(advisory.Sequence, 10)
		if err := handle(event.Context(ctx), event); err != nil {
			return fmt.Errorf("handle exhausted submission %d: %w", advisory.Sequence, err)
		}
	}
	if err := b.jobs.DeleteMsg(ctx, advisory.Sequence); err != nil && !errors.Is(err, jetstream.ErrMsgNotFound) {
		return fmt.Errorf("delete exhausted submission %d: %w", advisory.Sequence, err)
	}
	return nil
}

func (b *JetStream) publishDeadLetter(ctx context.Context, advisory maxDeliveryAdvisory, job *jetstream.RawStreamMsg) error {
	sequence := strconv.FormatUint(advisory.Sequence, 10)
	msg := nats.NewMsg(b.subject(SubmissionDeadLetterSubject))
	msg.Data = job.Data
	msg.Header.Set(proto.HeaderEventID, advisory.Stream+":"+sequence)
	msg.Header.Set(HeaderSourceStream, advisory.Stream)
	msg.Header.Set(HeaderSourceSequence, sequence)
	msg.Header.Set(HeaderDeliveryCount, strconv.FormatUint(advisory.Attempts, 10))
	if id := headerValue(job.Header, proto.HeaderEventID); id != "" {
		msg.Header.Set(HeaderOriginalEventID, id)
	}
	for _, key := range []string{proto.HeaderTraceparent, proto.HeaderTracestate} {
		if value := headerValue(job.Header, key); value != "" {
			msg.Header.Set(key, value)
		}
	}
	if _, err := b.js.PublishMsg(ctx, msg, jetstream.WithExpectStream(b.stream(deadLetterStream))); err != nil {
		return fmt.Errorf("publish dead letter for submission %s: %w", sequence, err)
	}
	return nil
}
