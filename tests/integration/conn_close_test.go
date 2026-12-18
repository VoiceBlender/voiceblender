//go:build integration

package integration

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/config"
	"github.com/VoiceBlender/voiceblender/internal/events"
)

// SIP_TERMINATE_TX_ON_CONN_CLOSE: a pending INVITE ends when its TCP
// connection closes. A 1xx stops sipgo's Timer B, so without the setting the
// leg rings on until its ring timeout.

// sipMessage is one SIP message read from a stream.
type sipMessage struct {
	start   string
	headers textproto.MIMEHeader
	body    []byte
}

func (m sipMessage) method() string { return strings.Fields(m.start)[0] }

func readSIPMessage(r *bufio.Reader) (sipMessage, error) {
	tp := textproto.NewReader(r)
	var start string
	for start == "" { // skip keep-alive CRLFs
		line, err := tp.ReadLine()
		if err != nil {
			return sipMessage{}, err
		}
		start = line
	}
	h, err := tp.ReadMIMEHeader()
	if err != nil {
		return sipMessage{}, err
	}
	m := sipMessage{start: start, headers: h}
	if n, _ := strconv.Atoi(h.Get("Content-Length")); n > 0 {
		m.body = make([]byte, n)
		if _, err := io.ReadFull(r, m.body); err != nil {
			return sipMessage{}, err
		}
	}
	return m, nil
}

// response builds a response to req with the dialog headers copied.
func response(req sipMessage, status string, extra []string, body string) string {
	lines := []string{"SIP/2.0 " + status}
	for _, v := range req.headers.Values("Via") {
		lines = append(lines, "Via: "+v)
	}
	to := req.headers.Get("To")
	if !strings.HasPrefix(status, "100") && !strings.Contains(to, "tag=") {
		to += ";tag=farend1"
	}
	lines = append(lines, "From: "+req.headers.Get("From"), "To: "+to,
		"Call-ID: "+req.headers.Get("Call-Id"), "CSeq: "+req.headers.Get("Cseq"))
	lines = append(lines, extra...)
	lines = append(lines, fmt.Sprintf("Content-Length: %d", len(body)), "", body)
	return strings.Join(lines, "\r\n")
}

// tcpFarEnd is a SIP peer over TCP that answers each new connection's first
// INVITE with onInvite, and records every request it reads.
type tcpFarEnd struct {
	ln       net.Listener
	port     int
	mu       sync.Mutex
	requests []string
	onInvite func(conn net.Conn, req sipMessage)
}

func newTCPFarEnd(t *testing.T, onInvite func(conn net.Conn, req sipMessage)) *tcpFarEnd {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &tcpFarEnd{ln: ln, port: ln.Addr().(*net.TCPAddr).Port, onInvite: onInvite}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

func (f *tcpFarEnd) serve(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		m, err := readSIPMessage(r)
		if err != nil {
			return
		}
		if strings.HasPrefix(m.start, "SIP/2.0") {
			continue
		}
		f.mu.Lock()
		f.requests = append(f.requests, m.method())
		f.mu.Unlock()
		switch m.method() {
		case "INVITE":
			f.onInvite(conn, m)
		case "ACK":
		default:
			conn.Write([]byte(response(m, "200 OK", nil, "")))
		}
	}
}

func (f *tcpFarEnd) got(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.requests {
		if m == method {
			return true
		}
	}
	return false
}

func (f *tcpFarEnd) waitFor(method string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for !f.got(method) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	return f.got(method)
}

func dialTCP(t *testing.T, inst *testInstance, port int) legView {
	t.Helper()
	resp := httpPost(t, inst.baseURL()+"/v1/legs", map[string]interface{}{
		"type": "sip",
		"uri":  fmt.Sprintf("sip:test@127.0.0.1:%d;transport=tcp", port),
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create leg: status %d", resp.StatusCode)
	}
	var leg legView
	decodeJSON(t, resp, &leg)
	return leg
}

const farEndSDP = "v=0\r\no=far 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 40100 RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\na=sendrecv\r\n"

func connCloseOpts(terminate bool) func(*config.Config) {
	return func(c *config.Config) {
		c.SIPTCPEnabled = true
		c.SIPTerminateTxOnConnClose = terminate
	}
}

func legDisconnected(inst *testInstance, legID string) bool {
	return inst.collector.hasEvent(events.LegDisconnected, func(e events.Event) bool { return e.Data.GetLegID() == legID })
}

// The far end takes the INVITE (100 Trying) and its connection then closes,
// as when a proxy dies after taking a call.
func TestConnClose_PendingOutboundInviteEnds(t *testing.T) {
	inst := newTestInstanceWithOpts(t, "connclose-out", connCloseOpts(true))
	far := newTCPFarEnd(t, func(conn net.Conn, req sipMessage) {
		conn.Write([]byte(response(req, "100 Trying", nil, "")))
		time.Sleep(200 * time.Millisecond)
		conn.Close()
	})
	leg := dialTCP(t, inst, far.port)
	disc := inst.collector.waitForMatch(t, events.LegDisconnected, func(e events.Event) bool {
		return e.Data.GetLegID() == leg.ID
	}, 5*time.Second)
	if got := disc.Data.(*events.LegDisconnectedData).CDR.Reason; got != "invite_failed" {
		t.Errorf("reason = %q, want invite_failed", got)
	}
}

func TestConnClose_RingingInboundLegEnds(t *testing.T) {
	inst := newTestInstanceWithOpts(t, "connclose-in", connCloseOpts(true))
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", inst.sipPort))
	if err != nil {
		t.Fatal(err)
	}
	local := conn.LocalAddr().(*net.TCPAddr)
	sdp := string(inboundOffer())
	invite := strings.Join([]string{
		fmt.Sprintf("INVITE sip:500@127.0.0.1:%d;transport=tcp SIP/2.0", inst.sipPort),
		fmt.Sprintf("Via: SIP/2.0/TCP 127.0.0.1:%d;branch=z9hG4bK-connclose-in", local.Port),
		"Max-Forwards: 70",
		"From: <sip:caller@127.0.0.1>;tag=caller1",
		"To: <sip:500@127.0.0.1>",
		"Call-ID: connclose-in-1",
		"CSeq: 1 INVITE",
		fmt.Sprintf("Contact: <sip:caller@127.0.0.1:%d;transport=tcp>", local.Port),
		"Content-Type: application/sdp",
		fmt.Sprintf("Content-Length: %d", len(sdp)), "", sdp}, "\r\n")
	if _, err := conn.Write([]byte(invite)); err != nil {
		t.Fatal(err)
	}
	leg := waitForInboundLeg(t, inst.baseURL(), 5*time.Second)
	conn.Close()
	disc := inst.collector.waitForMatch(t, events.LegDisconnected, func(e events.Event) bool {
		return e.Data.GetLegID() == leg.ID
	}, 5*time.Second)
	if got := disc.Data.(*events.LegDisconnectedData).CDR.Reason; got != "caller_cancel" {
		t.Errorf("reason = %q, want caller_cancel", got)
	}
}

// The transaction has its final response, so the close does not end the call:
// the next request in the dialog opens a new connection.
func TestConnClose_AnsweredCallSurvives(t *testing.T) {
	inst := newTestInstanceWithOpts(t, "connclose-answered", connCloseOpts(true))
	var far *tcpFarEnd
	far = newTCPFarEnd(t, func(conn net.Conn, req sipMessage) {
		conn.Write([]byte(response(req, "200 OK", []string{
			fmt.Sprintf("Contact: <sip:test@127.0.0.1:%d;transport=tcp>", far.port),
			"Content-Type: application/sdp"}, farEndSDP)))
		time.Sleep(300 * time.Millisecond)
		conn.Close()
	})
	leg := dialTCP(t, inst, far.port)
	waitForLegState(t, inst.baseURL(), leg.ID, "connected", 5*time.Second)
	time.Sleep(2 * time.Second)
	if legDisconnected(inst, leg.ID) {
		t.Fatal("an answered call must not end when its connection closes")
	}
	del := httpDelete(t, fmt.Sprintf("%s/v1/legs/%s", inst.baseURL(), leg.ID))
	del.Body.Close()
	if !far.waitFor("BYE", 5*time.Second) {
		t.Fatal("the BYE should reach the far end over a new connection")
	}
}

// Default: the far end closes the connection a call rings on and sends its
// 200 OK on a new one (RFC 3261 18.2.2). The call still connects.
func TestConnClose_DefaultLateAnswerConnects(t *testing.T) {
	inst := newTestInstanceWithOpts(t, "connclose-default", connCloseOpts(false))
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	var far *tcpFarEnd
	far = newTCPFarEnd(t, func(conn net.Conn, req sipMessage) {
		conn.Write([]byte(response(req, "180 Ringing", nil, "")))
		time.Sleep(300 * time.Millisecond)
		conn.Close()
		time.Sleep(300 * time.Millisecond)
		late, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", inst.sipPort))
		if err != nil {
			return
		}
		defer late.Close()
		late.Write([]byte(response(req, "200 OK", []string{
			fmt.Sprintf("Contact: <sip:test@127.0.0.1:%d;transport=tcp>", far.port),
			"Content-Type: application/sdp"}, farEndSDP)))
		<-done
	})
	leg := dialTCP(t, inst, far.port)
	waitForLegState(t, inst.baseURL(), leg.ID, "connected", 5*time.Second)
	if !far.waitFor("ACK", 5*time.Second) {
		t.Fatal("the ACK should reach the far end's Contact")
	}
	if legDisconnected(inst, leg.ID) {
		t.Fatal("the leg ended, though the call was answered")
	}
}
