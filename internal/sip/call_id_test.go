package sip

import (
	"testing"

	"github.com/emiago/sipgo/sip"
)

func TestAppendCallID(t *testing.T) {
	req := sip.NewRequest(sip.INVITE, sip.Uri{Host: "127.0.0.1"})
	appendCallID(req, "leg-123")
	if c := req.CallID(); c == nil || c.Value() != "leg-123" {
		t.Fatalf("Call-ID = %v, want leg-123", c)
	}
	if n := len(req.GetHeaders("Call-ID")); n != 1 {
		t.Errorf("Call-ID headers = %d, want 1", n)
	}
}

func TestAppendCallID_EmptyLeavesUnset(t *testing.T) {
	req := sip.NewRequest(sip.INVITE, sip.Uri{Host: "127.0.0.1"})
	appendCallID(req, "")
	if c := req.CallID(); c != nil {
		t.Errorf("Call-ID = %q, want none so sipgo generates one", c.Value())
	}
}
