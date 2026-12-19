package proto

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.opentelemetry.io/otel/propagation"

	"github.com/nglong14/CodeDuel/internal/telemetry"
)

// Versioned broker event names. A breaking payload or semantics change requires
// a new name such as match.created.v2; additive optional fields stay in v1.
const (
	EventMatchCreatedV1      = "match.created.v1"
	EventSubmissionCreatedV1 = "submission.created.v1"
	EventJudgeCompletedV1    = "judge.completed.v1"
)

// Transport metadata keys shared by the event contracts. The event ID is the
// stable logical ID for retries. Trace keys use W3C Trace Context names.
const (
	HeaderEventID     = "Nats-Msg-Id"
	HeaderTraceparent = "traceparent"
	HeaderTracestate  = "tracestate"
)

//go:embed schemas/*.json
var eventSchemaFiles embed.FS

var (
	eventSchemasOnce sync.Once
	eventSchemas     map[string]*jsonschema.Schema
	eventSchemasErr  error
)

// Event is a versioned broker message. Payload is UTF-8 JSON validated against
// the schema for Name; Metadata carries transport headers without modifying the
// JSON contract.
type Event struct {
	Name     string
	Payload  []byte
	Metadata map[string]string
}

// EventID returns the stable logical event ID carried in transport metadata.
func (e Event) EventID() string {
	return e.Metadata[HeaderEventID]
}

// Context extracts optional trace context from transport metadata.
func (e Event) Context(ctx context.Context) context.Context {
	if len(e.Metadata) == 0 {
		return ctx
	}
	return telemetry.Extract(ctx, propagation.MapCarrier(e.Metadata))
}

// MatchCreatedV1Data reuses the match_start fields and adds the recipient list.
type MatchCreatedV1Data struct {
	MatchStartData
	RecipientIDs []string `json:"recipient_ids"`
}

// Validate checks the required fields and cross-field invariants.
func (d MatchCreatedV1Data) Validate() error {
	if _, err := parseEventUUID("match_id", d.MatchID); err != nil {
		return err
	}
	if _, err := parseEventUUID("problem_id", d.ProblemID); err != nil {
		return err
	}
	if d.Deadline.IsZero() {
		return errors.New("deadline is required")
	}
	if len(d.RecipientIDs) != 2 {
		return errors.New("recipient_ids must contain two players")
	}
	recipients := [2]uuid.UUID{}
	for index, raw := range d.RecipientIDs {
		recipientID, err := parseEventUUID(fmt.Sprintf("recipient_ids[%d]", index), raw)
		if err != nil {
			return err
		}
		if index == 1 && recipientID == recipients[0] {
			return errors.New("recipient_ids must be distinct")
		}
		recipients[index] = recipientID
	}
	return nil
}

// SubmissionCreatedV1Data reuses the Judge job's submission-ID payload.
type SubmissionCreatedV1Data struct {
	SubmissionID string `json:"submission_id"`
}

// Validate checks the required submission identifier.
func (d SubmissionCreatedV1Data) Validate() error {
	_, err := parseEventUUID("submission_id", d.SubmissionID)
	return err
}

// JudgeCompletedV1Data reuses the existing result payload and adds the target
// recipient. Judge and Reaper emit one message per recipient.
type JudgeCompletedV1Data struct {
	ResultData
	RecipientID string `json:"recipient_id"`
}

// Validate checks the required result fields and cross-field invariants.
func (d JudgeCompletedV1Data) Validate() error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{"event_id", d.EventID},
		{"recipient_id", d.RecipientID},
		{"request_id", d.RequestID},
		{"submission_id", d.SubmissionID},
		{"match_id", d.MatchID},
		{"player_id", d.PlayerID},
	} {
		if _, err := parseEventUUID(field.name, field.value); err != nil {
			return err
		}
	}
	switch d.Verdict {
	case VerdictPass, VerdictFail, VerdictError, VerdictTimeout, VerdictFailed:
	default:
		return fmt.Errorf("invalid verdict %q", d.Verdict)
	}
	if d.TestsPassed < 0 || d.TotalTests < 0 || d.TestsPassed > d.TotalTests {
		return errors.New("invalid tests_passed or total_tests")
	}
	if d.FailureKind != nil && *d.FailureKind == "" {
		return errors.New("failure_kind must be non-empty or null")
	}
	if d.WinnerID != "" {
		if _, err := parseEventUUID("winner_id", d.WinnerID); err != nil {
			return err
		}
		if d.Outcome != OutcomeWin && d.Outcome != OutcomeLoss {
			return errors.New("outcome must be win or loss when winner_id is present")
		}
	} else if d.Outcome != "" {
		return errors.New("outcome requires winner_id")
	}
	return nil
}

// EncodeMatchCreatedV1 validates producer output against the v1 schema and
// attaches the stable match ID plus optional trace metadata.
func EncodeMatchCreatedV1(ctx context.Context, data MatchCreatedV1Data) (Event, error) {
	if err := data.Validate(); err != nil {
		return Event{}, fmt.Errorf("encode %s: %w", EventMatchCreatedV1, err)
	}
	return encodeEvent(ctx, EventMatchCreatedV1, data, data.MatchID)
}

// EncodeSubmissionCreatedV1 validates producer output against the v1 schema and
// attaches the stable submission ID plus optional trace metadata.
func EncodeSubmissionCreatedV1(ctx context.Context, data SubmissionCreatedV1Data) (Event, error) {
	if err := data.Validate(); err != nil {
		return Event{}, fmt.Errorf("encode %s: %w", EventSubmissionCreatedV1, err)
	}
	return encodeEvent(ctx, EventSubmissionCreatedV1, data, data.SubmissionID)
}

// EncodeJudgeCompletedV1 validates producer output against the v1 schema and
// attaches the stable per-recipient event ID plus optional trace metadata.
func EncodeJudgeCompletedV1(ctx context.Context, data JudgeCompletedV1Data) (Event, error) {
	if err := data.Validate(); err != nil {
		return Event{}, fmt.Errorf("encode %s: %w", EventJudgeCompletedV1, err)
	}
	return encodeEvent(ctx, EventJudgeCompletedV1, data, data.EventID)
}

// DecodeMatchCreatedV1 validates and decodes a consumer event, ignoring
// additive optional fields it does not know about.
func DecodeMatchCreatedV1(event Event) (MatchCreatedV1Data, error) {
	return decodeEventPayload(event, EventMatchCreatedV1, MatchCreatedV1Data.Validate)
}

// DecodeSubmissionCreatedV1 validates and decodes a consumer event, ignoring
// additive optional fields it does not know about.
func DecodeSubmissionCreatedV1(event Event) (SubmissionCreatedV1Data, error) {
	return decodeEventPayload(event, EventSubmissionCreatedV1, SubmissionCreatedV1Data.Validate)
}

// DecodeJudgeCompletedV1 validates and decodes a consumer event, ignoring
// additive optional fields it does not know about.
func DecodeJudgeCompletedV1(event Event) (JudgeCompletedV1Data, error) {
	return decodeEventPayload(event, EventJudgeCompletedV1, JudgeCompletedV1Data.Validate)
}

// DecodeEvent dispatches on the versioned event name and rejects unknown versions.
func DecodeEvent(event Event) (any, error) {
	switch event.Name {
	case EventMatchCreatedV1:
		return DecodeMatchCreatedV1(event)
	case EventSubmissionCreatedV1:
		return DecodeSubmissionCreatedV1(event)
	case EventJudgeCompletedV1:
		return DecodeJudgeCompletedV1(event)
	default:
		return nil, fmt.Errorf("decode event: unsupported event version %q", event.Name)
	}
}

// ValidateEvent validates a JSON payload against the checked-in schema for a
// known versioned event name.
func ValidateEvent(name string, payload []byte) error {
	schema, err := eventSchema(name)
	if err != nil {
		return err
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("validate %s: invalid JSON: %w", name, err)
	}
	if err := schema.Validate(instance); err != nil {
		return fmt.Errorf("validate %s: %w", name, err)
	}
	return nil
}

func encodeEvent(ctx context.Context, name string, data any, eventID string) (Event, error) {
	payload, err := json.Marshal(data)
	if err != nil {
		return Event{}, fmt.Errorf("encode %s: %w", name, err)
	}
	if err := ValidateEvent(name, payload); err != nil {
		return Event{}, fmt.Errorf("encode %s: %w", name, err)
	}
	metadata := map[string]string{HeaderEventID: eventID}
	for key, value := range telemetry.Inject(ctx) {
		if key == HeaderTraceparent || key == HeaderTracestate {
			metadata[key] = value
		}
	}
	return Event{Name: name, Payload: payload, Metadata: metadata}, nil
}

func decodeEventPayload[T any](event Event, wantName string, validate func(T) error) (T, error) {
	var zero T
	if event.Name != wantName {
		return zero, fmt.Errorf("decode %s: unexpected event %q", wantName, event.Name)
	}
	if err := ValidateEvent(wantName, event.Payload); err != nil {
		return zero, err
	}
	decoder := json.NewDecoder(bytes.NewReader(event.Payload))
	var data T
	if err := decoder.Decode(&data); err != nil {
		return zero, fmt.Errorf("decode %s: %w", wantName, err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return zero, fmt.Errorf("decode %s: unexpected trailing data", wantName)
	}
	if err := validate(data); err != nil {
		return zero, fmt.Errorf("decode %s: %w", wantName, err)
	}
	return data, nil
}

func eventSchema(name string) (*jsonschema.Schema, error) {
	eventSchemasOnce.Do(func() {
		eventSchemas = make(map[string]*jsonschema.Schema, 3)
		for _, eventName := range []string{
			EventMatchCreatedV1,
			EventSubmissionCreatedV1,
			EventJudgeCompletedV1,
		} {
			raw, err := eventSchemaFiles.ReadFile("schemas/" + eventName + ".schema.json")
			if err != nil {
				eventSchemasErr = fmt.Errorf("load %s schema: %w", eventName, err)
				return
			}
			document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			if err != nil {
				eventSchemasErr = fmt.Errorf("parse %s schema: %w", eventName, err)
				return
			}
			compiler := jsonschema.NewCompiler()
			compiler.AssertFormat()
			resource := eventName + ".schema.json"
			if err := compiler.AddResource(resource, document); err != nil {
				eventSchemasErr = fmt.Errorf("add %s schema: %w", eventName, err)
				return
			}
			schema, err := compiler.Compile(resource)
			if err != nil {
				eventSchemasErr = fmt.Errorf("compile %s schema: %w", eventName, err)
				return
			}
			eventSchemas[eventName] = schema
		}
	})
	if eventSchemasErr != nil {
		return nil, eventSchemasErr
	}
	schema, ok := eventSchemas[name]
	if !ok {
		return nil, fmt.Errorf("unsupported event version %q", name)
	}
	return schema, nil
}

func parseEventUUID(field, raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%s must be a non-nil UUID", field)
	}
	return id, nil
}
