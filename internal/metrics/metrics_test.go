package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/VoiceBlender/voiceblender/internal/events"
)

func TestNew(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)
	if c == nil {
		t.Fatal("expected non-nil collector")
	}
}

func TestHandler_ReturnsMetrics(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)

	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "voiceblender_active_legs") {
		t.Error("missing voiceblender_active_legs metric")
	}
	if !strings.Contains(body, "voiceblender_active_rooms") {
		t.Error("missing voiceblender_active_rooms metric")
	}
}

func TestMetrics_LegRinging(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)

	bus.Publish(events.LegRinging, &events.LegRingingData{
		LegScope: events.LegScope{LegID: "leg-1"},
		URI:      "sip:alice@example.com",
	})

	body := getMetrics(t, c)
	if !strings.Contains(body, `voiceblender_legs_total{state="ringing",type="sip_outbound"} 1`) {
		t.Error("expected sip_outbound ringing counter")
	}
}

func TestMetrics_LegRinging_Inbound(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)

	bus.Publish(events.LegRinging, &events.LegRingingData{
		LegScope: events.LegScope{LegID: "leg-1"},
		From:     "alice",
		To:       "bob",
	})

	body := getMetrics(t, c)
	if !strings.Contains(body, `voiceblender_legs_total{state="ringing",type="sip_inbound"} 1`) {
		t.Error("expected sip_inbound ringing counter")
	}
}

func TestMetrics_LegConnected(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)

	bus.Publish(events.LegConnected, &events.LegConnectedData{
		LegScope: events.LegScope{LegID: "leg-1"},
		LegType:  "sip_inbound",
	})

	body := getMetrics(t, c)
	if !strings.Contains(body, `voiceblender_legs_total{state="connected",type="sip_inbound"} 1`) {
		t.Error("expected connected counter")
	}
}

func TestMetrics_LegDisconnected(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)

	// First ringing to set leg type
	bus.Publish(events.LegRinging, &events.LegRingingData{
		LegScope: events.LegScope{LegID: "leg-1"},
		From:     "alice",
	})

	bus.Publish(events.LegDisconnected, &events.LegDisconnectedData{
		LegScope: events.LegScope{LegID: "leg-1"},
		CDR: events.CallCDR{
			Reason:           "remote_bye",
			DurationTotal:    30.5,
			DurationAnswered: 25.0,
		},
	})

	body := getMetrics(t, c)
	if !strings.Contains(body, `voiceblender_disconnect_reasons_total{reason="remote_bye",type="sip_inbound"} 1`) {
		t.Error("expected disconnect reason counter")
	}
	if !strings.Contains(body, `voiceblender_legs_total{state="disconnected",type="sip_inbound"} 1`) {
		t.Error("expected disconnected counter")
	}
}

func TestMetrics_RoomCreatedDeleted(t *testing.T) {
	bus := events.NewBus("test")
	c := New(bus)

	bus.Publish(events.RoomCreated, &events.RoomCreatedData{RoomScope: events.RoomScope{RoomID: "r1"}})
	bus.Publish(events.RoomCreated, &events.RoomCreatedData{RoomScope: events.RoomScope{RoomID: "r2"}})
	bus.Publish(events.RoomDeleted, &events.RoomDeletedData{RoomScope: events.RoomScope{RoomID: "r1"}})

	body := getMetrics(t, c)
	if !strings.Contains(body, "voiceblender_active_rooms 1") {
		t.Errorf("expected active_rooms=1, body:\n%s", body)
	}
}

func TestMetrics_WebhookEgressCounters(t *testing.T) {
	c := New(events.NewBus("test"))

	c.OnWebhookEnqueued()
	c.OnWebhookEnqueued()
	c.OnWebhookDropped()
	c.OnWebhookDelivered("success")
	c.OnWebhookDelivered("exhausted")
	c.OnWebhookDelivered("exhausted")
	c.ObserveVSIDropped()

	body := getMetrics(t, c)
	for _, want := range []string{
		"voiceblender_webhook_enqueued_total 2",
		"voiceblender_webhook_dropped_total 1",
		`voiceblender_webhook_deliveries_total{outcome="success"} 1`,
		`voiceblender_webhook_deliveries_total{outcome="exhausted"} 2`,
		"voiceblender_vsi_events_dropped_total 1",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q, body:\n%s", want, body)
		}
	}
}

func TestMetrics_EgressCountersRegisteredAtZero(t *testing.T) {
	c := New(events.NewBus("test"))

	body := getMetrics(t, c)
	for _, want := range []string{
		"voiceblender_webhook_enqueued_total 0",
		"voiceblender_webhook_dropped_total 0",
		"voiceblender_vsi_events_dropped_total 0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q, body:\n%s", want, body)
		}
	}
}

func getMetrics(t *testing.T, c *Collector) string {
	t.Helper()
	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return rec.Body.String()
}

// TestAudioFilterMetrics covers the two filter signals: a counter for filters
// dropped from a requested chain, and gauges that read the denoise pool at
// scrape time rather than tracking leg lifecycle separately.
func TestAudioFilterMetrics(t *testing.T) {
	c := New(events.NewBus("test"))

	// The gauges report zero at rest. The counter is a CounterVec, so it
	// carries no series until a label combination is first used.
	body := scrape(t, c)
	for _, want := range []string{
		"voiceblender_audio_denoise_streams 0",
		"voiceblender_audio_denoise_instances 0",
		"voiceblender_audio_denoise_gtcrn_streams 0",
		"voiceblender_audio_denoise_gtcrn_instances 0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metric %q missing from a fresh collector", want)
		}
	}
	if strings.Contains(body, "voiceblender_audio_filters_unavailable_total{") {
		t.Error("the drop counter should carry no series before anything is dropped")
	}
	t.Log("denoise gauges zero at rest; drop counter has no series yet")

	c.FilterUnavailable("denoise")
	c.FilterUnavailable("denoise")
	c.FilterUnavailable("bandpass")
	body = scrape(t, c)
	if !strings.Contains(body, `voiceblender_audio_filters_unavailable_total{filter="denoise"} 2`) {
		t.Errorf("denoise drop count not recorded:\n%s", filterLines(body, "unavailable"))
	}
	if !strings.Contains(body, `voiceblender_audio_filters_unavailable_total{filter="bandpass"} 1`) {
		t.Errorf("bandpass drop count not recorded:\n%s", filterLines(body, "unavailable"))
	}
	t.Log(filterLines(body, "unavailable"))

	// The gauges read whatever source is installed, at scrape time.
	c.SetDenoiseStatsSource(func() (int, int) { return 7, 2 })
	body = scrape(t, c)
	if !strings.Contains(body, "voiceblender_audio_denoise_streams 7") ||
		!strings.Contains(body, "voiceblender_audio_denoise_instances 2") {
		t.Errorf("gauges did not follow the installed source:\n%s", filterLines(body, "denoise"))
	}
	t.Log(filterLines(body, "denoise"))

	// A nil source must not clear a working one.
	c.SetDenoiseStatsSource(nil)
	if !strings.Contains(scrape(t, c), "voiceblender_audio_denoise_streams 7") {
		t.Error("a nil source should be ignored, not installed")
	}

	// The gtcrn pool has its own source and gauges, independent of rnnoise's.
	c.SetDenoiseGTCRNStatsSource(func() (int, int) { return 3, 5 })
	body = scrape(t, c)
	if !strings.Contains(body, "voiceblender_audio_denoise_gtcrn_streams 3") ||
		!strings.Contains(body, "voiceblender_audio_denoise_gtcrn_instances 5") {
		t.Errorf("gtcrn gauges did not follow their source:\n%s", filterLines(body, "gtcrn"))
	}
	if !strings.Contains(body, "voiceblender_audio_denoise_streams 7") {
		t.Error("installing the gtcrn source must not affect the rnnoise gauges")
	}
}

// TestVoxlockMetrics: the voxlock gauges and GPU counters read zero at rest
// and follow their source, independent of the denoisers'.
func TestVoxlockMetrics(t *testing.T) {
	c := New(events.NewBus("test"))
	body := scrape(t, c)
	for _, want := range []string{
		"voiceblender_audio_voxlock_streams 0",
		"voiceblender_audio_voxlock_instances 0",
		"voiceblender_audio_voxlock_gpu_streams 0",
		"voiceblender_audio_voxlock_gpu_passes_total 0",
		"voiceblender_audio_voxlock_gpu_failed_passes_total 0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metric %q missing from a fresh collector", want)
		}
	}
	c.SetVoxlockStatsSource(func() VoxlockStats {
		return VoxlockStats{Streams: 9, Instances: 11, GPUStreams: 6, GPUPasses: 1234, GPUFailed: 2}
	})
	c.SetVoxlockStatsSource(nil)
	body = scrape(t, c)
	for _, want := range []string{
		"voiceblender_audio_voxlock_streams 9",
		"voiceblender_audio_voxlock_instances 11",
		"voiceblender_audio_voxlock_gpu_streams 6",
		"voiceblender_audio_voxlock_gpu_passes_total 1234",
		"voiceblender_audio_voxlock_gpu_failed_passes_total 2",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metric %q did not follow the source:\n%s", want, filterLines(body, "voxlock"))
		}
	}
	if !strings.Contains(body, "voiceblender_audio_denoise_streams 0") {
		t.Error("the voxlock source must not affect the denoise gauges")
	}
}

func filterLines(body, substr string) string {
	var out []string
	for _, ln := range strings.Split(body, "\n") {
		if strings.Contains(ln, substr) && !strings.HasPrefix(ln, "#") {
			out = append(out, ln)
		}
	}
	return strings.Join(out, "\n")
}

func TestInstanceStatusGauges(t *testing.T) {
	c := New(events.NewBus("test"))
	body := getMetrics(t, c)
	if !strings.Contains(body, `voiceblender_instance_status{status="ready"} 0`) || !strings.Contains(body, "voiceblender_draining 0") {
		t.Fatalf("gauges without a source:\n%s", body)
	}

	status := "ready"
	c.SetInstanceStatusSource(func() string { return status })
	body = getMetrics(t, c)
	for _, want := range []string{
		`voiceblender_instance_status{status="ready"} 1`,
		`voiceblender_instance_status{status="draining"} 0`,
		"voiceblender_draining 0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("ready: missing %q", want)
		}
	}

	for _, st := range []string{"draining", "drained"} {
		status = st
		body = getMetrics(t, c)
		for _, want := range []string{
			`voiceblender_instance_status{status="` + st + `"} 1`,
			`voiceblender_instance_status{status="ready"} 0`,
			"voiceblender_draining 1",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", st, want)
			}
		}
	}
}
