//go:build integration

package integration

import (
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/events"
)

// assertSIPCallIDViewAndHangup checks the leg view's sip_call_id, deletes the
// leg and checks the one on leg.disconnected.
func assertSIPCallIDViewAndHangup(t *testing.T, inst *testInstance, legID, want string) {
	t.Helper()
	var view legView
	decodeJSON(t, httpGet(t, inst.baseURL()+"/v1/legs/"+legID), &view)
	if view.SIPCallID != want {
		t.Errorf("leg view sip_call_id = %q, want %q", view.SIPCallID, want)
	}

	resp := httpDelete(t, inst.baseURL()+"/v1/legs/"+legID)
	resp.Body.Close()
	ev := inst.collector.waitForMatch(t, events.LegDisconnected, func(e events.Event) bool {
		d, ok := e.Data.(*events.LegDisconnectedData)
		return ok && d.LegID == legID
	}, 5*time.Second)
	if got := ev.Data.(*events.LegDisconnectedData).SIPCallID; got != want {
		t.Errorf("leg.disconnected sip_call_id = %q, want %q", got, want)
	}
}

// TestSIPCallID_Inbound pins that an inbound leg reports the INVITE's Call-ID
// on leg.ringing, the leg view and leg.disconnected.
func TestSIPCallID_Inbound(t *testing.T) {
	inst := newTestInstance(t, "sip-callid-in")
	cli := newRawSIPClient(t, "callid-in-ua")

	callID := sendRawInvite(t, cli, inst.sipPort, "callid-in")

	ev := inst.collector.waitForMatch(t, events.LegRinging, func(e events.Event) bool {
		d, ok := e.Data.(*events.LegRingingData)
		return ok && strings.Contains(d.To, "callid-in")
	}, 5*time.Second)
	d := ev.Data.(*events.LegRingingData)

	if d.SIPCallID != callID {
		t.Errorf("leg.ringing sip_call_id = %q, want %q", d.SIPCallID, callID)
	}
	if d.SIPCallID == d.LegID {
		t.Errorf("inbound sip_call_id equals leg_id %q; want the peer's Call-ID", d.LegID)
	}
	assertSIPCallIDViewAndHangup(t, inst, d.LegID, callID)
}

// TestSIPCallID_OutboundIsLegID pins that an outbound INVITE's Call-ID is the
// leg ID, reported on leg.ringing before the answer, on the leg view and on
// leg.disconnected.
func TestSIPCallID_OutboundIsLegID(t *testing.T) {
	inst := newTestInstance(t, "sip-callid-out")
	cli := newRawSIPClient(t, "callid-out-ua")

	cli.sendRegister(t, inst.sipPort, "carol", cli.contactURI("carol"), 600)
	inst.collector.waitForMatch(t, events.SIPRegistrationActive, nil, 1*time.Second)

	createResp := httpPost(t, inst.baseURL()+"/v1/legs", map[string]interface{}{
		"type":   "sip",
		"to":     "sip:carol@vb.test",
		"from":   "support",
		"codecs": []string{"PCMU"},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create leg: %d", createResp.StatusCode)
	}
	var outbound legView
	decodeJSON(t, createResp, &outbound)
	if outbound.SIPCallID != outbound.ID {
		t.Errorf("201 leg view sip_call_id = %q, want leg id %q", outbound.SIPCallID, outbound.ID)
	}

	ev := inst.collector.waitForMatch(t, events.LegRinging, func(e events.Event) bool {
		d, ok := e.Data.(*events.LegRingingData)
		return ok && d.LegID == outbound.ID
	}, 3*time.Second)
	if got := ev.Data.(*events.LegRingingData).SIPCallID; got != outbound.ID {
		t.Errorf("leg.ringing sip_call_id = %q, want leg id %q", got, outbound.ID)
	}

	e := cli.waitInvite(t, 3*time.Second)
	if got := e.req.CallID().Value(); got != outbound.ID {
		t.Errorf("INVITE Call-ID = %q, want leg id %q", got, outbound.ID)
	}
	cli.answerInvite(t, e)
	waitForLegState(t, inst.baseURL(), outbound.ID, "connected", 5*time.Second)

	assertSIPCallIDViewAndHangup(t, inst, outbound.ID, outbound.ID)
}

// waitVSIFrame reads VSI frames until one of type typ satisfies match.
func waitVSIFrame(t *testing.T, conn net.Conn, typ string, match func(wsEventFrame) bool, timeout time.Duration) wsEventFrame {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		f, ok := tryReadWSFrame(conn, time.Until(deadline))
		if !ok {
			t.Fatalf("no %s frame within %s", typ, timeout)
		}
		if f.Type == typ && match(f) {
			return f
		}
	}
}

func vsiLegView(t *testing.T, reqID string, f vsiResultFrame) legView {
	t.Helper()
	if !strings.HasSuffix(f.Type, ".result") {
		t.Fatalf("%s: type = %q (data=%s)", reqID, f.Type, f.Data)
	}
	var v legView
	if err := json.Unmarshal(f.Data, &v); err != nil {
		t.Fatalf("%s: decode leg view: %v", reqID, err)
	}
	return v
}

// TestVSI_SIPCallID pins that VSI carries sip_call_id like REST and webhooks:
// on leg.ringing and leg.disconnected frames and on create_leg / get_leg results.
func TestVSI_SIPCallID(t *testing.T) {
	inst := newTestInstance(t, "vsi-sip-callid")
	cli := newRawSIPClient(t, "vsi-callid-ua")
	cli.sendRegister(t, inst.sipPort, "dave", cli.contactURI("dave"), 600)
	inst.collector.waitForMatch(t, events.SIPRegistrationActive, nil, 1*time.Second)

	conn := dialVSI(t, inst)
	defer conn.Close()
	readWSFrame(t, conn, 5*time.Second) // consume "connected"

	t.Run("inbound", func(t *testing.T) {
		callID := sendRawInvite(t, cli, inst.sipPort, "vsi-callid-in")
		ring := waitVSIFrame(t, conn, "leg.ringing", func(f wsEventFrame) bool { return f.SIPCallID == callID }, 5*time.Second)

		v := vsiLegView(t, "get-in", vsiSend(t, conn, "get_leg", "get-in", map[string]string{"id": ring.LegID}))
		if v.SIPCallID != callID {
			t.Errorf("get_leg sip_call_id = %q, want %q", v.SIPCallID, callID)
		}

		httpDelete(t, inst.baseURL()+"/v1/legs/"+ring.LegID).Body.Close()
		waitVSIFrame(t, conn, "leg.disconnected", func(f wsEventFrame) bool {
			return f.LegID == ring.LegID && f.SIPCallID == callID
		}, 5*time.Second)
	})

	t.Run("outbound", func(t *testing.T) {
		v := vsiLegView(t, "create-out", vsiSend(t, conn, "create_leg", "create-out", map[string]interface{}{
			"type":   "sip",
			"to":     "sip:dave@vb.test",
			"codecs": []string{"PCMU"},
		}))
		if v.SIPCallID != v.ID {
			t.Errorf("create_leg sip_call_id = %q, want leg id %q", v.SIPCallID, v.ID)
		}
		e := cli.waitInvite(t, 3*time.Second)
		if got := e.req.CallID().Value(); got != v.ID {
			t.Errorf("INVITE Call-ID = %q, want leg id %q", got, v.ID)
		}
		cli.answerInvite(t, e)
		waitForLegState(t, inst.baseURL(), v.ID, "connected", 5*time.Second)

		got := vsiLegView(t, "get-out", vsiSend(t, conn, "get_leg", "get-out", map[string]string{"id": v.ID}))
		if got.SIPCallID != v.ID {
			t.Errorf("get_leg sip_call_id = %q, want leg id %q", got.SIPCallID, v.ID)
		}

		httpDelete(t, inst.baseURL()+"/v1/legs/"+v.ID).Body.Close()
		waitVSIFrame(t, conn, "leg.disconnected", func(f wsEventFrame) bool {
			return f.LegID == v.ID && f.SIPCallID == v.ID
		}, 5*time.Second)
	})
}
