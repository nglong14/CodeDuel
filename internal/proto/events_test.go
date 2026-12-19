package proto

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel/trace"
)

type contractCase struct {
	name                string
	required            []string
	producer            func() Event
	consumer            func(Event) error
	producerDecodedType func() any
	eventID             string
}

func TestEventContractSchemasAcceptCheckedInFixtures(t *testing.T) {
	for _, tc := range contractCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			raw := readFixture(t, tc.name)
			if err := ValidateEvent(tc.name, raw); err != nil {
				t.Fatalf("ValidateEvent: %v", err)
			}
			if got := fixtureValue(t, raw, "event_id"); tc.name == EventJudgeCompletedV1 && got != tc.eventID {
				t.Fatalf("fixture event_id = %v, want %s", got, tc.eventID)
			}
		})
	}
}

func TestProducerEventsValidateAgainstSchemas(t *testing.T) {
	for _, tc := range contractCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			event := tc.producer()
			if event.Name != tc.name {
				t.Fatalf("event name = %q, want %q", event.Name, tc.name)
			}
			if err := ValidateEvent(tc.name, event.Payload); err != nil {
				t.Fatalf("producer payload failed schema: %v", err)
			}
			if event.EventID() != tc.eventID {
				t.Fatalf("event ID = %q, want %q", event.EventID(), tc.eventID)
			}
			if err := tc.consumer(event); err != nil {
				t.Fatalf("producer output failed consumer decode: %v", err)
			}
			decoded, err := DecodeEvent(event)
			if err != nil {
				t.Fatalf("DecodeEvent: %v", err)
			}
			if reflect.TypeOf(decoded) != reflect.TypeOf(tc.producerDecodedType()) {
				t.Fatalf("DecodeEvent returned %T, want %T", decoded, tc.producerDecodedType())
			}
		})
	}
}

func TestConsumerDecodesCheckedInFixtures(t *testing.T) {
	t.Run(EventMatchCreatedV1, func(t *testing.T) {
		raw := readFixture(t, EventMatchCreatedV1)
		data, err := DecodeMatchCreatedV1(Event{Name: EventMatchCreatedV1, Payload: raw})
		if err != nil {
			t.Fatalf("DecodeMatchCreatedV1: %v", err)
		}
		wantDeadline := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
		if data.MatchID != "44444444-4444-4444-4444-444444444444" ||
			data.ProblemID != "55555555-5555-5555-5555-555555555555" ||
			!data.Deadline.Equal(wantDeadline) ||
			!reflect.DeepEqual(data.RecipientIDs, []string{
				"11111111-1111-1111-1111-111111111111",
				"22222222-2222-2222-2222-222222222222",
			}) {
			t.Fatalf("decoded match.created.v1 = %#v", data)
		}
	})

	t.Run(EventSubmissionCreatedV1, func(t *testing.T) {
		raw := readFixture(t, EventSubmissionCreatedV1)
		data, err := DecodeSubmissionCreatedV1(Event{Name: EventSubmissionCreatedV1, Payload: raw})
		if err != nil {
			t.Fatalf("DecodeSubmissionCreatedV1: %v", err)
		}
		if data.SubmissionID != "33333333-3333-3333-3333-333333333333" {
			t.Fatalf("decoded submission.created.v1 = %#v", data)
		}
	})

	t.Run(EventJudgeCompletedV1, func(t *testing.T) {
		raw := readFixture(t, EventJudgeCompletedV1)
		data, err := DecodeJudgeCompletedV1(Event{Name: EventJudgeCompletedV1, Payload: raw})
		if err != nil {
			t.Fatalf("DecodeJudgeCompletedV1: %v", err)
		}
		if data.EventID != "0854737d-2cf8-5eed-b4ae-ac066aeca86d" ||
			data.RecipientID != "11111111-1111-1111-1111-111111111111" ||
			data.RequestID != "77777777-7777-7777-7777-777777777777" ||
			data.SubmissionID != "33333333-3333-3333-3333-333333333333" ||
			data.MatchID != "44444444-4444-4444-4444-444444444444" ||
			data.PlayerID != "11111111-1111-1111-1111-111111111111" ||
			data.Verdict != VerdictPass || data.TestsPassed != 3 || data.TotalTests != 3 ||
			data.WinnerID != "11111111-1111-1111-1111-111111111111" ||
			data.Outcome != OutcomeWin || data.FailureKind != nil {
			t.Fatalf("decoded judge.completed.v1 = %#v", data)
		}
	})
}

func TestEventDecodersRejectMissingRequiredFields(t *testing.T) {
	for _, tc := range contractCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			for _, field := range tc.required {
				t.Run(field, func(t *testing.T) {
					raw := removeField(t, readFixture(t, tc.name), field)
					if err := ValidateEvent(tc.name, raw); err == nil {
						t.Fatal("ValidateEvent returned nil error")
					}
					if err := tc.consumer(Event{Name: tc.name, Payload: raw}); err == nil {
						t.Fatal("consumer decode returned nil error")
					}
				})
			}
		})
	}
}

func TestEventDecodersRejectUnknownVersions(t *testing.T) {
	for _, tc := range contractCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			raw := readFixture(t, tc.name)
			for _, name := range []string{
				strings.TrimSuffix(tc.name, ".v1") + ".v2",
				strings.TrimSuffix(tc.name, ".v1"),
				"unknown.event.v1",
			} {
				event := Event{Name: name, Payload: raw}
				if err := tc.consumer(event); err == nil {
					t.Fatalf("consumer decode accepted version %q", name)
				}
				if _, err := DecodeEvent(event); err == nil {
					t.Fatalf("DecodeEvent accepted version %q", name)
				}
				if err := ValidateEvent(name, raw); err == nil {
					t.Fatalf("ValidateEvent accepted version %q", name)
				}
			}
		})
	}
}

func TestJudgeCompletedSchemaMatchesDecoderValidation(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"empty failure_kind", func(value map[string]any) {
			value["failure_kind"] = ""
		}},
		{"outcome without winner_id", func(value map[string]any) {
			delete(value, "winner_id")
		}},
		{"winner_id without outcome", func(value map[string]any) {
			delete(value, "outcome")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := readFixture(t, EventJudgeCompletedV1)
			var value map[string]any
			if err := json.Unmarshal(raw, &value); err != nil {
				t.Fatalf("decode fixture: %v", err)
			}
			tt.mutate(value)
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatalf("encode fixture: %v", err)
			}
			if err := ValidateEvent(EventJudgeCompletedV1, raw); err == nil {
				t.Fatal("ValidateEvent returned nil error")
			}
			if _, err := DecodeJudgeCompletedV1(Event{Name: EventJudgeCompletedV1, Payload: raw}); err == nil {
				t.Fatal("DecodeJudgeCompletedV1 returned nil error")
			}
		})
	}
}

func TestEventDecodersAcceptAdditiveOptionalFields(t *testing.T) {
	for _, tc := range contractCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			raw := addField(t, readFixture(t, tc.name), "future_optional", map[string]any{
				"enabled": true,
				"count":   7,
			})
			if err := ValidateEvent(tc.name, raw); err != nil {
				t.Fatalf("ValidateEvent: %v", err)
			}
			if err := tc.consumer(Event{Name: tc.name, Payload: raw}); err != nil {
				t.Fatalf("consumer decode: %v", err)
			}
		})
	}
}

func TestEventProducerRejectsInvalidData(t *testing.T) {
	if _, err := EncodeMatchCreatedV1(context.Background(), MatchCreatedV1Data{}); err == nil {
		t.Fatal("EncodeMatchCreatedV1 accepted empty data")
	}
	if _, err := EncodeMatchCreatedV1(context.Background(), MatchCreatedV1Data{
		MatchStartData: MatchStartData{
			MatchID:   "44444444-4444-4444-4444-444444444444",
			ProblemID: "55555555-5555-5555-5555-555555555555",
			Deadline:  time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC),
		},
		RecipientIDs: []string{
			"11111111-1111-1111-1111-111111111111",
			"11111111-1111-1111-1111-111111111111",
		},
	}); err == nil {
		t.Fatal("EncodeMatchCreatedV1 accepted duplicate recipients")
	}
	if _, err := EncodeSubmissionCreatedV1(context.Background(), SubmissionCreatedV1Data{}); err == nil {
		t.Fatal("EncodeSubmissionCreatedV1 accepted empty data")
	}
	if _, err := EncodeJudgeCompletedV1(context.Background(), JudgeCompletedV1Data{}); err == nil {
		t.Fatal("EncodeJudgeCompletedV1 accepted empty data")
	}
}

func TestEventStableRetryIDs(t *testing.T) {
	for _, tc := range contractCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			first := tc.producer()
			second := tc.producer()
			if first.EventID() == "" || first.EventID() != second.EventID() {
				t.Fatalf("retry IDs = (%q, %q), want stable non-empty ID", first.EventID(), second.EventID())
			}
			if string(first.Payload) != string(second.Payload) {
				t.Fatalf("retry payloads differ:\n%s\n%s", first.Payload, second.Payload)
			}
		})
	}

	submissionID := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	recipientID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	data := judgeCompletedFixtureData()
	data.EventID = StableEventID("winner-result", submissionID, recipientID).String()
	first, err := EncodeJudgeCompletedV1(context.Background(), data)
	if err != nil {
		t.Fatalf("EncodeJudgeCompletedV1: %v", err)
	}
	second, err := EncodeJudgeCompletedV1(context.Background(), data)
	if err != nil {
		t.Fatalf("EncodeJudgeCompletedV1 retry: %v", err)
	}
	if first.EventID() != data.EventID || second.EventID() != data.EventID {
		t.Fatalf("retry event IDs = (%q, %q), want %q", first.EventID(), second.EventID(), data.EventID)
	}
}

func TestEventOptionalTraceContext(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		event, err := EncodeMatchCreatedV1(context.Background(), matchCreatedFixtureData())
		if err != nil {
			t.Fatalf("EncodeMatchCreatedV1: %v", err)
		}
		if _, ok := event.Metadata[HeaderTraceparent]; ok {
			t.Fatalf("traceparent unexpectedly present: %#v", event.Metadata)
		}
		if _, ok := event.Metadata[HeaderTracestate]; ok {
			t.Fatalf("tracestate unexpectedly present: %#v", event.Metadata)
		}
		if trace.SpanContextFromContext(event.Context(context.Background())).IsValid() {
			t.Fatal("event without trace metadata produced a valid span context")
		}
	})

	t.Run("present", func(t *testing.T) {
		traceID, err := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
		if err != nil {
			t.Fatal(err)
		}
		spanID, err := trace.SpanIDFromHex("00f067aa0ba902b7")
		if err != nil {
			t.Fatal(err)
		}
		traceState, err := trace.ParseTraceState("vendor=opaque")
		if err != nil {
			t.Fatal(err)
		}
		parent := trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    traceID,
			SpanID:     spanID,
			TraceFlags: trace.FlagsSampled,
			TraceState: traceState,
		})
		ctx := trace.ContextWithSpanContext(context.Background(), parent)

		event, err := EncodeJudgeCompletedV1(ctx, judgeCompletedFixtureData())
		if err != nil {
			t.Fatalf("EncodeJudgeCompletedV1: %v", err)
		}
		if event.Metadata[HeaderTraceparent] != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
			t.Fatalf("traceparent = %q", event.Metadata[HeaderTraceparent])
		}
		if event.Metadata[HeaderTracestate] != "vendor=opaque" {
			t.Fatalf("tracestate = %q", event.Metadata[HeaderTracestate])
		}

		got := trace.SpanContextFromContext(event.Context(context.Background()))
		if !got.IsValid() || !got.IsRemote() ||
			got.TraceID() != traceID || got.SpanID() != spanID || got.TraceState().String() != "vendor=opaque" {
			t.Fatalf("extracted span context = %v", got)
		}
	})

	t.Run("malformed", func(t *testing.T) {
		raw := readFixture(t, EventJudgeCompletedV1)
		event := Event{
			Name:    EventJudgeCompletedV1,
			Payload: raw,
			Metadata: map[string]string{
				HeaderTraceparent: "not-a-traceparent",
				HeaderTracestate:  "invalid",
			},
		}
		if _, err := DecodeJudgeCompletedV1(event); err != nil {
			t.Fatalf("DecodeJudgeCompletedV1: %v", err)
		}
		if trace.SpanContextFromContext(event.Context(context.Background())).IsValid() {
			t.Fatal("malformed trace metadata produced a valid span context")
		}
	})
}

func contractCases(t *testing.T) []contractCase {
	t.Helper()
	return []contractCase{
		{
			name: EventMatchCreatedV1,
			required: []string{
				"match_id", "problem_id", "deadline", "recipient_ids",
			},
			eventID: "44444444-4444-4444-4444-444444444444",
			producer: func() Event {
				event, err := EncodeMatchCreatedV1(context.Background(), matchCreatedFixtureData())
				if err != nil {
					panic(err)
				}
				return event
			},
			consumer: func(event Event) error {
				_, err := DecodeMatchCreatedV1(event)
				return err
			},
			producerDecodedType: func() any { return MatchCreatedV1Data{} },
		},
		{
			name:     EventSubmissionCreatedV1,
			required: []string{"submission_id"},
			eventID:  "33333333-3333-3333-3333-333333333333",
			producer: func() Event {
				event, err := EncodeSubmissionCreatedV1(context.Background(), SubmissionCreatedV1Data{
					SubmissionID: "33333333-3333-3333-3333-333333333333",
				})
				if err != nil {
					panic(err)
				}
				return event
			},
			consumer: func(event Event) error {
				_, err := DecodeSubmissionCreatedV1(event)
				return err
			},
			producerDecodedType: func() any { return SubmissionCreatedV1Data{} },
		},
		{
			name: EventJudgeCompletedV1,
			required: []string{
				"event_id", "recipient_id", "request_id", "submission_id", "match_id",
				"player_id", "verdict", "tests_passed", "total_tests", "failure_kind",
			},
			eventID: "0854737d-2cf8-5eed-b4ae-ac066aeca86d",
			producer: func() Event {
				event, err := EncodeJudgeCompletedV1(context.Background(), judgeCompletedFixtureData())
				if err != nil {
					panic(err)
				}
				return event
			},
			consumer: func(event Event) error {
				_, err := DecodeJudgeCompletedV1(event)
				return err
			},
			producerDecodedType: func() any { return JudgeCompletedV1Data{} },
		},
	}
}

func matchCreatedFixtureData() MatchCreatedV1Data {
	return MatchCreatedV1Data{
		MatchStartData: MatchStartData{
			MatchID:   "44444444-4444-4444-4444-444444444444",
			ProblemID: "55555555-5555-5555-5555-555555555555",
			Deadline:  time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC),
		},
		RecipientIDs: []string{
			"11111111-1111-1111-1111-111111111111",
			"22222222-2222-2222-2222-222222222222",
		},
	}
}

func judgeCompletedFixtureData() JudgeCompletedV1Data {
	return JudgeCompletedV1Data{
		ResultData: ResultData{
			EventID:      "0854737d-2cf8-5eed-b4ae-ac066aeca86d",
			RequestID:    "77777777-7777-7777-7777-777777777777",
			SubmissionID: "33333333-3333-3333-3333-333333333333",
			MatchID:      "44444444-4444-4444-4444-444444444444",
			PlayerID:     "11111111-1111-1111-1111-111111111111",
			Verdict:      VerdictPass,
			TestsPassed:  3,
			TotalTests:   3,
			WinnerID:     "11111111-1111-1111-1111-111111111111",
			Outcome:      OutcomeWin,
		},
		RecipientID: "11111111-1111-1111-1111-111111111111",
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", name+".json"))
	if err != nil {
		t.Fatalf("read %s fixture: %v", name, err)
	}
	return raw
}

func fixtureValue(t *testing.T, raw []byte, field string) any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	return value[field]
}

func removeField(t *testing.T, raw []byte, field string) []byte {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	delete(value, field)
	updated, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	return updated
}

func addField(t *testing.T, raw []byte, field string, value any) []byte {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	object[field] = value
	updated, err := json.Marshal(object)
	if err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	return updated
}
