package app

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/nglong14/CodeDuel/internal/config"
)

func TestTelemetryScrape(t *testing.T) {
	tel, err := StartTelemetry(t.Context(), config.TelemetryConfig{MetricsAddr: "127.0.0.1:0"}, "gateway", slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := tel.Close(); err != nil {
			t.Error(err)
		}
	})
	counter, err := tel.metrics.Meter("test").Int64Counter("codeduel_test_events")
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(t.Context(), 1)
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+tel.server.Addr+"/metrics", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("metrics scrape status %s, read error %v", response.Status, err)
	}
	for _, want := range []string{"go_goroutines", "process_start_time_seconds", "codeduel_test_events_total 1", `service_name="codeduel-gateway"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics missing %q", want)
		}
	}
}
