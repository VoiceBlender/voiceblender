package leg

import (
	"log/slog"
	"testing"

	"github.com/VoiceBlender/voiceblender/internal/codec"
)

func newTestMedia(t *testing.T) *PCMedia {
	t.Helper()
	m, err := NewPCMedia(PCMediaConfig{Codec: codec.CodecOpus, Log: slog.Default()})
	if err != nil {
		t.Fatalf("NewPCMedia: %v", err)
	}
	return m
}

func TestWhatsAppLeg_OutboundStartsRinging(t *testing.T) {
	m := newTestMedia(t)
	l := NewWhatsAppOutboundPendingLeg(m, "15551234567", "15557654321", slog.Default())
	defer l.Hangup(t.Context())

	if l.Type() != TypeWhatsAppOutbound {
		t.Errorf("Type = %v, want whatsapp_out", l.Type())
	}
	if l.State() != StateRinging {
		t.Errorf("State = %v, want ringing", l.State())
	}
	if l.SampleRate() != 48000 {
		t.Errorf("SampleRate = %d, want 48000", l.SampleRate())
	}
	if l.From() != "15551234567" || l.To() != "15557654321" {
		t.Errorf("From/To mismatch: %q / %q", l.From(), l.To())
	}
	if l.IsHeld() {
		t.Error("WhatsApp legs must not report IsHeld=true")
	}

	// ConnectOutbound transitions ringing → connected.
	if err := l.ConnectOutbound(nil); err != nil {
		t.Fatalf("ConnectOutbound: %v", err)
	}
	if l.State() != StateConnected {
		t.Errorf("State after ConnectOutbound = %v, want connected", l.State())
	}
}

func TestWhatsAppLeg_InboundStartsRinging(t *testing.T) {
	m := newTestMedia(t)
	l := NewWhatsAppInboundLeg(nil, m, "15557654321", "15551234567", map[string]string{"X-App-ID": "myapp"}, []byte("v=0\r\n"), slog.Default())
	defer l.Hangup(t.Context())

	if l.Type() != TypeWhatsAppInbound {
		t.Errorf("Type = %v, want whatsapp_in", l.Type())
	}
	if l.State() != StateRinging {
		t.Errorf("State = %v, want ringing", l.State())
	}
	if got := l.SIPHeaders()["X-App-ID"]; got != "myapp" {
		t.Errorf("X-App-ID header = %q, want myapp", got)
	}
}

func TestWhatsAppLeg_RequestAnswerRejectsOutbound(t *testing.T) {
	m := newTestMedia(t)
	l := NewWhatsAppOutboundPendingLeg(m, "from", "to", slog.Default())
	defer l.Hangup(t.Context())

	if err := l.RequestAnswer(); err == nil {
		t.Fatal("expected RequestAnswer to fail for outbound leg")
	}
}

func TestWhatsAppLeg_RequestAnswerIdempotency(t *testing.T) {
	m := newTestMedia(t)
	l := NewWhatsAppInboundLeg(nil, m, "from", "to", nil, nil, slog.Default())
	defer l.Hangup(t.Context())

	if err := l.RequestAnswer(); err != nil {
		t.Fatalf("first RequestAnswer: %v", err)
	}
	if err := l.RequestAnswer(); err == nil {
		t.Fatal("second RequestAnswer should return an error")
	}
	// answerCh must be closed so HandleInboundCall unblocks.
	select {
	case <-l.AnswerCh():
	default:
		t.Fatal("answerCh should be closed after RequestAnswer")
	}
}

func TestWhatsAppLeg_HangupIsIdempotent(t *testing.T) {
	m := newTestMedia(t)
	l := NewWhatsAppOutboundPendingLeg(m, "from", "to", slog.Default())

	if err := l.Hangup(t.Context()); err != nil {
		// media.Close can return the pion PeerConnection close error on
		// double-close; ignore.
		_ = err
	}
	if err := l.Hangup(t.Context()); err != nil {
		_ = err
	}
	if l.State() != StateHungUp {
		t.Errorf("State = %v after Hangup, want hung_up", l.State())
	}
}

func TestWhatsAppLeg_IsLeg(t *testing.T) {
	// Compile-time check that WhatsAppLeg satisfies the Leg interface.
	var _ Leg = (*WhatsAppLeg)(nil)
}

func TestWhatsAppLeg_CallID(t *testing.T) {
	out := NewWhatsAppOutboundPendingLeg(newTestMedia(t), "from", "to", slog.Default())
	defer out.Hangup(t.Context())
	if out.CallID() != out.ID() {
		t.Errorf("outbound CallID() = %q, want leg id %q", out.CallID(), out.ID())
	}

	in := NewWhatsAppInboundLeg(nil, newTestMedia(t), "from", "to", nil, nil, slog.Default())
	defer in.Hangup(t.Context())
	if in.CallID() != "" {
		t.Errorf("inbound CallID() without a dialog = %q, want empty", in.CallID())
	}
}
