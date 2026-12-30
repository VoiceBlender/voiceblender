package leg

import (
	"log/slog"
	"testing"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"

	"github.com/VoiceBlender/voiceblender/internal/codec"
	sipmod "github.com/VoiceBlender/voiceblender/internal/sip"
)

// The API can answer as soon as leg.ringing is out, which may be before the
// call's goroutine waits for the answer.
func TestSignalAnswerBeforeAnybodyWaits(t *testing.T) {
	req := sip.NewRequest(sip.INVITE, sip.Uri{User: "a", Host: "127.0.0.1"})
	d := &sipgo.DialogServerSession{Dialog: sipgo.Dialog{InviteRequest: req}}
	d.Init()
	l := NewSIPInboundLeg(&sipmod.InboundCall{Dialog: d, Request: req}, &sipmod.Engine{}, slog.New(slog.DiscardHandler))
	t.Cleanup(l.cancel)
	l.SignalAnswer(codec.CodecUnknown)
	l.SignalAnswer(codec.CodecUnknown) // must not block
	select {
	case <-l.AnswerCh():
	default:
		t.Fatal("the answer is lost")
	}
}
