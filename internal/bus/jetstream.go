package bus

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/nglong14/CodeDuel/internal/proto"
)

const (
	workDurable      = "judge"
	advisoryStream   = "SUBMISSION_ADVISORIES"
	advisoryDurable  = "dead-letter"
	deadLetterStream = "SUBMISSION_DLQ"

	streamMaxAge   = 24 * time.Hour
	streamMaxMsgs  = 100_000
	streamMaxBytes = 256 * 1024 * 1024
)

// JetStreamOptions controls broker delivery limits when creating the submission
// durable or explicitly updating it with ConfigureWorkQueue.
type JetStreamOptions struct {
	// WorkAckWait defaults to two minutes. Set it above the expected processing window.
	WorkAckWait time.Duration
	// WorkMaxDeliver defaults to five, independent of PostgreSQL judge attempts.
	WorkMaxDeliver int
}

func (o JetStreamOptions) withDefaults() (JetStreamOptions, error) {
	if o.WorkAckWait < 0 || o.WorkMaxDeliver < 0 {
		return JetStreamOptions{}, errors.New("submission acknowledgment window and delivery limit cannot be negative")
	}
	if o.WorkAckWait == 0 {
		o.WorkAckWait = defaultWorkAckWait
	}
	if o.WorkMaxDeliver == 0 {
		o.WorkMaxDeliver = defaultWorkMaxDeliver
	}
	return o, nil
}

// JetStream owns a broker connection and the readers opened on it. Close
// stops local operations and leaves streams, pending deliveries, and durables
// on the broker.
type JetStream struct {
	conn      *nats.Conn
	js        jetstream.JetStream
	namespace string
	closed    context.Context
	cancel    context.CancelFunc

	work     jetstream.Consumer
	advisory jetstream.Consumer
	jobs     jetstream.Stream
}

var (
	_ Publisher  = (*JetStream)(nil)
	_ Subscriber = (*JetStream)(nil)
	_ WorkQueue  = (*JetStream)(nil)
)

// OpenIsolatedJetStream prefixes every stream and subject with namespace, so
// that tests can share a broker.
func OpenIsolatedJetStream(ctx context.Context, url string, options JetStreamOptions, namespace string) (*JetStream, error) {
	return openJetStream(ctx, url, options, namespace)
}

// OpenJetStream connects to NATS and provisions the CodeDuel streams and shared
// consumers. Options set the submission limits when creating the durable.
// Reopening binds to the existing consumers and preserves their settings.
func OpenJetStream(ctx context.Context, url string, options JetStreamOptions) (*JetStream, error) {
	return openJetStream(ctx, url, options, "")
}

func openJetStream(ctx context.Context, url string, options JetStreamOptions, namespace string) (*JetStream, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	options, err := options.withDefaults()
	if err != nil {
		return nil, err
	}
	timeout := nats.DefaultTimeout
	if deadline, ok := ctx.Deadline(); ok {
		timeout = min(timeout, time.Until(deadline))
	}
	// The default gives up after about two minutes and never reconnects.
	conn, err := nats.Connect(url, nats.Timeout(timeout), nats.MaxReconnects(-1))
	if err != nil {
		return nil, fmt.Errorf("connect to NATS: %w", err)
	}
	js, err := jetstream.New(conn)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("initialize JetStream: %w", err)
	}
	closed, cancel := context.WithCancel(context.Background())
	b := &JetStream{conn: conn, js: js, namespace: namespace, closed: closed, cancel: cancel}
	if err := b.provision(ctx, options); err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

func (b *JetStream) Close() {
	b.cancel()
	b.conn.Close()
}

func (b *JetStream) stream(name string) string {
	if b.namespace == "" {
		return name
	}
	return b.namespace + "_" + name
}

func (b *JetStream) subject(subject string) string {
	if b.namespace == "" || subject == "" {
		return subject
	}
	return b.namespace + "." + subject
}

func (b *JetStream) advisorySubject() string {
	return "$JS.EVENT.ADVISORY.CONSUMER.MAX_DELIVERIES." + b.stream(Submissions) + "." + workDurable
}

func (b *JetStream) provision(ctx context.Context, options JetStreamOptions) error {
	limitsStream := func(name, subject string) jetstream.StreamConfig {
		return jetstream.StreamConfig{
			Name: b.stream(name), Subjects: []string{b.subject(subject)},
			Storage: jetstream.FileStorage, Retention: jetstream.LimitsPolicy,
			MaxAge: streamMaxAge, MaxMsgs: streamMaxMsgs, MaxBytes: streamMaxBytes,
			Discard: jetstream.DiscardOld, Duplicates: dedupWindow,
		}
	}
	configs := []jetstream.StreamConfig{
		{
			// Queued jobs never expire, and an exhausted one is only recovered
			// through its advisory, so advisories are never aged out or dropped.
			// The retained jobs they refer to bound their number.
			Name: b.stream(advisoryStream), Subjects: []string{b.advisorySubject()},
			Storage: jetstream.FileStorage, Retention: jetstream.WorkQueuePolicy,
			MaxMsgs: -1, MaxBytes: -1,
		},
		limitsStream(deadLetterStream, SubmissionDeadLetterSubject),
		limitsStream(MatchEvents, proto.EventMatchCreatedV1),
		limitsStream(UserEvents, proto.EventJudgeCompletedV1),
		{
			// Queued jobs never expire. A full stream rejects publishes, which
			// stay in the submission outbox until capacity returns.
			Name: b.stream(Submissions), Subjects: []string{b.subject(proto.EventSubmissionCreatedV1)},
			Storage: jetstream.FileStorage, Retention: jetstream.WorkQueuePolicy,
			MaxMsgs: streamMaxMsgs, MaxBytes: streamMaxBytes,
			Discard: jetstream.DiscardNew, Duplicates: dedupWindow,
		},
	}
	for _, config := range configs {
		stream, err := b.js.CreateOrUpdateStream(ctx, config)
		if err != nil {
			return fmt.Errorf("provision stream %s: %w", config.Name, err)
		}
		if config.Name == b.stream(Submissions) {
			b.jobs = stream
		}
	}
	advisory, err := b.openDurable(ctx, b.stream(advisoryStream), jetstream.ConsumerConfig{
		Durable: advisoryDurable, AckPolicy: jetstream.AckExplicitPolicy, AckWait: eventAckWait,
		FilterSubject: b.advisorySubject(), MaxDeliver: -1,
	})
	if err != nil {
		return fmt.Errorf("provision max-delivery advisory consumer: %w", err)
	}
	b.advisory = advisory
	b.work, err = b.openDurable(ctx, b.stream(Submissions), jetstream.ConsumerConfig{
		Durable: workDurable, AckPolicy: jetstream.AckExplicitPolicy,
		FilterSubject: b.subject(proto.EventSubmissionCreatedV1),
		AckWait:       options.WorkAckWait, MaxDeliver: options.WorkMaxDeliver,
	})
	if err != nil {
		return fmt.Errorf("provision submission consumer: %w", err)
	}
	return nil
}

// ValidateWorkLease checks the live durable, whose settings can predate this process.
func (b *JetStream) ValidateWorkLease(ctx context.Context, lease time.Duration) error {
	info, err := b.work.Info(ctx)
	if err != nil {
		return fmt.Errorf("read submission consumer configuration: %w", err)
	}
	cfg := info.Config
	if cfg.MaxDeliver <= 0 {
		return errors.New("submission consumer must have a finite delivery limit")
	}
	waits := cfg.BackOff
	if len(waits) == 0 {
		waits = []time.Duration{cfg.AckWait}
	}
	for _, wait := range waits {
		if wait <= lease {
			return fmt.Errorf("submission consumer acknowledgment window %s must exceed judge lease %s", wait, lease)
		}
	}
	return nil
}

// ConfigureWorkQueue explicitly updates the shared submission durable's
// delivery limits. It applies a fixed acknowledgment window and preserves the
// durable's position. A zero option selects the corresponding default.
func (b *JetStream) ConfigureWorkQueue(ctx context.Context, options JetStreamOptions) error {
	if err := b.check(ctx); err != nil {
		return err
	}
	options, err := options.withDefaults()
	if err != nil {
		return err
	}
	info, err := b.work.Info(ctx)
	if err != nil {
		return fmt.Errorf("read submission consumer configuration: %w", err)
	}
	config := info.Config
	config.AckWait = options.WorkAckWait
	config.BackOff = nil // BackOff overrides AckWait.
	config.MaxDeliver = options.WorkMaxDeliver
	if _, err := b.jobs.UpdateConsumer(ctx, config); err != nil {
		return fmt.Errorf("update submission consumer limits: %w", err)
	}
	return nil
}

func (b *JetStream) Publish(ctx context.Context, subject string, event proto.Event) error {
	_, _, err := b.PublishWithSequence(ctx, subject, event)
	return err
}

func (b *JetStream) PublishWithSequence(ctx context.Context, subject string, event proto.Event) (uint64, bool, error) {
	if err := b.check(ctx); err != nil {
		return 0, false, err
	}
	stream, err := publishStream(subject, event)
	if err != nil {
		return 0, false, err
	}
	msg := nats.NewMsg(b.subject(subject))
	msg.Data = event.Payload
	for _, key := range eventHeaderKeys {
		if value := event.Metadata[key]; value != "" {
			msg.Header.Set(key, value)
		}
	}
	ack, err := b.js.PublishMsg(ctx, msg, jetstream.WithExpectStream(b.stream(stream)))
	if err != nil {
		return 0, false, fmt.Errorf("publish %s: %w", subject, err)
	}
	return ack.Sequence, ack.Duplicate, nil
}

func (b *JetStream) Subscribe(ctx context.Context, o SubscriptionOptions) (Receiver, error) {
	if err := b.check(ctx); err != nil {
		return nil, err
	}
	if err := o.validate(); err != nil {
		return nil, err
	}
	config := jetstream.ConsumerConfig{
		Durable: o.Durable, FilterSubject: b.subject(o.Filter), AckPolicy: jetstream.AckExplicitPolicy,
		AckWait: eventAckWait, MaxDeliver: -1,
	}
	switch o.Start {
	case StartNew:
		config.DeliverPolicy = jetstream.DeliverNewPolicy
	case StartSequence:
		config.DeliverPolicy = jetstream.DeliverByStartSequencePolicy
		config.OptStartSeq = o.Sequence
	}
	consumer, err := b.openDurable(ctx, b.stream(o.Stream), config)
	if err != nil {
		return nil, err
	}
	return jetStreamReceiver{bus: b, consumer: consumer}, nil
}

func (b *JetStream) openDurable(ctx context.Context, stream string, config jetstream.ConsumerConfig) (jetstream.Consumer, error) {
	consumer, err := b.js.Consumer(ctx, stream, config.Durable)
	if errors.Is(err, jetstream.ErrConsumerNotFound) {
		consumer, err = b.js.CreateConsumer(ctx, stream, config)
		if errors.Is(err, jetstream.ErrConsumerExists) {
			// Another client created the durable while this client was opening it.
			consumer, err = b.js.Consumer(ctx, stream, config.Durable)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open durable %s on %s: %w", config.Durable, stream, err)
	}
	current := consumer.CachedInfo().Config
	if current.FilterSubject != config.FilterSubject || len(current.FilterSubjects) != 0 || current.AckPolicy != config.AckPolicy {
		return nil, fmt.Errorf("durable %s on %s has incompatible filter or acknowledgment policy", config.Durable, stream)
	}
	return consumer, nil
}

func (b *JetStream) Worker() Receiver {
	return jetStreamReceiver{bus: b, consumer: b.work}
}

type jetStreamReceiver struct {
	bus      *JetStream
	consumer jetstream.Consumer
}

func (r jetStreamReceiver) Receive(ctx context.Context) (Delivery, error) {
	msg, err := r.bus.next(ctx, r.consumer)
	if err != nil {
		return Delivery{}, err
	}
	meta, err := msg.Metadata()
	if err != nil {
		return Delivery{}, fmt.Errorf("read delivery metadata: %w", err)
	}
	subject := msg.Subject()
	if r.bus.namespace != "" {
		subject = strings.TrimPrefix(subject, r.bus.namespace+".")
	}
	event := proto.Event{Name: subject, Payload: msg.Data(), Metadata: readEventHeaders(msg.Headers())}
	return Delivery{
		Subject: subject, Event: event, Attempt: meta.NumDelivered, Sequence: meta.Sequence.Stream,
		ack: func(ctx context.Context) error {
			if err := r.bus.check(ctx); err != nil {
				return err
			}
			return msg.DoubleAck(ctx)
		},
		retry: func(ctx context.Context, delay time.Duration) error {
			if err := r.bus.check(ctx); err != nil {
				return err
			}
			if delay > 0 {
				return msg.NakWithDelay(delay)
			}
			return msg.Nak()
		},
	}, nil
}

func (b *JetStream) check(ctx context.Context) error {
	if b.closed.Err() != nil {
		return ErrClosed
	}
	return ctx.Err()
}

func (b *JetStream) next(ctx context.Context, consumer jetstream.Consumer) (jetstream.Msg, error) {
	if err := b.check(ctx); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(b.closed, cancel)
	defer stop()
	for {
		// Bound how long the server can keep an abandoned pull request.
		pull, cancelPull := context.WithTimeout(ctx, 2*time.Second)
		deadline, _ := pull.Deadline()
		msg, err := consumer.Next(jetstream.FetchContext(pull))
		cancelPull()
		if err == nil {
			return msg, nil
		}
		if stopped := b.check(ctx); stopped != nil {
			return nil, stopped
		}
		// The client can observe an elapsed deadline before the context
		// timer runs and report it as an invalid fetch option.
		if errors.Is(err, jetstream.ErrInvalidOption) && !time.Now().Before(deadline) {
			continue
		}
		if !errors.Is(err, nats.ErrTimeout) && !errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("receive JetStream delivery: %w", err)
		}
	}
}

func readEventHeaders(headers nats.Header) map[string]string {
	metadata := make(map[string]string, len(eventHeaderKeys))
	for _, key := range eventHeaderKeys {
		if value := headerValue(headers, key); value != "" {
			metadata[key] = value
		}
	}
	return metadata
}

func headerValue(headers nats.Header, key string) string {
	if value := headers.Get(key); value != "" {
		return value
	}
	for name, values := range headers {
		if strings.EqualFold(key, name) && len(values) > 0 && values[0] != "" {
			return values[0]
		}
	}
	return ""
}
