//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"

	"github.com/VoiceBlender/voiceblender/internal/config"
	sipmod "github.com/VoiceBlender/voiceblender/internal/sip"
)

// takeOver has c send a target refresh (re-INVITE or UPDATE) on a dialog it
// did not set up, as a peer taking over a call does. from and to are the
// dialog's headers seen from the peer, target is VoiceBlender's Contact.
func (c *rawSIPClient) takeOver(t *testing.T, method sip.RequestMethod, target sip.Uri, from sip.FromHeader, to sip.ToHeader, callID string, contact sip.Uri) *sip.Response {
	t.Helper()
	fromHdr := &sip.FromHeader{DisplayName: from.DisplayName, Address: from.Address, Params: from.Params.Clone()}
	toHdr := &sip.ToHeader{DisplayName: to.DisplayName, Address: to.Address, Params: to.Params.Clone()}
	cid := sip.CallIDHeader(callID)
	cseq := nextInDialogCSeq()

	req := sip.NewRequest(method, target)
	req.AppendHeader(fromHdr)
	req.AppendHeader(toHdr)
	req.AppendHeader(&cid)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	req.AppendHeader(&sip.ContactHeader{Address: contact})
	if method == sip.INVITE {
		req.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
		req.SetBody(c.audioSDP(sipmod.DirSendRecv))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := c.client.Do(ctx, req)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	if method == sip.INVITE && res.IsSuccess() {
		ack := sip.NewRequest(sip.ACK, target)
		ack.AppendHeader(sip.HeaderClone(fromHdr))
		ack.AppendHeader(sip.HeaderClone(toHdr))
		ack.AppendHeader(sip.HeaderClone(&cid))
		ack.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: sip.ACK})
		if err := c.client.WriteRequest(ack); err != nil {
			t.Fatalf("ACK: %v", err)
		}
	}
	return res
}

func (c *rawSIPClient) waitBye(t *testing.T, timeout time.Duration) *sip.Request {
	t.Helper()
	select {
	case req := <-c.byes:
		return req
	case <-time.After(timeout):
		t.Fatalf("no BYE reached %s:%d", c.host, c.port)
		return nil
	}
}

func (c *rawSIPClient) expectNoBye(t *testing.T) {
	t.Helper()
	select {
	case req := <-c.byes:
		t.Errorf("BYE reached the old target %s:%d: %s", c.host, c.port, req.Recipient.String())
	default:
	}
}

// TestTargetRefresh_OutboundBYEFollowsTakeOver: VoiceBlender calls peer A;
// peer B takes the dialog over with a re-INVITE or UPDATE carrying its own
// Contact. VoiceBlender's BYE must reach B, not A (RFC 3261 §12.2).
func TestTargetRefresh_OutboundBYEFollowsTakeOver(t *testing.T) {
	for _, method := range []sip.RequestMethod{sip.INVITE, sip.UPDATE} {
		t.Run(string(method), func(t *testing.T) {
			inst := newTestInstance(t, "refresh-out-"+string(method))
			peerA := newRawSIPClient(t, "peer-a")
			peerB := newRawSIPClient(t, "peer-b")

			legID, inv, okRes := dialRawWithSessionTimer(t, inst, peerA, "")
			res := peerB.takeOver(t, method, inv.req.Contact().Address, okRes.To().AsFrom(), inv.req.From().AsTo(),
				inv.req.CallID().Value(), sip.Uri{Scheme: "sip", User: "alice", Host: peerB.host, Port: peerB.port})
			if res.StatusCode != sip.StatusOK {
				t.Fatalf("%s from peer B answered %d, want 200", method, res.StatusCode)
			}

			hangup(t, inst, legID)
			bye := peerB.waitBye(t, 5*time.Second)
			if bye.Recipient.Port != peerB.port {
				t.Errorf("BYE Request-URI = %s, want peer B's Contact", bye.Recipient.String())
			}
			peerA.expectNoBye(t)
		})
	}
}

// TestTargetRefresh_InboundBYEFollowsTakeOver is the same with VoiceBlender
// as the UAS of a call it answered.
func TestTargetRefresh_InboundBYEFollowsTakeOver(t *testing.T) {
	inst := newTestInstance(t, "refresh-in")
	peerB := newRawSIPClient(t, "peer-b")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	recipient := sip.Uri{Scheme: "sip", User: "500", Host: "127.0.0.1", Port: inst.sipPort}
	dialog, inbound := answerInboundCall(t, ctx, inst, recipient, inboundOffer())
	if err := dialog.Ack(ctx); err != nil {
		t.Fatalf("ACK: %v", err)
	}
	waitForLegState(t, inst.baseURL(), inbound.ID, "connected", 5*time.Second)

	res := peerB.takeOver(t, sip.INVITE, dialog.InviteResponse.Contact().Address, *dialog.InviteRequest.From(), *dialog.InviteResponse.To(),
		dialog.InviteRequest.CallID().Value(), sip.Uri{Scheme: "sip", User: "caller", Host: peerB.host, Port: peerB.port})
	if res.StatusCode != sip.StatusOK {
		t.Fatalf("re-INVITE from peer B answered %d, want 200", res.StatusCode)
	}

	hangup(t, inst, inbound.ID)
	bye := peerB.waitBye(t, 5*time.Second)
	if bye.Recipient.Port != peerB.port {
		t.Errorf("BYE Request-URI = %s, want peer B's Contact", bye.Recipient.String())
	}
}

// TestTargetRefresh_OutboundProxyWithoutRecordRoute: a call placed through an
// outbound proxy that does not Record-Route. The far end's Contact is a port
// nobody listens on, so the BYE only arrives if it still goes to the proxy.
func TestTargetRefresh_OutboundProxyWithoutRecordRoute(t *testing.T) {
	inst := newTestInstance(t, "refresh-proxy")
	proxy := newRawSIPClient(t, "proxy")
	calleePort := blackholePort(t)

	createResp := httpPost(t, inst.baseURL()+"/v1/legs", map[string]interface{}{
		"type":           "sip",
		"to":             fmt.Sprintf("sip:bob@127.0.0.1:%d", calleePort),
		"outbound_proxy": fmt.Sprintf("sip:%s:%d", proxy.host, proxy.port),
		"codecs":         []string{"PCMU"},
	})
	if createResp.StatusCode != http.StatusCreated {
		t.Fatalf("create leg: unexpected status %d", createResp.StatusCode)
	}
	var outbound legView
	decodeJSON(t, createResp, &outbound)

	inv := proxy.waitInvite(t, 5*time.Second)
	res := sip.NewResponseFromRequest(inv.req, sip.StatusOK, "OK", proxy.audioSDP(sipmod.DirSendRecv))
	res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	res.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: "sip", User: "bob", Host: "127.0.0.1", Port: calleePort}})
	if err := inv.tx.Respond(res); err != nil {
		t.Fatalf("respond 200: %v", err)
	}
	close(inv.done)
	waitForLegState(t, inst.baseURL(), outbound.ID, "connected", 5*time.Second)

	hangup(t, inst, outbound.ID)
	bye := proxy.waitBye(t, 5*time.Second)
	if bye.Recipient.Port != calleePort {
		t.Errorf("BYE Request-URI = %s, want the far end's Contact", bye.Recipient.String())
	}
	if rt := bye.GetHeaders("Route"); len(rt) != 0 {
		t.Errorf("BYE Route = %v, want none with an empty route set", rt)
	}
}

// TestTargetRefresh_SourceSocketFollowsTakeOver: with SIP_USE_SOURCE_SOCKET
// the BYE goes to the socket the take-over came from, even though B's
// Contact names an address nobody listens on.
func TestTargetRefresh_SourceSocketFollowsTakeOver(t *testing.T) {
	inst := newTestInstanceWithOpts(t, "refresh-source-socket", func(c *config.Config) { c.SIPUseSourceSocket = true })
	peerA := newRawSIPClient(t, "peer-a")
	peerB := newRawSIPClient(t, "peer-b")

	legID, inv, okRes := dialRawWithSessionTimer(t, inst, peerA, "")
	unreachable := sip.Uri{Scheme: "sip", User: "alice", Host: "192.0.2.10", Port: 5060}
	res := peerB.takeOver(t, sip.INVITE, inv.req.Contact().Address, okRes.To().AsFrom(), inv.req.From().AsTo(),
		inv.req.CallID().Value(), unreachable)
	if res.StatusCode != sip.StatusOK {
		t.Fatalf("re-INVITE from peer B answered %d, want 200", res.StatusCode)
	}

	hangup(t, inst, legID)
	bye := peerB.waitBye(t, 5*time.Second)
	if bye.Recipient.Host != unreachable.Host {
		t.Errorf("BYE Request-URI = %s, want B's Contact %s", bye.Recipient.String(), unreachable.String())
	}
	peerA.expectNoBye(t)
}
