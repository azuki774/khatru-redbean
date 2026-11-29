package relay

import (
	"context"
	"errors"
	"testing"

	"github.com/azuki774/khatru-redbean/internal/nostr"
	"github.com/azuki774/khatru-redbean/internal/storage"
	"go.opentelemetry.io/otel/codes"
)

// A storage error must reach the caller (which fails only the individual
// request) instead of any process-level exit path. These tests pin that the
// telemetry wrappers propagate errors and record them on spans and metrics.

func TestQueryOperationReturnsStorageErrorToCaller(t *testing.T) {
	telemetry, recorder := testRelayTelemetry(t)
	storageErr := errors.New("connection refused")

	query := telemetry.queryOperation(func(context.Context, nostr.Filter) (chan *nostr.Event, error) {
		return nil, storageErr
	})
	events, err := query(context.Background(), nostr.Filter{})
	if !errors.Is(err, storageErr) {
		t.Fatalf("queryOperation() error = %v, want %v", err, storageErr)
	}
	if events != nil {
		t.Error("queryOperation() returned a channel along with an error")
	}

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(spans))
	}
	if spans[0].Status().Code != codes.Error {
		t.Error("failed query did not record an error status")
	}
}

func TestWriteOperationPreservesStorageError(t *testing.T) {
	storageErr := errors.New("connection refused")
	telemetry, recorder := testRelayTelemetry(t)

	operation := telemetry.writeOperation("replace_event", func(context.Context, *nostr.Event) (storage.WriteOutcome, error) {
		return storage.WriteStored, storageErr
	})
	outcome, err := operation(context.Background(), &nostr.Event{Kind: 30001})
	if !errors.Is(err, storageErr) {
		t.Fatalf("writeOperation() error = %v, want %v", err, storageErr)
	}
	if outcome != storage.WriteStored {
		t.Errorf("writeOperation() outcome = %q, want %q", outcome, storage.WriteStored)
	}

	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("ended spans = %d, want 1", len(spans))
	}
	if spans[0].Status().Code != codes.Error {
		t.Error("failed write did not record an error status")
	}
	if _, ok := attributeValue(spans[0], "nostr.persistence.outcome"); ok {
		t.Error("failed write recorded a persistence outcome")
	}
}

func TestWriteOperationReportsActualOutcome(t *testing.T) {
	tests := []struct {
		name    string
		outcome storage.WriteOutcome
	}{
		{name: "stored", outcome: storage.WriteStored},
		{name: "duplicate", outcome: storage.WriteDuplicate},
		{name: "superseded", outcome: storage.WriteSuperseded},
		{name: "not stored", outcome: storage.WriteNotStored},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			telemetry, recorder, reader := newTestTelemetry(t)

			operation := telemetry.writeOperation("save_event", func(context.Context, *nostr.Event) (storage.WriteOutcome, error) {
				return tt.outcome, nil
			})

			outcome, err := operation(context.Background(), &nostr.Event{Kind: 1})
			if err != nil {
				t.Fatalf("writeOperation() error = %v, want nil", err)
			}
			if outcome != tt.outcome {
				t.Errorf("writeOperation() outcome = %q, want %q", outcome, tt.outcome)
			}

			spans := recorder.Ended()
			if len(spans) != 1 {
				t.Fatalf("ended spans = %d, want 1", len(spans))
			}
			if spans[0].Status().Code == codes.Error {
				t.Error("write outcome without error recorded an error status")
			}
			if value, ok := attributeValue(spans[0], "nostr.persistence.outcome"); !ok || value.AsString() != string(tt.outcome) {
				t.Errorf("nostr.persistence.outcome = %v (present=%v), want %q", value.AsString(), ok, tt.outcome)
			}

			rm := collectMetrics(t, reader)
			if count, ok := sumInt64(rm, "nostr.relay.db.operations"); !ok || count != 1 {
				t.Errorf("nostr.relay.db.operations = %d (present=%v), want 1", count, ok)
			}
			if count, ok := histogramCount(rm, "db.client.operation.duration"); !ok || count != 1 {
				t.Errorf("db.client.operation.duration count = %d (present=%v), want 1", count, ok)
			}
		})
	}
}
