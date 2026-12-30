package sip

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/codec"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/emiago/sipgo/siptest"
)

// peerRequester stands in for the network: it records every request the
// engine sends and answers it with what respond returns (200 OK by default).
type peerRequester struct {
	mu      sync.Mutex
	sent    []*sip.Request
	respond func(req *sip.Request) *sip.Response
}

func (p *peerRequester) Request(ctx context.Context, req *sip.Request) (sip.ClientTransaction, error) {
	p.mu.Lock()
	p.sent = append(p.sent, req.Clone())
	respond := p.respond
	p.mu.Unlock()
	if req.IsAck() {
		return nil, nil
	}
	r := siptest.ClientTxRequesterResponder{OnRequest: func(req *sip.Request, w *siptest.ClientTxResponder) {
		if respond != nil {
			if res := respond(req); res != nil {
				w.Receive(res)
				return
			}
		}
		w.Receive(sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil))
	}}
	return r.Request(ctx, req)
}

func (p *peerRequester) setRespond(f func(req *sip.Request) *sip.Response) {
	p.mu.Lock()
	p.respond = f
	p.mu.Unlock()
}

// last returns the last request sent with method.
func (p *peerRequester) last(t *testing.T, method sip.RequestMethod) *sip.Request {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := len(p.sent) - 1; i >= 0; i-- {
		if p.sent[i].Method == method {
			return p.sent[i]
		}
	}
	t.Fatalf("no %s sent", method)
	return nil
}

func newRefreshTestEngine(t *testing.T, useSourceSocket bool) (*Engine, *peerRequester) {
	t.Helper()
	e, err := NewEngine(EngineConfig{
		BindIP:          "127.0.0.1",
		BindPort:        5060,
		SIPHost:         "vb.test",
		Codecs:          []codec.CodecType{codec.CodecPCMU},
		UseSourceSocket: useSourceSocket,
		Log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	peer := &peerRequester{}
	e.client.TxRequester = peer
	return e, peer
}

func mustURI(t *testing.T, s string) sip.Uri {
	t.Helper()
	var u sip.Uri
	if err := sip.ParseUri(s, &u); err != nil {
		t.Fatalf("parse %q: %v", s, err)
	}
	return u
}

func newVia(host string, port int) *sip.ViaHeader {
	via := &sip.ViaHeader{ProtocolName: "SIP", ProtocolVersion: "2.0", Transport: "UDP", Host: host, Port: port, Params: sip.NewParams()}
	via.Params.Add("branch", sip.GenerateBranch())
	return via
}

// refreshDialog is one dialog with the engine, seen from the peer.
type refreshDialog struct {
	dialog   interface{} // *sipgo.DialogServerSession or *sipgo.DialogClientSession
	callID   string
	peer     sip.FromHeader // the peer's identity, with its tag
	local    sip.ToHeader   // the engine's identity, with its tag
	localURI sip.Uri        // the engine's Contact
}

const testCallID = "target-refresh-call"

// establishUAS has the peer call the engine from contact/source. The dialog
// is answered and ACKed. INVITE CSeq is cseq.
func establishUAS(t *testing.T, e *Engine, contact, source string, cseq uint32, recordRoute ...string) refreshDialog {
	t.Helper()
	localURI := mustURI(t, "sip:vb@127.0.0.1:5060")
	inv := sip.NewRequest(sip.INVITE, localURI)
	inv.AppendHeader(newVia("10.9.9.9", 5060))
	from := &sip.FromHeader{Address: mustURI(t, "sip:peer@peer.test"), Params: sip.NewParams()}
	from.Params.Add("tag", "peer-tag")
	inv.AppendHeader(from)
	inv.AppendHeader(&sip.ToHeader{Address: localURI, Params: sip.NewParams()})
	cid := sip.CallIDHeader(testCallID)
	inv.AppendHeader(&cid)
	inv.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: sip.INVITE})
	inv.AppendHeader(&sip.ContactHeader{Address: mustURI(t, contact)})
	for _, rr := range recordRoute {
		inv.AppendHeader(sip.NewHeader("Record-Route", rr))
	}
	inv.SetTransport("UDP")
	inv.SetSource(source)

	ds, err := e.dsCache.ReadInvite(inv, siptest.NewServerTxRecorder(inv))
	if err != nil {
		t.Fatalf("ReadInvite: %v", err)
	}
	answered := make(chan error, 1)
	go func() { answered <- e.DialogRespond(ds, sip.StatusOK, "OK", nil) }()
	deadline := time.Now().Add(2 * time.Second)
	for ds.LoadState() < sip.DialogStateEstablished {
		if time.Now().After(deadline) {
			t.Fatal("dialog never established")
		}
		time.Sleep(time.Millisecond)
	}
	ack := sip.NewRequest(sip.ACK, localURI)
	ack.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: sip.ACK})
	if err := ds.ReadAck(ack, nil); err != nil {
		t.Fatalf("ReadAck: %v", err)
	}
	if err := <-answered; err != nil {
		t.Fatalf("answer: %v", err)
	}
	to := ds.InviteResponse.To()
	return refreshDialog{dialog: ds, callID: testCallID, peer: *from, local: *to, localURI: localURI}
}

// establishUAC has the engine call the peer, which answers from
// contact/source.
func establishUAC(t *testing.T, e *Engine, peer *peerRequester, contact, source string, recordRoute ...string) refreshDialog {
	t.Helper()
	return establishUACVia(t, e, peer, nil, "", contact, source, recordRoute...)
}

// establishUACVia is establishUAC with the INVITE preloaded with route and,
// when destination is set, pinned to it.
func establishUACVia(t *testing.T, e *Engine, peer *peerRequester, route *sip.Uri, destination, contact, source string, recordRoute ...string) refreshDialog {
	t.Helper()
	peer.setRespond(func(req *sip.Request) *sip.Response {
		if req.Method != sip.INVITE {
			return nil
		}
		res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
		res.AppendHeader(&sip.ContactHeader{Address: mustURI(t, contact)})
		for _, rr := range recordRoute {
			res.AppendHeader(sip.NewHeader("Record-Route", rr))
		}
		res.SetSource(source)
		return res
	})
	defer peer.setRespond(nil)

	localURI := mustURI(t, "sip:vb@127.0.0.1:5060")
	inv := sip.NewRequest(sip.INVITE, mustURI(t, "sip:peer@peer.test"))
	from := &sip.FromHeader{Address: localURI, Params: sip.NewParams()}
	from.Params.Add("tag", "vb-tag")
	inv.AppendHeader(from)
	inv.AppendHeader(&sip.ToHeader{Address: mustURI(t, "sip:peer@peer.test"), Params: sip.NewParams()})
	cid := sip.CallIDHeader(testCallID)
	inv.AppendHeader(&cid)
	inv.AppendHeader(&sip.CSeqHeader{SeqNo: 1, MethodName: sip.INVITE})
	inv.AppendHeader(&sip.ContactHeader{Address: localURI})
	if route != nil {
		inv.AppendHeader(looseRouteHeader(*route))
	}
	if destination != "" {
		inv.SetDestination(destination)
	}
	inv.SetTransport("UDP")

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	dc, err := e.dcCache.WriteInvite(ctx, inv)
	if err != nil {
		t.Fatalf("WriteInvite: %v", err)
	}
	if err := dc.WaitAnswer(ctx, sipgo.AnswerOptions{}); err != nil {
		t.Fatalf("WaitAnswer: %v", err)
	}
	if err := e.ack(ctx, dc); err != nil {
		t.Fatalf("ack: %v", err)
	}
	to := dc.InviteResponse.To()
	peerID := sip.FromHeader{Address: to.Address, Params: to.Params.Clone()}
	local := sip.ToHeader{Address: from.Address, Params: from.Params.Clone()}
	return refreshDialog{dialog: dc, callID: testCallID, peer: peerID, local: local, localURI: localURI}
}

// send delivers an in-dialog request from the peer to the engine and returns
// the engine's final response. contact may be nil.
func (d refreshDialog) send(t *testing.T, e *Engine, method sip.RequestMethod, cseq uint32, contact *sip.ContactHeader, source string) *sip.Response {
	t.Helper()
	req := sip.NewRequest(method, d.localURI)
	req.AppendHeader(newVia("10.9.9.9", 5060))
	from := d.peer
	from.Params = d.peer.Params.Clone()
	req.AppendHeader(&from)
	to := d.local
	to.Params = d.local.Params.Clone()
	req.AppendHeader(&to)
	cid := sip.CallIDHeader(d.callID)
	req.AppendHeader(&cid)
	req.AppendHeader(&sip.CSeqHeader{SeqNo: cseq, MethodName: method})
	if contact != nil {
		req.AppendHeader(contact)
	}
	req.SetTransport("UDP")
	req.SetSource(source)
	tx := siptest.NewServerTxRecorder(req)
	switch method {
	case sip.INVITE:
		e.handleReInvite(req, tx)
	case sip.UPDATE:
		e.handleUpdate(req, tx)
	default:
		t.Fatalf("unsupported method %s", method)
	}
	res := tx.Result()
	if len(res) == 0 {
		t.Fatalf("%s drew no response", method)
	}
	return res[len(res)-1]
}

func contactOf(t *testing.T, uri string) *sip.ContactHeader {
	return &sip.ContactHeader{Address: mustURI(t, uri)}
}

func bye(t *testing.T, e *Engine, peer *peerRequester, d refreshDialog) *sip.Request {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := e.Bye(ctx, d.dialog); err != nil {
		t.Fatalf("Bye: %v", err)
	}
	return peer.last(t, sip.BYE)
}

func assertTarget(t *testing.T, req *sip.Request, wantURI, wantDest string) {
	t.Helper()
	if got := req.Recipient.String(); got != wantURI {
		t.Errorf("%s Request-URI = %s, want %s", req.Method, got, wantURI)
	}
	if got := req.Destination(); got != wantDest {
		t.Errorf("%s destination = %s, want %s", req.Method, got, wantDest)
	}
}

func establish(t *testing.T, role string, e *Engine, peer *peerRequester, contact, source string, recordRoute ...string) refreshDialog {
	t.Helper()
	if role == "uas" {
		return establishUAS(t, e, contact, source, 1, recordRoute...)
	}
	return establishUAC(t, e, peer, contact, source, recordRoute...)
}

func TestTargetRefresh_MovesBye(t *testing.T) {
	for _, role := range []string{"uas", "uac"} {
		for _, method := range []sip.RequestMethod{sip.INVITE, sip.UPDATE} {
			t.Run(fmt.Sprintf("%s %s", role, method), func(t *testing.T) {
				e, peer := newRefreshTestEngine(t, false)
				d := establish(t, role, e, peer, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")

				res := d.send(t, e, method, 100, contactOf(t, "sip:peer@10.0.0.2:5070"), "10.0.0.2:5070")
				if res.StatusCode != sip.StatusOK {
					t.Fatalf("%s answered %d, want 200", method, res.StatusCode)
				}
				assertTarget(t, bye(t, e, peer, d), "sip:peer@10.0.0.2:5070", "10.0.0.2:5070")
			})
		}
	}
}

// The route set comes from the dialog-creating messages and stays put: only
// the Request-URI follows the refresh.
func TestTargetRefresh_KeepsRouteSet(t *testing.T) {
	for _, role := range []string{"uas", "uac"} {
		t.Run(role, func(t *testing.T) {
			e, peer := newRefreshTestEngine(t, true)
			d := establish(t, role, e, peer, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060", "<sip:proxy.test:5060;lr>")

			d.send(t, e, sip.INVITE, 100, contactOf(t, "sip:peer@10.0.0.2:5070"), "10.0.0.2:5070")
			req := bye(t, e, peer, d)
			assertTarget(t, req, "sip:peer@10.0.0.2:5070", "proxy.test:5060")
			if rt := req.GetHeaders("Route"); len(rt) != 1 || rt[0].Value() != "<sip:proxy.test:5060;lr>" {
				t.Errorf("BYE Route = %v, want the dialog's route set", rt)
			}
		})
	}
}

// A call placed through a preloaded Route (outbound proxy, trunk route,
// registered socket) whose 2xx has no Record-Route keeps sending in-dialog
// requests to that next hop, without a Route header (RFC 3261 §8.1.2,
// §12.2.1.1), also after a target refresh.
func TestTargetRefresh_PreloadedRouteNextHop(t *testing.T) {
	proxy := mustURI(t, "sip:proxy.test:5070")
	cases := []struct {
		name        string
		destination string
		want        string
	}{
		{"proxy", "", "proxy.test:5070"},
		{"registered socket", "10.0.0.9:40000", "10.0.0.9:40000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, peer := newRefreshTestEngine(t, false)
			d := establishUACVia(t, e, peer, &proxy, tc.destination, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
			assertTarget(t, peer.last(t, sip.ACK), "sip:peer@10.0.0.1:5060", tc.want)

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := e.SendNotifySipfrag(ctx, d.dialog, 100, "Trying", false); err != nil {
				t.Fatalf("NOTIFY: %v", err)
			}
			notify := peer.last(t, sip.NOTIFY)
			assertTarget(t, notify, "sip:peer@10.0.0.1:5060", tc.want)
			if rt := notify.GetHeaders("Route"); len(rt) != 0 {
				t.Errorf("NOTIFY Route = %v, want none", rt)
			}

			d.send(t, e, sip.INVITE, 100, contactOf(t, "sip:peer@10.0.0.2:5070"), "10.0.0.2:5070")
			req := bye(t, e, peer, d)
			assertTarget(t, req, "sip:peer@10.0.0.2:5070", tc.want)
			if rt := req.GetHeaders("Route"); len(rt) != 0 {
				t.Errorf("BYE Route = %v, want none", rt)
			}
		})
	}

	t.Run("record-route wins", func(t *testing.T) {
		e, peer := newRefreshTestEngine(t, false)
		d := establishUACVia(t, e, peer, &proxy, "", "sip:peer@10.0.0.1:5060", "10.0.0.1:5060", "<sip:rr.test:5080;lr>")
		assertTarget(t, bye(t, e, peer, d), "sip:peer@10.0.0.1:5060", "rr.test:5080")
	})

	t.Run("source socket wins", func(t *testing.T) {
		e, peer := newRefreshTestEngine(t, true)
		d := establishUACVia(t, e, peer, &proxy, "", "sip:peer@10.0.0.1:5060", "203.0.113.1:5070")
		assertTarget(t, bye(t, e, peer, d), "sip:peer@10.0.0.1:5060", "203.0.113.1:5070")
	})
}

// With SIP_USE_SOURCE_SOCKET the destination follows the source of the
// refresh, even when the new Contact is not reachable.
func TestTargetRefresh_UseSourceSocket(t *testing.T) {
	for _, role := range []string{"uas", "uac"} {
		t.Run(role, func(t *testing.T) {
			e, peer := newRefreshTestEngine(t, true)
			d := establish(t, role, e, peer, "sip:peer@192.168.1.10:5060", "10.0.0.1:5060")

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := e.SendNotifySipfrag(ctx, d.dialog, 100, "Trying", false); err != nil {
				t.Fatalf("NOTIFY: %v", err)
			}
			assertTarget(t, peer.last(t, sip.NOTIFY), "sip:peer@192.168.1.10:5060", "10.0.0.1:5060")

			d.send(t, e, sip.UPDATE, 100, contactOf(t, "sip:peer@192.168.1.20:5060"), "10.0.0.2:5070")
			assertTarget(t, bye(t, e, peer, d), "sip:peer@192.168.1.20:5060", "10.0.0.2:5070")
		})
	}
}

func TestTargetRefresh_NoUsableContact(t *testing.T) {
	cases := []struct {
		name    string
		contact *sip.ContactHeader
	}{
		{"no Contact", nil},
		{"wildcard", &sip.ContactHeader{Address: sip.Uri{Wildcard: true}}},
		{"tel URI", &sip.ContactHeader{Address: sip.Uri{Scheme: "tel", Host: "+15551234567"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, peer := newRefreshTestEngine(t, true)
			d := establishUAS(t, e, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060", 1)

			if res := d.send(t, e, sip.UPDATE, 100, tc.contact, "10.0.0.2:5070"); res.StatusCode != sip.StatusOK {
				t.Fatalf("UPDATE answered %d, want 200", res.StatusCode)
			}
			assertTarget(t, bye(t, e, peer, d), "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
		})
	}
}

// RFC 3261 §12.2.2: a request with a lower CSeq is out of order. It gets a
// 500 and leaves the target alone.
func TestTargetRefresh_OutOfOrderRejected(t *testing.T) {
	for _, method := range []sip.RequestMethod{sip.INVITE, sip.UPDATE} {
		t.Run(string(method), func(t *testing.T) {
			e, peer := newRefreshTestEngine(t, false)
			d := establishUAS(t, e, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060", 10)

			res := d.send(t, e, method, 5, contactOf(t, "sip:peer@10.0.0.2:5070"), "10.0.0.2:5070")
			if res.StatusCode != sip.StatusInternalServerError {
				t.Fatalf("%s answered %d, want 500", method, res.StatusCode)
			}
			assertTarget(t, bye(t, e, peer, d), "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
		})
	}
}

// RFC 6141 §4.6: a target refresh answered with an error leaves the target
// alone.
func TestTargetRefresh_ErrorResponseKeepsTarget(t *testing.T) {
	for _, role := range []string{"uas", "uac"} {
		for _, method := range []sip.RequestMethod{sip.INVITE, sip.UPDATE} {
			t.Run(fmt.Sprintf("%s %s", role, method), func(t *testing.T) {
				e, peer := newRefreshTestEngine(t, false)
				d := establish(t, role, e, peer, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
				refuse := fmt.Errorf("offer refused")
				e.onReInvite = func(string, *MessageBody, *SessionTimerParams) ([]byte, error) { return nil, refuse }
				e.onUpdate = func(string, *MessageBody, bool, *SessionTimerParams) ([]byte, error) { return nil, refuse }

				res := d.send(t, e, method, 100, contactOf(t, "sip:peer@10.0.0.2:5070"), "10.0.0.2:5070")
				if res.StatusCode != sip.StatusNotAcceptableHere {
					t.Fatalf("%s answered %d, want 488", method, res.StatusCode)
				}
				assertTarget(t, bye(t, e, peer, d), "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
			})
		}
	}
}

// RFC 3261 §12.2.1.2: the 2xx to our own re-INVITE can move the target. The
// ACK always goes out, to the current target.
func TestTargetRefresh_OwnReInvite2xx(t *testing.T) {
	cases := []struct {
		name, contact, source, want, wantDest string
	}{
		{"new Contact", "sip:peer@10.0.0.3:5080", "10.0.0.3:5080", "sip:peer@10.0.0.3:5080", "10.0.0.3:5080"},
		{"no Contact", "", "10.0.0.3:5080", "sip:peer@10.0.0.1:5060", "10.0.0.1:5060"},
	}
	for _, role := range []string{"uas", "uac"} {
		for _, tc := range cases {
			t.Run(role+" "+tc.name, func(t *testing.T) {
				e, peer := newRefreshTestEngine(t, false)
				d := establish(t, role, e, peer, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")

				peer.setRespond(func(req *sip.Request) *sip.Response {
					if req.Method != sip.INVITE {
						return nil
					}
					res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
					if tc.contact != "" {
						res.AppendHeader(contactOf(t, tc.contact))
					}
					res.SetSource(tc.source)
					return res
				})
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if _, err := e.SendReInviteResponse(ctx, d.dialog, nil, nil, nil); err != nil {
					t.Fatalf("re-INVITE: %v", err)
				}
				assertTarget(t, peer.last(t, sip.INVITE), "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
				ack := peer.last(t, sip.ACK)
				assertTarget(t, ack, tc.want, tc.wantDest)
				if ack.CSeq().SeqNo != peer.last(t, sip.INVITE).CSeq().SeqNo {
					t.Errorf("ACK CSeq %d, want the re-INVITE's %d", ack.CSeq().SeqNo, peer.last(t, sip.INVITE).CSeq().SeqNo)
				}
				peer.setRespond(nil)
				assertTarget(t, bye(t, e, peer, d), tc.want, tc.wantDest)
			})
		}
	}
}

// Refreshes race requests the engine sends on the same dialog; run with -race.
func TestTargetRefresh_ConcurrentWithRequests(t *testing.T) {
	for _, role := range []string{"uas", "uac"} {
		t.Run(role, func(t *testing.T) {
			e, peer := newRefreshTestEngine(t, true)
			d := establish(t, role, e, peer, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")

			const rounds = 50
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				for i := 0; i < rounds; i++ {
					method := sip.INVITE
					if i%2 == 1 {
						method = sip.UPDATE
					}
					port := 6000 + i
					d.send(t, e, method, uint32(100+i), contactOf(t, fmt.Sprintf("sip:peer@10.0.1.1:%d", port)), fmt.Sprintf("10.0.1.1:%d", port))
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < rounds; i++ {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					if err := e.SendNotifySipfrag(ctx, d.dialog, 100, "Trying", false); err != nil {
						t.Errorf("NOTIFY: %v", err)
					}
					cancel()
				}
			}()
			wg.Wait()
			last := 6000 + rounds - 1
			assertTarget(t, bye(t, e, peer, d), fmt.Sprintf("sip:peer@10.0.1.1:%d", last), fmt.Sprintf("10.0.1.1:%d", last))
		})
	}
}

func TestValidTargetContact(t *testing.T) {
	cases := []struct {
		name    string
		contact *sip.ContactHeader
		want    bool
	}{
		{"nil", nil, false},
		{"sip", &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: "peer"}}, true},
		{"SIPS upper case", &sip.ContactHeader{Address: sip.Uri{Scheme: "SIPS", Host: "peer"}}, true},
		{"wildcard", &sip.ContactHeader{Address: sip.Uri{Wildcard: true}}, false},
		{"tel", &sip.ContactHeader{Address: sip.Uri{Scheme: "tel", Host: "+15551234567"}}, false},
		{"no host", &sip.ContactHeader{Address: sip.Uri{Scheme: "sip"}}, false},
	}
	for _, tc := range cases {
		if got := validTargetContact(tc.contact); got != tc.want {
			t.Errorf("%s: validTargetContact = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDialogTargetRefresh_ReportsChange(t *testing.T) {
	dt := newDialogTarget(sip.Uri{Scheme: "sip", Host: "10.0.0.1", Port: 5060}, "10.0.0.1:5060", "UDP", false)
	same := &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: "10.0.0.1", Port: 5060}}
	if _, changed := dt.refresh(same, "10.0.0.1:5060"); changed {
		t.Error("refresh to the same target reported a change")
	}
	if _, changed := dt.refresh(same, ":5060"); changed {
		t.Error("an unroutable source must not replace the stored one")
	}
	moved := &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: "10.0.0.2", Port: 5060}}
	cur, changed := dt.refresh(moved, "")
	if !changed || cur.uri.Host != "10.0.0.2" || cur.source != "10.0.0.1:5060" {
		t.Errorf("refresh = %+v changed=%v, want host 10.0.0.2 with the old source", cur, changed)
	}
}

// A proxy that hides the topology drops a 2xx without Contact.
func TestInDialog2xx_HasContact(t *testing.T) {
	for _, role := range []string{"uas", "uac"} {
		for i, method := range []sip.RequestMethod{sip.INVITE, sip.UPDATE} {
			t.Run(role+"/"+string(method), func(t *testing.T) {
				e, peer := newRefreshTestEngine(t, false)
				d := establish(t, role, e, peer, "sip:peer@10.0.0.1:5060", "10.0.0.1:5060")
				res := d.send(t, e, method, uint32(10+i), contactOf(t, "sip:peer@10.0.0.1:5060"), "10.0.0.1:5060")
				if res.StatusCode != sip.StatusOK {
					t.Fatalf("status %d", res.StatusCode)
				}
				c := res.Contact()
				if c == nil {
					t.Fatal("no Contact")
				}
				if want := e.contactWithHost(e.publicHost).Address.String(); c.Address.String() != want {
					t.Errorf("Contact %s, want %s", c.Address.String(), want)
				}
			})
		}
	}
}
