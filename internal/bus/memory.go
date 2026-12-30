package bus

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/nglong14/CodeDuel/internal/proto"
)

// Memory is a service-free bus for tests. Advance drives its acknowledgment
// deadlines and deduplication window. Events are retained for the lifetime of
// the bus, and deliveries may be retried indefinitely.
type Memory struct {
	mu      sync.Mutex
	now     time.Time
	changed chan struct{}
	closed  bool
	streams map[string]*memoryStream
}

type seenEvent struct {
	sequence uint64
	expiry   time.Time
}

type memoryStream struct {
	sequence uint64
	records  []memoryRecord
	seen     map[string]seenEvent
	readers  map[string]*memoryReader
}

type memoryRecord struct {
	sequence uint64
	event    proto.Event
}

type memoryReader struct {
	bus     *Memory
	stream  *memoryStream
	filter  string
	work    bool
	next    uint64
	pending map[uint64]memoryAttempt
}

type memoryAttempt struct {
	number   uint64
	deadline time.Time
}

var (
	_ Publisher  = (*Memory)(nil)
	_ Subscriber = (*Memory)(nil)
	_ WorkQueue  = (*Memory)(nil)
)

func NewMemory() *Memory {
	m := &Memory{changed: make(chan struct{}), streams: make(map[string]*memoryStream)}
	for _, name := range []string{Submissions, MatchEvents, UserEvents} {
		m.streams[name] = &memoryStream{
			seen: make(map[string]seenEvent), readers: make(map[string]*memoryReader),
		}
	}
	jobs := m.streams[Submissions]
	jobs.readers[workDurable] = &memoryReader{
		bus: m, stream: jobs, work: true, next: 1, pending: make(map[uint64]memoryAttempt),
	}
	return m
}

// Close wakes blocked receivers and stops further operations.
func (m *Memory) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.changed)
	}
}

// Advance moves the test clock forward and wakes receivers waiting for retry.
func (m *Memory) Advance(delta time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || delta <= 0 {
		return
	}
	m.now = m.now.Add(delta)
	for _, stream := range m.streams {
		for id, seen := range stream.seen {
			if !m.now.Before(seen.expiry) {
				delete(stream.seen, id)
			}
		}
	}
	m.signal()
}

func (m *Memory) Publish(ctx context.Context, subject string, event proto.Event) error {
	_, _, err := m.PublishWithSequence(ctx, subject, event)
	return err
}

func (m *Memory) PublishWithSequence(ctx context.Context, subject string, event proto.Event) (uint64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(ctx); err != nil {
		return 0, false, err
	}
	name, err := publishStream(subject, event)
	if err != nil {
		return 0, false, err
	}
	stream := m.streams[name]
	if id := event.EventID(); id != "" {
		if seen, duplicate := stream.seen[id]; duplicate {
			return seen.sequence, true, nil
		}
		stream.seen[id] = seenEvent{sequence: stream.sequence + 1, expiry: m.now.Add(dedupWindow)}
	}
	stream.sequence++
	stream.records = append(stream.records, memoryRecord{sequence: stream.sequence, event: copyEvent(event)})
	m.signal()
	return stream.sequence, false, nil
}

func (m *Memory) Subscribe(ctx context.Context, o SubscriptionOptions) (Receiver, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.check(ctx); err != nil {
		return nil, err
	}
	if err := o.validate(); err != nil {
		return nil, err
	}
	stream := m.streams[o.Stream]
	if reader := stream.readers[o.Durable]; reader != nil {
		if reader.filter != o.Filter {
			return nil, fmt.Errorf("durable %s on %s has incompatible filter", o.Durable, o.Stream)
		}
		return reader, nil
	}
	reader := &memoryReader{
		bus: m, stream: stream, filter: o.Filter, next: 1, pending: make(map[uint64]memoryAttempt),
	}
	switch o.Start {
	case StartNew:
		reader.next = stream.sequence + 1
	case StartSequence:
		reader.next = o.Sequence
	}
	stream.readers[o.Durable] = reader
	return reader, nil
}

func (m *Memory) Worker() Receiver {
	// The submission reader is set once at construction.
	return m.streams[Submissions].readers[workDurable]
}

func (m *Memory) check(ctx context.Context) error {
	if m.closed {
		return ErrClosed
	}
	return ctx.Err()
}

func (m *Memory) signal() {
	close(m.changed)
	m.changed = make(chan struct{})
}

func (r *memoryReader) Receive(ctx context.Context) (Delivery, error) {
	for {
		r.bus.mu.Lock()
		if err := r.bus.check(ctx); err != nil {
			r.bus.mu.Unlock()
			return Delivery{}, err
		}
		delivery, ok := r.take()
		changed := r.bus.changed
		r.bus.mu.Unlock()
		if ok {
			return delivery, nil
		}
		select {
		case <-ctx.Done():
			return Delivery{}, ctx.Err()
		case <-changed:
		}
	}
}

func (r *memoryReader) take() (Delivery, bool) {
	for _, record := range r.stream.records {
		attempt, pending := r.pending[record.sequence]
		if pending {
			if r.bus.now.Before(attempt.deadline) {
				continue
			}
		} else {
			if record.sequence < r.next || !matchesSubject(r.filter, record.event.Name) {
				continue
			}
			r.next = record.sequence + 1
		}
		attempt.number++
		wait := eventAckWait
		if r.work {
			wait = defaultWorkAckWait
		}
		attempt.deadline = r.bus.now.Add(wait)
		r.pending[record.sequence] = attempt
		return r.delivery(record, attempt.number), true
	}
	return Delivery{}, false
}

func (r *memoryReader) delivery(record memoryRecord, attempt uint64) Delivery {
	settled := false
	settle := func(ctx context.Context, retry bool, delay time.Duration) error {
		r.bus.mu.Lock()
		defer r.bus.mu.Unlock()
		if err := r.bus.check(ctx); err != nil {
			return err
		}
		if settled {
			return errors.New("delivery already settled")
		}
		settled = true
		pending, exists := r.pending[record.sequence]
		if !exists {
			return nil
		}
		if retry {
			if pending.number == attempt {
				pending.deadline = r.bus.now.Add(delay)
				r.pending[record.sequence] = pending
			}
		} else {
			delete(r.pending, record.sequence)
			if r.work {
				r.stream.records = slices.DeleteFunc(r.stream.records, func(queued memoryRecord) bool {
					return queued.sequence == record.sequence
				})
			}
		}
		r.bus.signal()
		return nil
	}
	return Delivery{
		Subject: record.event.Name, Event: copyEvent(record.event), Attempt: attempt, Sequence: record.sequence,
		ack:   func(ctx context.Context) error { return settle(ctx, false, 0) },
		retry: func(ctx context.Context, delay time.Duration) error { return settle(ctx, true, delay) },
	}
}

func copyEvent(event proto.Event) proto.Event {
	metadata := make(map[string]string, len(eventHeaderKeys))
	for _, key := range eventHeaderKeys {
		if value := event.Metadata[key]; value != "" {
			metadata[key] = value
		}
	}
	return proto.Event{Name: event.Name, Payload: bytes.Clone(event.Payload), Metadata: metadata}
}
