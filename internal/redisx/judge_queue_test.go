package redisx

import (
	"testing"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

func TestDecodeJudgeJob(t *testing.T) {
	submissionID := uuid.New()
	tests := []struct {
		name   string
		values map[string]any
		valid  bool
	}{
		{
			name: "valid",
			values: map[string]any{
				"schema_version": "1",
				"submission_id":  submissionID.String(),
			},
			valid: true,
		},
		{
			name: "unknown field",
			values: map[string]any{
				"schema_version": "1",
				"submission_id":  submissionID.String(),
				"extra":          "value",
			},
		},
		{
			name: "invalid version",
			values: map[string]any{
				"schema_version": "3",
				"submission_id":  submissionID.String(),
			},
		},
		{
			name: "traced job",
			values: map[string]any{
				"schema_version": "2",
				"submission_id":  submissionID.String(),
				"traceparent":    "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
			},
			valid: true,
		},
		{
			name: "traced job with malformed metadata",
			values: map[string]any{
				"schema_version": "2",
				"submission_id":  submissionID.String(),
				"traceparent":    42,
			},
			valid: true,
		},
		{
			name: "invalid submission ID",
			values: map[string]any{
				"schema_version": "1",
				"submission_id":  "not-a-uuid",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job := decodeJudgeJob(redis.XMessage{ID: "1-0", Values: tt.values})
			if tt.valid {
				if job.DecodeErr != nil || job.SubmissionID != submissionID {
					t.Fatalf("decoded job = %#v", job)
				}
				traceparent, _ := tt.values["traceparent"].(string)
				if job.Trace.Get("traceparent") != traceparent {
					t.Fatalf("decoded traceparent = %q, want %q", job.Trace.Get("traceparent"), traceparent)
				}
				return
			}
			if job.DecodeErr == nil {
				t.Fatalf("decoded job = %#v, want error", job)
			}
			if job.DeliveryID != "1-0" {
				t.Fatalf("entry ID = %q, want 1-0", job.DeliveryID)
			}
		})
	}
}
