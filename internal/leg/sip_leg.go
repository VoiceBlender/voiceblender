package leg

import (
	"context"
	"encoding/binary"
	"fmt"
	"github.com/VoiceBlender/voiceblender/internal/audiofilter"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"errors"

	"github.com/VoiceBlender/voiceblender/internal/codec"
	"github.com/VoiceBlender/voiceblender/internal/codec/t140"
	"github.com/VoiceBlender/voiceblender/internal/jitter"
	sipmod "github.com/VoiceBlender/voiceblender/internal/sip"
	"github.com/emiago/sipgo/sip"
	"github.com/google/uuid"
	"github.com/pion/rtp"
)

const rtpTimeout = 30 * time.Second

// defaultRTTRedundancy is the RFC 2198 redundancy depth used for outgoing
// T.140 packets. Two generations is the level Linphone and other reference
// RFC 4103 implementations negotiate by default.
const defaultRTTRedundancy = 2

// SIPLeg wraps a SIP dialog (inbound or outbound) with RTP media handling.
type SIPLeg struct {
	id      string
	legType LegType
	state   LegState
	mu      sync.RWMutex

	// sdpOrigin keeps our o= line stable across the dialog's SDPs.
	sdpOrigin atomic.Pointer[sipmod.SDPOrigin]

	// Exactly one of these is set.
	inbound  *sipmod.InboundCall
	outbound *sipmod.OutboundCall

	ctx           context.Context
	cancel        context.CancelFunc
	roomID        string
	appID         string
	role          string
	filters       []audiofilter.Spec
	muted         atomic.Bool
	deaf          atomic.Bool
	acceptDTMF    atomic.Bool
	createdAt     time.Time
	answeredAt    time.Time     // zero if never answered
	answerCh      chan struct{} // signaled by REST answer endpoint (inbound only)
	provisionalMu sync.Mutex    // held while a 180 goes out, never while waiting for an ACK
	answering     bool          // guarded by provisionalMu; set before the 200 goes out
	connectedCh   chan struct{} // closed when leg reaches connected state
	connectedOnce sync.Once     // ensures connectedCh is closed exactly once
	onDTMF        func(digit rune)
	onRTPTimeout  func()        // called when no RTP received within timeout
	rtpIdle       time.Duration // overrides rtpTimeout in tests; zero = default
	// onMediaRateChange fires when a mid-call renegotiation changes the rate of
	// the leg's primary audio, so the room can resize what it built for the old
	// one. See renegotiate.go.
	onMediaRateChange func(streamID string, rate int)
	onHold            func() // called when leg is put on hold
	onUnhold          func() // called when leg is taken off hold

	callID    string      // SIP Call-ID for re-INVITE matching
	held      bool        // true when call is on hold
	holdTimer *time.Timer // 2-hour auto-hangup timer
	// holdWant is the hold state last requested through Hold/Unhold;
	// holdMu serialises the re-INVITEs that bring held in line with it.
	holdWant bool
	holdMu   sync.Mutex
	// localHeld is set while our own hold re-INVITE is in effect.
	localHeld bool
	// holdReInvite sends a hold or unhold re-INVITE; nil uses the dialog.
	holdReInvite func(ctx context.Context, hold bool) error

	// Session timer (RFC 4028)
	sessionInterval  uint32      // negotiated interval in seconds (0 = no session timer)
	sessionRefresher string      // "uac" or "uas"
	sessionTimer     *time.Timer // refresh or expiry timer
	onSessionExpired func()      // called when session expires without refresh

	// Media. prim is the m-line-0 stream every dialog has and is never nil once
	// a constructor has run; streams holds it plus any additional negotiated
	// audio sections, indexed by m-line position.
	prim    *mediaStream
	streams []*mediaStream
	// mlines is the dialog's m-line vector. Slots are append-only, so an
	// m-line index is a stable identity for the life of the dialog
	// (RFC 3264 §8).
	mlines sipmod.MLineTable
	// Negotiation policy, copied from the engine at construction.
	strictMLines bool
	srtpMode     sipmod.SRTPMode

	// maxAnswerDirection caps every answered section's direction. Empty for an
	// ordinary call; DirRecvOnly for a recording session, which never transmits.
	maxAnswerDirection string
	// streamsIndependent drops the primary stream's privileges: on a recording
	// session m-line 0 is just another participant's audio, so it takes a room
	// and a role of its own like any other stream.
	streamsIndependent bool

	earlyMediaSDP    []byte            // SDP sent in 183, reused in 200 OK on Answer
	sipHeaders       map[string]string // X-/P- headers from inbound INVITE or outbound request
	originUser       string            // user part of the identity to originate under on this leg's behalf (see OriginatingIdentity)
	originHost       string            // host part of the same identity; empty = engine publicHost
	trunkID          string            // trunk this leg arrived on (inbound) or was dialled over (outbound); "" = none
	preferredCodec   codec.CodecType   // optional codec hint set via SignalAnswer; CodecUnknown = no preference
	disconnectReason string            // optional override for leg.disconnected reason; set by Reject() before dialog cancel

	// RTT (Real-Time Text, ITU-T T.140 / RFC 4103) — second RTP session and
	// a text codec layered on top of pion/rtp. rttNegotiated is set once SDP
	// agreed on m=text (so SendText can succeed). All non-pointer fields are
	// only written from within the leg's setup paths.
	textRtpSess   *sipmod.RTPSession
	textT140PT    uint8
	textREDPT     uint8
	textEncoder   *t140.Encoder
	textDecoder   *t140.Decoder
	textInCh      chan rttIn
	textOutCh     chan string
	acceptText    atomic.Bool
	onText        func(text string, lossMarker bool)
	rttNegotiated atomic.Bool
	rttRedundancy int
	rttBufferMs   int
	rttLocalPort  int // bound local UDP port for the text session
	// textProto is the SRTP profile we answered the text section on, echoed
	// in later SDP; nil means the RTP/AVP or RTP/SAVP default. textRTCPMux
	// is set once we answered an offer of a=rtcp-mux on it.
	textProto   []string
	textRTCPMux bool

	// Terminate-once gates: racing termination paths converge here.
	byeOnce        sync.Once
	rejectOnce     sync.Once
	disconnectDone atomic.Bool
	byeMu          sync.Mutex
	byeDone        chan struct{}

	engine          *sipmod.Engine    // for sending re-INVITEs
	localIP         string            // for SDP answer generation
	supportedCodecs []codec.CodecType // from engine config

	log *slog.Logger
}

// rttIn is the queue entry for inbound RTT packets handed from textReadLoop
// to the on-text callback dispatcher. seq is per-leg monotonic for the
// rtt.received event payload (independent of RTP sequence numbers).
type rttIn struct {
	seq        uint64
	text       string
	lossMarker bool
}

// SetJitterBuffer configures the SIP ingress jitter buffer. targetMs is the
// target play-out delay (e.g. 60 for 60 ms); 0 disables the buffer entirely
// (passthrough). maxMs caps the queue depth; 0 means "use a sensible
// default" (300 ms). Call before the leg's media pipeline is established.
func (l *SIPLeg) SetJitterBuffer(targetMs, maxMs int) {
	if targetMs < 0 {
		targetMs = 0
	}
	if maxMs <= 0 {
		maxMs = 300
	}
	if maxMs < targetMs {
		maxMs = targetMs
	}
	l.mu.Lock()
	l.prim.jbTargetMs = targetMs
	l.prim.jbMaxMs = maxMs
	l.mu.Unlock()
}

// JitterBufferMs returns the configured target delay in milliseconds (0 =
// disabled).
func (l *SIPLeg) JitterBufferMs() int {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.prim.jbTargetMs
}

func NewSIPInboundLeg(call *sipmod.InboundCall, engine *sipmod.Engine, log *slog.Logger) *SIPLeg {
	ctx, cancel := context.WithCancel(call.Dialog.Context())

	hdrs := sipmod.CustomHeaders(call.Request)

	// Extract Call-ID for re-INVITE matching.
	var callID string
	if cid := call.Request.CallID(); cid != nil {
		callID = cid.Value()
	}

	// The caller's From is the identity VoiceBlender originates under when
	// this party REFERs us elsewhere.
	var originUser, originHost string
	if f := call.Request.From(); f != nil {
		originUser, originHost = f.Address.User, f.Address.Host
	}

	offerFamily := ""
	if call.RemoteSDP != nil {
		offerFamily = call.RemoteSDP.AddressFamily
	}
	l := &SIPLeg{
		id:              uuid.New().String(),
		legType:         TypeSIPInbound,
		state:           StateRinging,
		createdAt:       time.Now(),
		inbound:         call,
		sipHeaders:      hdrs,
		originUser:      originUser,
		originHost:      originHost,
		ctx:             ctx,
		cancel:          cancel,
		answerCh:        make(chan struct{}, 1), // an answer may come before anybody waits for it
		connectedCh:     make(chan struct{}),
		callID:          callID,
		engine:          engine,
		localIP:         engine.AdvertisedIPForPeer(offerFamily, call.Request.Source()),
		supportedCodecs: engine.Codecs(),
		rttRedundancy:   defaultRTTRedundancy,
		rttBufferMs:     t140.DefaultBufferMs,
		log:             log,
	}
	l.initPrimaryStream()
	l.acceptDTMF.Store(true)

	// Copy session timer params from inbound call.
	if call.SessionTimer != nil {
		l.sessionInterval = call.SessionTimer.Interval
		l.sessionRefresher = call.SessionTimer.Refresher
	}

	return l
}

// NewSIPRECInboundLeg builds the leg for an inbound SIPREC recording session
// (RFC 7866). It shares every media path with an ordinary inbound leg and
// differs only in negotiation policy: it never transmits, and m-line 0 carries
// one recorded party's audio rather than "the call".
func NewSIPRECInboundLeg(call *sipmod.InboundCall, engine *sipmod.Engine, log *slog.Logger) *SIPLeg {
	l := NewSIPInboundLeg(call, engine, log)
	l.legType = TypeSIPRECInbound
	l.maxAnswerDirection = sipmod.DirRecvOnly
	l.streamsIndependent = true
	// A recording session must answer every offered section positionally,
	// whatever the server-wide default says.
	l.strictMLines = true
	l.acceptDTMF.Store(false)
	return l
}

// NewSIPRECOutboundLeg builds the leg for an outbound SIPREC recording session
// (RFC 7866): VoiceBlender as the recording client, forking a call's audio to
// an external recording server. It shares every media path with an ordinary
// outbound leg and differs only in policy — each m= section carries one
// recorded party rather than "the call", and nothing is received.
func NewSIPRECOutboundLeg(call *sipmod.OutboundCall, engine *sipmod.Engine, log *slog.Logger) *SIPLeg {
	l := NewSIPOutboundLeg(call, engine, log)
	l.legType = TypeSIPRECOutbound
	l.streamsIndependent = true
	l.acceptDTMF.Store(false)
	return l
}

func NewSIPOutboundLeg(call *sipmod.OutboundCall, engine *sipmod.Engine, log *slog.Logger) *SIPLeg {
	now := time.Now()
	ctx, cancel := context.WithCancel(call.Dialog.Context())
	l := &SIPLeg{
		id:         uuid.New().String(),
		legType:    TypeSIPOutbound,
		state:      StateConnected,
		createdAt:  now,
		answeredAt: now,
		outbound:   call,
		engine:     engine,
		ctx:        ctx,
		cancel:     cancel,
		log:        log,
	}
	l.initPrimaryStream()
	l.sdpOrigin.Store(call.Origin)
	l.prim.rtpSess = call.RTPSess
	setPrimaryRTCPMux(call.RTPSess, call.RemoteSDP)
	l.supportedCodecs = engine.Codecs()
	l.acceptDTMF.Store(true)

	// Multi-stream offers zip the answer onto every offered section.
	if l.adoptOutboundStreams(call) {
		l.adoptOutboundTextSession(call.RemoteSDP, call.TextRTPSess)
		l.setupTextMedia()
		return l
	}

	// Negotiate codec from the remote answer SDP
	negotiated, remotePT, ok := sipmod.NegotiateCodec(call.RemoteSDP, engine.Codecs())
	if !ok {
		log.Error("no common codec with remote for outbound leg")
		return l
	}
	l.prim.codecType = negotiated
	// As the offerer we receive on OUR payload type (from the offer SDP); for
	// dynamic codecs whose answerer PT differs (AMR-WB) the send PT is set from
	// the remote answer by configureAMRWB.
	l.prim.rtpPT = negotiated.PayloadType()
	l.configureAMRWB(l.prim, call.RemoteSDP, remotePT)
	l.configureAMRNB(l.prim, call.RemoteSDP, remotePT)
	l.configureOpus(l.prim, call.RemoteSDP)
	l.configureDTMF(l.prim, call.RemoteSDP)
	l.setupStreamMedia(l.prim)
	l.adoptOutboundTextSession(call.RemoteSDP, call.TextRTPSess)
	l.setupTextMedia()
	return l
}

// NewSIPOutboundPendingLeg creates an outbound leg in ringing state with its
// own context. Call ConnectOutbound after the INVITE succeeds.
// If codecs is non-empty it overrides the engine's default codec list.
func NewSIPOutboundPendingLeg(engine *sipmod.Engine, codecs []codec.CodecType, log *slog.Logger) *SIPLeg {
	supported := engine.Codecs()
	if len(codecs) > 0 {
		supported = codecs
	}
	ctx, cancel := context.WithCancel(context.Background())
	// The leg ID doubles as the INVITE's Call-ID.
	id := uuid.New().String()
	l := &SIPLeg{
		id:              id,
		callID:          id,
		legType:         TypeSIPOutbound,
		state:           StateRinging,
		createdAt:       time.Now(),
		ctx:             ctx,
		cancel:          cancel,
		engine:          engine,
		localIP:         engine.BindIP(),
		supportedCodecs: supported,
		rttRedundancy:   defaultRTTRedundancy,
		rttBufferMs:     t140.DefaultBufferMs,
		log:             log,
	}
	l.initPrimaryStream()
	l.acceptDTMF.Store(true)
	return l
}

// SetupEarlyMediaOutbound configures the media pipeline from a 183 response's
// SDP before the call is answered. Only valid in StateRinging.
func (l *SIPLeg) SetupEarlyMediaOutbound(remoteSDP *sipmod.SDPMedia, rtpSess *sipmod.RTPSession) error {
	l.mu.Lock()
	if l.state != StateRinging {
		st := l.state
		l.mu.Unlock()
		return fmt.Errorf("leg is %s, not ringing", st)
	}
	l.mu.Unlock()

	negotiated, remotePT, ok := sipmod.NegotiateCodec(remoteSDP, l.supportedCodecs)
	if !ok {
		return fmt.Errorf("no common codec with remote")
	}

	setPrimaryRTCPMux(rtpSess, remoteSDP)
	l.mu.Lock()
	l.prim.rtpSess = rtpSess
	l.prim.codecType = negotiated
	l.prim.rtpPT = negotiated.PayloadType()
	l.configureAMRWB(l.prim, remoteSDP, remotePT)
	l.configureAMRNB(l.prim, remoteSDP, remotePT)
	l.configureOpus(l.prim, remoteSDP)
	l.configureDTMF(l.prim, remoteSDP)
	l.mu.Unlock()

	l.setupStreamMedia(l.prim)
	l.setupTextMedia()
	l.setState(StateEarlyMedia)
	return nil
}

// ConnectOutbound sets the answered outbound call on the leg, negotiates the
// codec, starts media, and transitions to connected.
func (l *SIPLeg) ConnectOutbound(call *sipmod.OutboundCall) error {
	l.mu.Lock()
	st := l.state
	if st != StateRinging && st != StateEarlyMedia {
		l.mu.Unlock()
		return fmt.Errorf("leg is %s, expected ringing or early_media", st)
	}
	l.outbound = call
	if call.LocalIP != "" {
		l.localIP = call.LocalIP
	}
	l.sdpOrigin.Store(call.Origin)
	if st == StateRinging {
		l.prim.rtpSess = call.RTPSess
	}
	setPrimaryRTCPMux(l.prim.rtpSess, call.RemoteSDP)
	// Extract Call-ID for re-INVITE matching.
	if call.Dialog.InviteRequest != nil {
		if cid := call.Dialog.InviteRequest.CallID(); cid != nil {
			l.callID = cid.Value()
		}
	}
	l.mu.Unlock()

	if st == StateRinging {
		// A multi-stream offer zips the answer onto every offered section;
		// otherwise fall through to the single-stream path.
		if l.adoptOutboundStreams(call) {
			l.adoptOutboundTextSession(call.RemoteSDP, call.TextRTPSess)
			l.setupTextMedia()
		} else {
			negotiated, remotePT, ok := sipmod.NegotiateCodec(call.RemoteSDP, l.supportedCodecs)
			if !ok {
				return fmt.Errorf("no common codec with remote")
			}
			l.prim.codecType = negotiated
			l.prim.rtpPT = negotiated.PayloadType()
			l.configureAMRWB(l.prim, call.RemoteSDP, remotePT)
			l.configureAMRNB(l.prim, call.RemoteSDP, remotePT)
			l.configureOpus(l.prim, call.RemoteSDP)
			l.configureDTMF(l.prim, call.RemoteSDP)
			l.setupStreamMedia(l.prim)
			l.adoptOutboundTextSession(call.RemoteSDP, call.TextRTPSess)
			l.setupTextMedia()
		}
	} else if !l.RTTNegotiated() {
		// Coming from early-media: adopt the text session if it wasn't
		// already adopted by SetupEarlyMediaOutbound.
		l.adoptOutboundTextSession(call.RemoteSDP, call.TextRTPSess)
		l.setupTextMedia()
	}

	// Pick up session timer params from the outbound call's 200 OK.
	if call.SessionTimer != nil {
		l.mu.Lock()
		l.sessionInterval = call.SessionTimer.Interval
		l.sessionRefresher = call.SessionTimer.Refresher
		l.mu.Unlock()
	}

	l.mu.Lock()
	l.answeredAt = time.Now()
	l.mu.Unlock()
	l.setState(StateConnected)
	l.startSessionTimer()
	return nil
}

func (l *SIPLeg) ID() string    { return l.id }
func (l *SIPLeg) Type() LegType { return l.legType }

// SampleRate reports the rate of the codec the media loops run on. Before
// media starts it reports the negotiated codec's rate.
func (l *SIPLeg) SampleRate() int {
	if lc := l.prim.live(); lc != nil {
		return lc.sampleRate()
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.prim.codecType.SampleRate()
}

func (l *SIPLeg) State() LegState {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.state
}

func (l *SIPLeg) setState(s LegState) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = s
	if s == StateConnected && l.connectedCh != nil {
		l.connectedOnce.Do(func() { close(l.connectedCh) })
	}
}

func (l *SIPLeg) Context() context.Context { return l.ctx }

func (l *SIPLeg) RoomID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.roomID
}

func (l *SIPLeg) SetRoomID(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roomID = id
}

func (l *SIPLeg) AppID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.appID
}

func (l *SIPLeg) SetAppID(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appID = id
}

func (l *SIPLeg) Role() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.role
}

func (l *SIPLeg) SetRole(r string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.role = r
}

// Filters is the leg's resolved audio filter chain, applied to audio arriving
// from this leg before it reaches the room mixer.
func (l *SIPLeg) Filters() []audiofilter.Spec {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.filters
}

// SetFilters must be called before the leg joins a room: the chain is built
// when the mixer participant is created.
func (l *SIPLeg) SetFilters(f []audiofilter.Spec) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.filters = f
}

func (l *SIPLeg) IsMuted() bool             { return l.muted.Load() }
func (l *SIPLeg) SetMuted(m bool)           { l.muted.Store(m) }
func (l *SIPLeg) AcceptDTMF() bool          { return l.acceptDTMF.Load() }
func (l *SIPLeg) SetAcceptDTMF(accept bool) { l.acceptDTMF.Store(accept) }
func (l *SIPLeg) IsDeaf() bool              { return l.deaf.Load() }
func (l *SIPLeg) SetDeaf(d bool)            { l.deaf.Store(d) }

func (l *SIPLeg) CreatedAt() time.Time { return l.createdAt }

func (l *SIPLeg) AnsweredAt() time.Time {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.answeredAt
}

func (l *SIPLeg) SIPHeaders() map[string]string { return l.sipHeaders }
func (l *SIPLeg) Headers() map[string]string    { return l.sipHeaders }

// OriginatingIdentity returns the user and host to place in the From URI when
// VoiceBlender originates a call on this leg's behalf — today only the REFER
// transfer path. For an inbound leg that is the caller's From (the party asking
// for the transfer); for an outbound leg it is the From VoiceBlender itself
// sent. An empty user means no identity is known, leaving the From to sipgo.
//
// No lock: both fields are written once during leg setup, before the leg is
// reachable through the manager.
func (l *SIPLeg) OriginatingIdentity() (user, host string) { return l.originUser, l.originHost }

// SetOriginatingIdentity records the From identity an outbound leg was dialled
// under. Must be called during setup, before the leg is added to the manager.
func (l *SIPLeg) SetOriginatingIdentity(user, host string) {
	l.originUser, l.originHost = user, host
}

// TrunkID returns the trunk this leg arrived on (inbound) or was dialled over
// (outbound), or "" when the leg has no trunk association. The REFER path uses
// it to originate the transfer target over the same trunk.
//
// No lock: written once during leg setup, before the leg is reachable through
// the manager.
func (l *SIPLeg) TrunkID() string { return l.trunkID }

// SetTrunkID records the leg's trunk association. Must be called during setup,
// before the leg is added to the manager.
func (l *SIPLeg) SetTrunkID(id string) { l.trunkID = id }

// SetSRTPMode replaces the server's SDES-SRTP policy for this leg, as a
// trunk's srtp setting does. Empty keeps the server's. Call it before the
// leg negotiates.
func (l *SIPLeg) SetSRTPMode(m sipmod.SRTPMode) {
	if m != "" {
		l.srtpMode = m
	}
}

// AnswerCh returns the channel that is signalled when the REST answer endpoint is called.
func (l *SIPLeg) AnswerCh() <-chan struct{} {
	return l.answerCh
}

// WaitConnected blocks until the leg reaches connected state or the context
// is cancelled. Returns nil if connected, or the context error otherwise.
func (l *SIPLeg) WaitConnected(ctx context.Context) error {
	if l.connectedCh == nil {
		return nil
	}
	select {
	case <-l.connectedCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SignalAnswer signals the leg to answer (called from REST API). preferred
// is an optional codec hint passed to Answer; pass CodecUnknown for none.
func (l *SIPLeg) SignalAnswer(preferred codec.CodecType) {
	l.mu.Lock()
	l.preferredCodec = preferred
	l.mu.Unlock()
	select {
	case l.answerCh <- struct{}{}:
	default:
	}
}

// RemoteOfferCodecs returns the codecs offered by the remote in the inbound
// INVITE SDP, in offer order. Returns nil for outbound legs or when no offer
// has been parsed yet.
func (l *SIPLeg) RemoteOfferCodecs() []codec.CodecType {
	if l.inbound == nil || l.inbound.RemoteSDP == nil {
		return nil
	}
	out := make([]codec.CodecType, len(l.inbound.RemoteSDP.Codecs))
	copy(out, l.inbound.RemoteSDP.Codecs)
	return out
}

// SupportedCodecs returns the engine's supported codecs for this leg, in
// preference order. Used by the REST layer to reject answer/early-media
// requests that name a codec the engine wasn't configured for.
func (l *SIPLeg) SupportedCodecs() []codec.CodecType {
	out := make([]codec.CodecType, len(l.supportedCodecs))
	copy(out, l.supportedCodecs)
	return out
}

// Reject sends a final non-2xx response on an unanswered inbound leg,
// terminating the dialog without ever creating a session. statusCode is the
// SIP status code (e.g. 486, 603); reasonPhrase is the SIP reason phrase
// shown after the status code on the response line.
//
// Only valid on inbound legs in StateRinging or StateEarlyMedia. After
// Reject succeeds the dialog context is cancelled by sipgo, so the
// inbound-call goroutine wakes up and publishes leg.disconnected — if the
// caller wants the disconnect event to carry a specific reason, it should
// call SetDisconnectReason first.
func (l *SIPLeg) Reject(ctx context.Context, statusCode int, reasonPhrase string) error {
	if l.inbound == nil {
		return fmt.Errorf("cannot reject outbound leg")
	}
	l.mu.RLock()
	st := l.state
	l.mu.RUnlock()
	if st != StateRinging && st != StateEarlyMedia {
		return fmt.Errorf("leg is %s, expected ringing or early_media", st)
	}
	var respErr error
	l.rejectOnce.Do(func() {
		l.setState(StateHungUp)
		if err := l.engine.DialogRespond(
			l.inbound.Dialog,
			statusCode, reasonPhrase, nil,
			l.engine.ServerHeader(),
		); err != nil {
			respErr = fmt.Errorf("respond %d: %w", statusCode, err)
			return
		}
		l.cancel()
	})
	return respErr
}

// Challenge sends a 401 Unauthorized with a digest WWW-Authenticate challenge
// on an unanswered inbound leg, terminating the dialog. The credentialed
// re-INVITE arrives as a fresh inbound call (same Call-ID) which the engine
// verifies via VerifyInboundAuth. Like Reject, this is a terminal response on
// the INVITE transaction and is guarded by the same once-gate.
//
// Only valid on inbound legs in StateRinging or StateEarlyMedia.
func (l *SIPLeg) Challenge(ctx context.Context, params sipmod.ChallengeParams) error {
	if l.inbound == nil {
		return fmt.Errorf("cannot challenge outbound leg")
	}
	l.mu.RLock()
	st := l.state
	l.mu.RUnlock()
	if st != StateRinging && st != StateEarlyMedia {
		return fmt.Errorf("leg is %s, expected ringing or early_media", st)
	}
	var respErr error
	l.rejectOnce.Do(func() {
		l.setState(StateHungUp)
		if err := l.engine.ChallengeInvite(l.inbound, params); err != nil {
			respErr = fmt.Errorf("respond 401: %w", err)
			return
		}
		l.cancel()
	})
	return respErr
}

// SetDisconnectReason stores a reason that will be used in the next
// leg.disconnected event published for this leg, in place of the goroutine's
// default. Set by the API DELETE handler before calling Reject or Hangup so
// the user-provided cause flows through to the event.
func (l *SIPLeg) SetDisconnectReason(reason string) {
	l.mu.Lock()
	l.disconnectReason = reason
	l.mu.Unlock()
}

// DisconnectReason returns the override set by SetDisconnectReason, or "" if
// none. Consumed by the inbound-call goroutine when publishing
// leg.disconnected.
func (l *SIPLeg) DisconnectReason() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.disconnectReason
}

// SendRinging sends a 180 Ringing provisional response with no SDP. Only
// valid for inbound legs in StateRinging. May be called multiple times —
// each call emits another 180 (RFC-allowed; receivers tolerate re-sends).
func (l *SIPLeg) SendRinging(ctx context.Context) error {
	if l.inbound == nil {
		return fmt.Errorf("cannot send ringing on outbound leg")
	}
	l.mu.RLock()
	st := l.state
	l.mu.RUnlock()
	if st != StateRinging {
		return fmt.Errorf("leg is %s, not ringing", st)
	}
	// sipgo keeps the last response of the dialog and refuses a BYE unless it
	// is a 2xx, so a 180 must not follow the 200.
	l.provisionalMu.Lock()
	defer l.provisionalMu.Unlock()
	if l.answering {
		return nil
	}
	if err := l.engine.DialogRespond(
		l.inbound.Dialog,
		sip.StatusRinging, "Ringing", nil,
		l.engine.ServerHeader(),
	); err != nil {
		return fmt.Errorf("send 180: %w", err)
	}
	return nil
}

// EnableEarlyMedia sends 183 Session Progress with SDP and sets up the media
// pipeline so audio can flow before the call is answered. Only valid for
// inbound legs in StateRinging.
//
// preferred biases codec selection: when non-zero and present in both the
// remote offer and the supported list, it wins; otherwise selection falls
// back to the default offer-order preference.
func (l *SIPLeg) EnableEarlyMedia(ctx context.Context, preferred codec.CodecType) error {
	if l.inbound == nil {
		return fmt.Errorf("cannot enable early media on outbound leg")
	}

	l.mu.RLock()
	st := l.state
	l.mu.RUnlock()
	if st != StateRinging {
		return fmt.Errorf("leg is %s, not ringing", st)
	}

	answerSDP, err := l.negotiateInboundAnswer(preferred)
	if err != nil {
		return err
	}

	// Store SDP for reuse in Answer()
	l.mu.Lock()
	l.earlyMediaSDP = answerSDP
	l.mu.Unlock()

	// Send 183 Session Progress with SDP
	if err := l.engine.DialogRespond(
		l.inbound.Dialog,
		sip.StatusSessionInProgress, "Session Progress",
		answerSDP,
		sip.NewHeader("Content-Type", "application/sdp"),
		l.engine.ServerHeader(),
	); err != nil {
		l.closeAllStreams()
		return fmt.Errorf("send 183: %w", err)
	}

	l.startAcceptedStreams()
	l.setupTextMedia()
	l.setState(StateEarlyMedia)
	return nil
}

// Answer sends 200 OK to the inbound INVITE. Codec selection respects any
// hint set via SignalAnswer; a CodecUnknown hint falls back to the default
// offer-order preference. The hint is ignored when the leg is already in
// StateEarlyMedia (the codec was locked in at 183).
func (l *SIPLeg) Answer(ctx context.Context) error {
	if l.inbound == nil {
		return fmt.Errorf("cannot answer outbound leg")
	}
	l.provisionalMu.Lock()
	l.answering = true
	l.provisionalMu.Unlock()

	// If early media is active, reuse the existing SDP and RTP session.
	l.mu.RLock()
	sdp := l.earlyMediaSDP
	st := l.state
	preferred := l.preferredCodec
	l.mu.RUnlock()

	if st == StateEarlyMedia && sdp != nil {
		if l.sessionInterval > 0 {
			// Use Respond to include session timer headers.
			headers := append([]sip.Header{sip.NewHeader("Content-Type", "application/sdp")},
				sipmod.SessionTimerHeaders(l.sessionInterval, l.sessionRefresher)...)
			if err := l.engine.DialogRespond(l.inbound.Dialog, sip.StatusOK, "OK", sdp,
				append(headers, l.engine.ServerHeader())...,
			); err != nil {
				return fmt.Errorf("respond SDP: %w", err)
			}
		} else {
			if err := l.engine.DialogRespond(l.inbound.Dialog, sip.StatusOK, "OK", sdp,
				sip.NewHeader("Content-Type", "application/sdp"),
				l.engine.ServerHeader(),
			); err != nil {
				return fmt.Errorf("respond SDP: %w", err)
			}
		}
		l.mu.Lock()
		l.answeredAt = time.Now()
		l.mu.Unlock()
		l.setState(StateConnected)
		l.startSessionTimer()
		return nil
	}

	// Normal answer path from ringing state.

	answerSDP, err := l.negotiateInboundAnswer(preferred)
	if err != nil {
		return err
	}

	// Send 200 OK with SDP answer
	if l.sessionInterval > 0 {
		// Include session timer headers in 200 OK.
		headers := append([]sip.Header{sip.NewHeader("Content-Type", "application/sdp")},
			sipmod.SessionTimerHeaders(l.sessionInterval, l.sessionRefresher)...)
		if err := l.engine.DialogRespond(l.inbound.Dialog, sip.StatusOK, "OK", answerSDP,
			append(headers, l.engine.ServerHeader())...,
		); err != nil {
			l.closeAllStreams()
			return fmt.Errorf("respond SDP: %w", err)
		}
	} else {
		if err := l.engine.DialogRespond(l.inbound.Dialog, sip.StatusOK, "OK", answerSDP,
			sip.NewHeader("Content-Type", "application/sdp"),
			l.engine.ServerHeader(),
		); err != nil {
			l.closeAllStreams()
			return fmt.Errorf("respond SDP: %w", err)
		}
	}

	l.startAcceptedStreams()
	l.setupTextMedia()
	l.mu.Lock()
	l.answeredAt = time.Now()
	l.mu.Unlock()
	l.setState(StateConnected)
	l.startSessionTimer()
	return nil
}

// defaultAMRWBEncoderMode is the AMR-WB speech mode used when the engine does
// not supply one (e.g. legs built without an engine in tests). 8 = 23.85 kbit/s.
const defaultAMRWBEncoderMode = 8

// defaultAMRNBEncoderMode is the AMR-NB speech mode used when the engine does
// not supply one. 7 = 12.2 kbit/s (GSM-EFR-equivalent, highest AMR-NB quality).
const defaultAMRNBEncoderMode = 7

// configureAMRWB records AMR-WB-specific negotiation results: the remote send
// PT and the payload framing (octet-aligned vs bandwidth-efficient) read from
// the peer's fmtp, plus the configured encoder mode. No-op for other codecs.
func (l *SIPLeg) configureAMRWB(s *mediaStream, remoteSDP *sipmod.SDPMedia, remotePT uint8) {
	if s.codecType != codec.CodecAMRWB {
		return
	}
	s.rtpSendPT = remotePT
	s.amrwbMode = defaultAMRWBEncoderMode
	if l.engine != nil {
		s.amrwbMode = l.engine.AMRWBMode()
	}
	s.amrwbModeSet = ""
	s.amrModeChangePeriod, s.amrModeChangeNeighbor = 1, false
	if remoteSDP != nil {
		fmtp := remoteSDP.CodecFmtp[codec.CodecAMRWB]
		s.amrwbOctetAligned = sipmod.AMRWBOctetAligned(fmtp)
		s.amrModeChangePeriod = sipmod.AMRModeChangePeriod(fmtp)
		s.amrModeChangeNeighbor = sipmod.AMRModeChangeNeighbor(fmtp)
		// Honor the peer's mode-set: clamp our (ceiling) transmit mode to it and
		// echo it back in our answer per RFC 4867.
		if modeSet := sipmod.AMRWBModeSet(fmtp); len(modeSet) > 0 {
			s.amrwbMode = sipmod.ClampAMRWBMode(s.amrwbMode, modeSet)
			s.amrwbModeSet = sipmod.FormatAMRWBModeSet(modeSet)
		}
	}
}

// configureAMRNB mirrors configureAMRWB for the narrowband variant. No-op when
// the negotiated codec is not AMR-NB. AMR-NB modes span 0..7.
func (l *SIPLeg) configureAMRNB(s *mediaStream, remoteSDP *sipmod.SDPMedia, remotePT uint8) {
	if s.codecType != codec.CodecAMRNB {
		return
	}
	s.rtpSendPT = remotePT
	s.amrnbMode = defaultAMRNBEncoderMode
	if l.engine != nil {
		s.amrnbMode = l.engine.AMRNBMode()
	}
	s.amrnbModeSet = ""
	s.amrModeChangePeriod, s.amrModeChangeNeighbor = 1, false
	if remoteSDP != nil {
		fmtp := remoteSDP.CodecFmtp[codec.CodecAMRNB]
		s.amrnbOctetAligned = sipmod.AMRNBOctetAligned(fmtp)
		s.amrModeChangePeriod = sipmod.AMRModeChangePeriod(fmtp)
		s.amrModeChangeNeighbor = sipmod.AMRModeChangeNeighbor(fmtp)
		if modeSet := sipmod.AMRNBModeSet(fmtp); len(modeSet) > 0 {
			s.amrnbMode = sipmod.ClampAMRNBMode(s.amrnbMode, modeSet)
			s.amrnbModeSet = sipmod.FormatAMRNBModeSet(modeSet)
		}
	}
}

// configureOpus records the encoder shaping for the peer's Opus fmtp: the
// configured bitrate capped by its maxaveragebitrate, and its maxplaybackrate.
// No-op for other codecs.
func (l *SIPLeg) configureOpus(s *mediaStream, remoteSDP *sipmod.SDPMedia) {
	if s.codecType != codec.CodecOpus {
		return
	}
	bitrate := 0
	if l.engine != nil {
		bitrate = l.engine.OpusBitrate()
	}
	var fmtp string
	if remoteSDP != nil {
		fmtp = remoteSDP.CodecFmtp[codec.CodecOpus]
	}
	s.opus = sipmod.OpusSendParams(fmtp, bitrate)
}

// configureDTMF picks the telephone-event PT and clock rate for outbound DTMF
// from the remote SDP, honouring whatever the peer advertised (RFC 3264
// offer/answer). RFC 4733 recommends matching the audio codec's clock rate,
// but real phones disagree — MicroSIP pairs AMR-WB with telephone-event/16000,
// Fanvil pairs it with telephone-event/8000 — so we trust the peer rather
// than impose a rate. When the peer advertised several, the one at the codec's
// clock rate wins. Falls back to PT 101 at the codec-conventional rate when no
// telephone-event was offered.
func (l *SIPLeg) configureDTMF(s *mediaStream, remoteSDP *sipmod.SDPMedia) {
	s.dtmfSendPT = 101
	s.dtmfClockRate = sipmod.TelephoneEventClockRate(s.codecType)
	s.dtmfRecvPTs = nil
	if remoteSDP == nil {
		return
	}
	if pt, rate, ok := remoteSDP.DTMFEventForCodec(s.codecType); ok {
		s.dtmfSendPT = pt
		s.dtmfClockRate = rate
	}
	// Accept ingress DTMF on every telephone-event PT the peer advertised, not
	// just the conventional pair. An empty map keeps the legacy 100/101 default.
	if len(remoteSDP.DTMFEventPTs) > 0 {
		s.dtmfRecvPTs = make(map[uint8]int, len(remoteSDP.DTMFEventPTs))
		for pt, rate := range remoteSDP.DTMFEventPTs {
			s.dtmfRecvPTs[pt] = rate
		}
	}
}

func (l *SIPLeg) setupStreamMedia(s *mediaStream) {
	enc, dec, err := l.buildCodecPair(s)
	if err != nil {
		l.log.Error("create codec failed", "codec", s.codecType, "error", err)
		return
	}
	// Publish what the loops will run on before they start. The codec lives
	// only here: a second copy on the stream would drift from it the first time
	// a re-INVITE renegotiated.
	s.liveCodec.Store(snapshotCodec(s, enc, dec))
	if s.rtpSess != nil {
		s.rtpSess.SetClockRate(s.codecType.ClockRate())
		if l.engine != nil {
			s.rtpSess.StartRTCP(l.engine.RTCPInterval())
		}
	}

	s.inFrames = make(chan []byte, 5)
	s.outFrames = make(chan []byte, 5)
	s.dtmfCh = make(chan string, 5)

	// Construct the jitter buffer if enabled.
	if s.jbTargetMs > 0 {
		s.jb = jitter.NewMs(s.jbTargetMs, s.jbMaxMs, 20)
	}

	l.log.Info("SIP leg media setup",
		"leg_id", l.id,
		"stream_id", s.id,
		"codec", s.codecType.String(),
		"payload_type", s.rtpPT,
		"sample_rate", s.codecType.SampleRate(),
		"clock_rate", s.codecType.ClockRate(),
		"jitter_buffer_ms", s.jbTargetMs,
		"direction", s.negotiatedDir,
	)

	if s.receives() {
		go l.readLoop(s)
		if s.jb != nil {
			go l.popLoop(s)
		}
	}
	// A recvonly or inactive stream must not transmit (RFC 3264 §6.1), so it
	// gets no writeLoop at all rather than a muted one.
	if s.sends() {
		go l.writeLoop(s)
	}
}

// popLoop drains the jitter buffer at a fixed 20 ms cadence and pushes the
// resulting PCM frame (or concealment, then silence, on underrun) into
// inFrames. Runs only when an ingress jitter buffer is enabled; otherwise
// readLoop pushes directly.
func (l *SIPLeg) popLoop(s *mediaStream) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	var plc playoutConcealer
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
		}
		// On warm-up or underrun pop still returns a frame, concealed or
		// silent, so the mixer's downstream pull finds something at this tick.
		pcm := plc.pop(s)
		select {
		case s.inFrames <- pcm:
		default:
			// Consumer behind — drop oldest (same overflow policy as the
			// passthrough path used to have).
			select {
			case <-s.inFrames:
			default:
			}
			s.inFrames <- pcm
		}
	}
}

// recoverLoop logs a panic on the named loop goroutine.
func (l *SIPLeg) recoverLoop(loop string) {
	if r := recover(); r != nil {
		l.log.Error(loop+" panic",
			"leg_id", l.id,
			"panic", r,
			"stack", string(debug.Stack()),
		)
	}
}

// recoverLoopAndHangup is recoverLoop for audio-pipeline loops that must
// also hang up the leg after a panic, since further operation is unsafe.
func (l *SIPLeg) recoverLoopAndHangup(loop string) {
	if r := recover(); r != nil {
		l.log.Error(loop+" panic, hanging up leg",
			"leg_id", l.id,
			"panic", r,
			"stack", string(debug.Stack()),
		)
		_ = l.Hangup(context.Background())
	}
}

// recoverStreamLoop contains a panic to the stream that raised it. The primary
// stream carries the call, so its failure still hangs the leg up; a secondary
// stream is torn down on its own and the call continues.
func (l *SIPLeg) recoverStreamLoop(s *mediaStream, loop string) {
	if s.primary {
		l.recoverLoopAndHangup(loop)
		return
	}
	if r := recover(); r != nil {
		l.log.Error(loop+" panic, closing stream",
			"leg_id", l.id,
			"stream_id", s.id,
			"panic", r,
			"stack", string(debug.Stack()),
		)
		l.closeStream(s)
	}
}

// closeStream stops a secondary stream's media and releases its RTP port. The
// slot keeps its m-line position as a tombstone so subsequent offers stay
// RFC 3264-conformant.
func (l *SIPLeg) closeStream(s *mediaStream) {
	if s.primary {
		return
	}
	l.mu.Lock()
	for i, cur := range l.streams {
		if cur == s {
			l.streams = append(l.streams[:i:i], l.streams[i+1:]...)
			break
		}
	}
	if slot, ok := l.mlines.ByStreamID(s.id); ok {
		l.mlines.Tombstone(slot.Index)
	}
	l.mu.Unlock()
	s.close()
}

// rtpDeadline is when silence since lastRead ends the media session. Many
// phones send no RTP until the call is answered, so the clock starts then.
func (l *SIPLeg) rtpDeadline(lastRead time.Time) time.Time {
	l.mu.RLock()
	idle, answered := l.rtpIdle, l.answeredAt
	l.mu.RUnlock()
	if idle == 0 {
		idle = rtpTimeout
	}
	switch {
	case answered.IsZero():
		lastRead = time.Now()
	case answered.After(lastRead):
		lastRead = answered
	}
	return lastRead.Add(idle)
}

// readLoop reads RTP packets from the UDP socket, decodes audio, and pushes
// native-rate PCM frames into inFrames.
func (l *SIPLeg) readLoop(s *mediaStream) {
	defer l.recoverStreamLoop(s, "readLoop")
	// Reused across packets: nothing below keeps the packet, its payload or
	// the decoded samples.
	pkt := &rtp.Packet{}
	var decoded []int16
	// The gap filler follows the live decoder. A jitter buffer orders by
	// sequence number and has no slot for a frame that never had a packet, so
	// with one the filler runs for Opus only: its decoder must be told of a
	// loss, and a lost packet does have a slot.
	var (
		gapDec codec.Decoder
		gaps   *gapFiller
	)
	emit := func(seq uint16, samples []int16) { l.deliverInbound(s, seq, samples) }
	lastRead := time.Now()
	for {
		// Set read deadline for RTP timeout detection.
		// When held, use a very long deadline (beyond hold timer) to avoid
		// false RTP timeouts since no RTP is expected while on hold.
		l.mu.RLock()
		isHeld := l.held
		l.mu.RUnlock()
		var gapDue bool
		if isHeld {
			s.rtpSess.SetReadDeadline(time.Now().Add(2*time.Hour + time.Minute))
		} else {
			deadline := l.rtpDeadline(lastRead)
			if gaps != nil {
				if at, ok := gaps.deadline(); ok && at.Before(deadline) {
					deadline, gapDue = at, true
				}
			}
			s.rtpSess.SetReadDeadline(deadline)
		}

		err := s.rtpSess.ReadRTPInto(pkt)
		var netErr net.Error
		if err != nil && errors.As(err, &netErr) && netErr.Timeout() && gapDue {
			select {
			case <-l.ctx.Done():
				return
			default:
			}
			// A renegotiation may have replaced the decoder, and its rate.
			if lc := s.live(); lc != nil && lc.decoder == gapDec {
				gaps.tick(time.Now(), emit)
			} else {
				gaps = nil
			}
			continue
		}
		if err == nil || (errors.Is(err, sipmod.ErrNotRTP) && !errors.Is(err, sipmod.ErrSRTPAuth)) {
			lastRead = time.Now()
		}
		if err != nil {
			select {
			case <-l.ctx.Done():
				return
			default:
			}
			// Non-RTP packets (RTCP, STUN) fail unmarshal — skip them.
			if errors.Is(err, sipmod.ErrNotRTP) {
				continue
			}
			// Check for read deadline timeout (no RTP received).
			if errors.As(err, &netErr) && netErr.Timeout() {
				// The leg may have been answered while the read was blocked.
				if time.Now().Before(l.rtpDeadline(lastRead)) {
					continue
				}
				l.log.Info("RTP timeout", "leg_id", l.id, "stream_id", s.id, "timeout", rtpTimeout)
				// Only the primary stream's silence means the call is dead; a
				// secondary stream going quiet just closes that stream.
				if !s.primary {
					l.closeStream(s)
					return
				}
				l.mu.RLock()
				cb := l.onRTPTimeout
				l.mu.RUnlock()
				if cb != nil {
					cb()
				}
				return
			}
			l.log.Debug("readLoop: ReadRTP error", "error", err)
			return
		}

		// Track sequence number on ALL valid RTP packets (including DTMF,
		// comfort noise, etc.) since they share the same sequence number space.
		l.trackRTPSeq(s, &pkt.Header)

		// The live configuration is re-read per packet so a mid-call
		// renegotiation takes effect on the very next packet, and so the PT
		// tests and the decode below always come from the same value.
		lc := s.live()
		if lc == nil {
			continue
		}

		// Handle DTMF telephone-event on whichever PTs the peer advertised
		// (falling back to the conventional 101 = 8kHz, 100 = 48kHz for Opus).
		if lc.acceptsDTMFPT(pkt.PayloadType) {
			ev, err := sipmod.DecodeDTMFEvent(pkt.Payload)
			if err != nil {
				continue
			}
			// Only fire callback on end-of-event. RFC 4733 senders retransmit
			// end-of-event 3 times with the same timestamp — deduplicate on it.
			if ev.EndOfEvent && pkt.Timestamp != s.lastDTMFTS {
				s.lastDTMFTS = pkt.Timestamp
				digit, ok := sipmod.DTMFEventToDigit(ev.Event)
				if ok {
					l.mu.RLock()
					cb := l.onDTMF
					l.mu.RUnlock()
					if cb != nil {
						cb(digit)
					}
				}
			}
			continue
		}

		// Skip packets that don't match the negotiated codec PT (e.g.
		// comfort noise, keep-alive, or other non-audio PTs).
		if pkt.PayloadType != lc.rtpPT {
			continue
		}

		// Skip empty payloads (some endpoints send marker-only packets).
		if len(pkt.Payload) == 0 {
			continue
		}

		// Update jitter on audio packets only (DTMF retransmits share
		// timestamps, which would spike the jitter estimate).
		l.updateRTPJitter(s, lc, pkt, time.Now())

		if lc.decoder != gapDec {
			gapDec, gaps = lc.decoder, nil
			if s.jb == nil || lc.codecType == codec.CodecOpus {
				gaps = newGapFiller(lc.decoder, lc.samplesPerFrame)
			}
			// A jitter buffer has a slot for every fill. A mixer has none
			// for one that comes after its tick.
			if gaps != nil && s.jb == nil && concealedAtPlayout(lc.codecType) {
				gaps.queued = s.playoutQueued
			}
		}
		if gaps != nil && gaps.before(pkt.SSRC, pkt.Timestamp, pkt.SequenceNumber, pkt.Payload, emit) {
			continue
		}

		// Decode audio payload
		samples, err := codec.DecodeInto(lc.decoder, decoded, pkt.Payload)
		if err != nil {
			head := pkt.Payload
			if len(head) > 8 {
				head = head[:8]
			}
			l.log.Debug("readLoop: decode error", "error", err,
				"pt", pkt.PayloadType, "expected_pt", lc.rtpPT,
				"payload_len", len(pkt.Payload), "payload_head", fmt.Sprintf("%x", head),
				"seq", pkt.SequenceNumber)
			continue
		}

		decoded = samples
		if gaps != nil {
			gaps.after(pkt.SSRC, pkt.Timestamp, len(samples), time.Now())
			gaps.joinTo(samples)
		}
		l.deliverInbound(s, pkt.SequenceNumber, samples)
	}
}

// deliverInbound hands decoded native-rate samples to the incoming taps and
// then to the jitter buffer (keyed by seq) or straight to inFrames.
func (l *SIPLeg) deliverInbound(s *mediaStream, seq uint16, samples []int16) {
	pcm := samplesToBytes(samples)

	l.mu.RLock()
	tap := s.inTap
	at := s.amdTap
	srcTap := s.srcInTap
	st := s.speakingTap
	l.mu.RUnlock()
	if tap != nil {
		tap.Write(pcm)
	}
	if at != nil {
		at.Write(pcm)
	}
	if srcTap != nil {
		srcTap.Write(pcm)
	}
	if st != nil {
		st.Write(pcm)
	}

	// Route to jitter buffer if enabled, otherwise push directly to
	// inFrames with drop-oldest-on-overflow.
	if s.jb != nil {
		s.jb.Push(seq, pcm)
		return
	}
	select {
	case s.inFrames <- pcm:
	default:
		select {
		case <-s.inFrames:
		default:
		}
		s.inFrames <- pcm
	}
}

// trackRTPSeq counts every RTP packet (audio, DTMF, CN): they share one
// sequence space.
func (l *SIPLeg) trackRTPSeq(s *mediaStream, h *rtp.Header) {
	s.rtpStatsMu.Lock()
	s.rtpUncounted = !s.rtpRecv.Update(h.SSRC, h.SequenceNumber)
	s.rtpStatsMu.Unlock()
}

// rtpArrival converts t to RTP clock units. Scaling seconds and nanoseconds
// separately keeps the product inside int64.
func rtpArrival(t time.Time, clockRate int64) int64 {
	ns := t.UnixNano()
	return ns/1e9*clockRate + ns%1e9*clockRate/1e9
}

// updateRTPJitter updates inter-arrival jitter (RFC 3550 §A.8) on audio
// packets only. DTMF end-of-event retransmits share the same RTP timestamp,
// which would spike the jitter estimate if included.
func (l *SIPLeg) updateRTPJitter(s *mediaStream, lc *liveCodec, pkt *rtp.Packet, now time.Time) {
	transit := rtpArrival(now, int64(lc.codecType.ClockRate())) - int64(pkt.Timestamp)

	s.rtpStatsMu.Lock()
	defer s.rtpStatsMu.Unlock()
	// A stray's timestamp is as unreliable as its sequence number.
	if s.rtpUncounted {
		return
	}
	// A new SSRC or sequence restart brings unrelated timestamps.
	run := s.rtpRecv.Run()
	if run != 0 && run == s.rtpJitterRun {
		d := transit - s.rtpLastTransit
		if d < 0 {
			d = -d
		}
		s.rtpJitter += (float64(d) - s.rtpJitter) / 16
	}
	s.rtpLastTransit = transit
	s.rtpJitterRun = run
}

// RTPStats returns inbound stream quality metrics and a MOS estimate.
func (l *SIPLeg) RTPStats() RTPStats {
	lc := l.prim.live()
	if lc == nil {
		return RTPStats{}
	}

	l.prim.rtpStatsMu.Lock()
	received := l.prim.rtpRecv.Received()
	expected := l.prim.rtpRecv.Expected()
	lost := l.prim.rtpRecv.Lost()
	jitter := l.prim.rtpJitter
	l.prim.rtpStatsMu.Unlock()

	if received < 2 {
		return RTPStats{}
	}
	var outbound *OutboundRTPStats
	l.mu.RLock()
	sess := l.prim.rtpSess
	l.mu.RUnlock()
	if sess != nil {
		if rep, ok := sess.RTCPReport(); ok {
			outbound = &OutboundRTPStats{
				PacketsSent: rep.PacketsSent,
				PacketsLost: rep.PacketsLost,
				JitterMs:    math.Round(rep.JitterMs*100) / 100,
				RTTMs:       math.Round(float64(rep.RTT)/float64(time.Millisecond)*100) / 100,
			}
		}
	}

	lossRate := float64(lost) / float64(expected)
	jitterMs := jitter / float64(lc.codecType.ClockRate()) * 1000

	return RTPStats{
		PacketsReceived: received,
		PacketsLost:     lost,
		JitterMs:        math.Round(jitterMs*100) / 100,
		MOSScore:        calculateMOS(lossRate, jitterMs),
		Outbound:        outbound,
	}
}

// writeLoop sends RTP packets on a 20ms ticker.
func (l *SIPLeg) writeLoop(s *mediaStream) {
	defer l.recoverStreamLoop(s, "writeLoop")

	const ptime = 20 * time.Millisecond

	ticker := time.NewTicker(ptime)
	defer ticker.Stop()

	ssrc := rand.Uint32()
	var seqNum uint16
	var timestamp uint32
	// silenceFrame is rebuilt whenever the frame size changes, which a
	// renegotiation to a different rate does.
	var silenceFrame []byte
	var (
		samples []int16
		encoded []byte
		wire    []byte
		pkt     rtp.Packet
	)

	// A send can fail for a moment (a firewall, a full buffer); the frame is
	// then lost but the stream goes on. A closed socket means the stream ended.
	var sendFailures int
	sendFailed := func(err error) (stop bool) {
		if errors.Is(err, net.ErrClosed) {
			return true
		}
		if sendFailures == 0 {
			l.log.Error("writeLoop: RTP send failed", "leg_id", l.id, "stream_id", s.id, "error", err)
		}
		sendFailures++
		return false
	}
	sendOK := func() {
		if sendFailures > 0 {
			l.log.Info("writeLoop: RTP sends resumed", "leg_id", l.id, "stream_id", s.id, "failed", sendFailures)
			sendFailures = 0
		}
	}

	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
		}

		// Everything codec-shaped is re-read per tick: a re-INVITE can change
		// the encoder, the payload type and the framing under a running loop.
		lc := s.live()
		if lc == nil {
			continue
		}
		pcmFrameBytes := lc.pcmFrameBytes
		samplesPerFrame := lc.samplesPerFrame
		telephoneEventPT := lc.dtmfSendPT
		dtmfSamplesPerPkt := lc.dtmfSamplesPerPkt
		pt := lc.sendPT
		if len(silenceFrame) != pcmFrameBytes {
			silenceFrame = make([]byte, pcmFrameBytes)
		}

		// When held, stop sending RTP — the remote is not listening.
		// Drain any queued outFrames so writers don't block.
		l.mu.RLock()
		isHeld := l.held
		l.mu.RUnlock()
		if isHeld {
			select {
			case <-s.outFrames:
			default:
			}
			timestamp += samplesPerFrame
			continue
		}

		// Check for pending DTMF digits.
		var dtmfDigits string
		select {
		case dtmfDigits = <-s.dtmfCh:
		default:
		}

		if dtmfDigits != "" {
			for _, ch := range dtmfDigits {
				pkts := sipmod.GenerateDTMFPackets(ch, telephoneEventPT, ssrc, seqNum, timestamp, dtmfSamplesPerPkt)
				for i, pkt := range pkts {
					if err := s.rtpSess.WriteRTP(pkt); err != nil {
						if sendFailed(err) {
							return
						}
					} else {
						sendOK()
					}
					seqNum++

					// Wait for next tick (except after last packet)
					if i < len(pkts)-1 {
						select {
						case <-l.ctx.Done():
							return
						case <-ticker.C:
						}
					}
				}
				// Advance timestamp past the DTMF event duration
				timestamp += samplesPerFrame * uint32(len(pkts))
			}
			continue
		}

		// Normal audio frame.
		var frame []byte
		select {
		case frame = <-s.outFrames:
		default:
			frame = silenceFrame
		}
		// A frame sized for the previous codec is one the room queued before it
		// learned the rate changed. Encoding it would emit a burst at the wrong
		// speed, so it is dropped in favour of a beat of silence.
		if len(frame) != pcmFrameBytes {
			frame = silenceFrame
		}

		// Write to outgoing tap (for recording) before encoding.
		l.mu.RLock()
		oTap := s.outTap
		srcOut := s.srcOutTap
		l.mu.RUnlock()
		if oTap != nil {
			oTap.Write(frame)
		}
		if srcOut != nil {
			srcOut.Write(frame)
		}

		// Parse PCM bytes to int16 samples (already at native rate)
		samples = bytesToSamplesInto(samples, frame)

		out, err := codec.EncodeInto(lc.encoder, encoded, samples)
		if err != nil {
			l.log.Error("writeLoop: encode failed", "error", err)
			return
		}
		encoded = out
		if len(encoded) == 0 {
			// DTX: nothing is sent for this frame, but its 20 ms still elapse.
			timestamp += samplesPerFrame
			continue
		}
		var marker bool
		if d, ok := lc.encoder.(codec.DTXEncoder); ok {
			marker = d.Talkspurt()
		}

		pkt = rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				Marker:         marker,
				PayloadType:    pt,
				SequenceNumber: seqNum,
				Timestamp:      timestamp,
				SSRC:           ssrc,
			},
			Payload: encoded,
		}
		if wire, err = s.rtpSess.WriteRTPBuf(&pkt, wire); err != nil {
			if sendFailed(err) {
				return
			}
		} else {
			sendOK()
		}
		seqNum++
		timestamp += samplesPerFrame
	}
}

// Hangup transitions the leg to StateHungUp and (exactly once) sends a BYE
// on the underlying SIP dialog. State transition, context cancel, RTP-session
// close, and timer cleanup happen on every call (idempotent operations); the
// SIP BYE is gated by sync.Once so concurrent termination paths cannot emit
// duplicate BYEs.
func (l *SIPLeg) Hangup(ctx context.Context) error {
	l.setState(StateHungUp)
	// Cancel up front so downstream goroutines unblock without waiting on BYE.
	l.cancel()

	l.mu.Lock()
	if l.holdTimer != nil {
		l.holdTimer.Stop()
		l.holdTimer = nil
	}
	l.mu.Unlock()
	l.stopSessionTimer()

	for _, s := range l.audioStreams() {
		s.close()
	}
	if l.textRtpSess != nil {
		l.textRtpSess.Close()
	}

	// BYE is fire-and-forget so a non-responsive peer can't stall callers.
	l.byeOnce.Do(func() {
		go func(inbound *sipmod.InboundCall, outbound *sipmod.OutboundCall) {
			defer close(l.byeDoneCh())
			byeCtx, byeCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer byeCancel()
			if inbound != nil {
				l.engine.Bye(byeCtx, inbound.Dialog)
			} else if outbound != nil {
				l.engine.Bye(byeCtx, outbound.Dialog)
			}
		}(l.inbound, l.outbound)
	})
	return nil
}

// ByeDone is closed once the BYE sent by Hangup has completed or timed out.
// It stays open until Hangup has run.
func (l *SIPLeg) ByeDone() <-chan struct{} { return l.byeDoneCh() }

func (l *SIPLeg) byeDoneCh() chan struct{} {
	l.byeMu.Lock()
	defer l.byeMu.Unlock()
	if l.byeDone == nil {
		l.byeDone = make(chan struct{})
	}
	return l.byeDone
}

// ClaimDisconnect returns true on the first caller and false on every
// subsequent caller. Termination paths use this gate so only one publishes
// leg.disconnected, even when DELETE racing with remote BYE or RTP timeout.
func (l *SIPLeg) ClaimDisconnect() bool {
	return l.disconnectDone.CompareAndSwap(false, true)
}

// sipReader reads PCM frames from the inFrames channel.
type sipReader struct {
	frames <-chan []byte
	ctx    context.Context
	buf    []byte
}

func (r *sipReader) Read(p []byte) (int, error) {
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		return n, nil
	}
	select {
	case frame := <-r.frames:
		n := copy(p, frame)
		if n < len(frame) {
			r.buf = frame[n:]
		}
		return n, nil
	case <-r.ctx.Done():
		return 0, io.EOF
	}
}

// sipWriter sends PCM frames into SIPLeg's outFrames channel.
type sipWriter struct {
	frames chan<- []byte
	ctx    context.Context
}

func (w *sipWriter) Write(p []byte) (int, error) {
	frame := make([]byte, len(p))
	copy(frame, p)
	select {
	case w.frames <- frame:
		return len(p), nil
	case <-w.ctx.Done():
		return 0, io.ErrClosedPipe
	}
}

func (l *SIPLeg) AudioReader() io.Reader {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.prim.inFrames == nil {
		return nil
	}
	return &sipReader{frames: l.prim.inFrames, ctx: l.ctx}
}

func (l *SIPLeg) AudioWriter() io.Writer {
	if l.prim.outFrames == nil {
		return nil
	}
	return &sipWriter{frames: l.prim.outFrames, ctx: l.ctx}
}

// SetInTap sets a writer that receives a copy of every decoded incoming PCM
// frame (before it enters inFrames). Used for standalone leg recording.
func (l *SIPLeg) SetInTap(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.inTap = w
}

// ClearInTap removes the incoming tap.
func (l *SIPLeg) ClearInTap() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.inTap = nil
}

// SetOutTap sets a writer that receives a copy of every outgoing PCM frame
// (including silence) from the writeLoop. Used for standalone leg recording.
func (l *SIPLeg) SetOutTap(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.outTap = w
}

// ClearOutTap removes the outgoing tap.
func (l *SIPLeg) ClearOutTap() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.outTap = nil
}

// SetAMDTap sets a writer that receives decoded incoming PCM for answering
// machine detection. Separate from inTap so AMD and recording can coexist.
func (l *SIPLeg) SetAMDTap(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.amdTap = w
}

// ClearAMDTapIf removes the AMD tap only if w is the writer currently
// installed, reporting whether it was. A second AMD start replaces the tap
// outright, so an unconditional clear would let the superseded analysis rip out
// the live one's tap when its own deadline expires. The identity check makes
// the clear a no-op for a writer that no longer owns the slot.
func (l *SIPLeg) ClearAMDTapIf(w io.Writer) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.prim.amdTap != w {
		return false
	}
	l.prim.amdTap = nil
	return true
}

// OwnsAMDTap reports whether w is the AMD tap currently installed, without
// clearing it. A machine verdict keeps its tap installed through the beep
// window, so it gates its publish on ownership through this check rather than
// the clearing ClearAMDTapIf.
func (l *SIPLeg) OwnsAMDTap(w io.Writer) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.prim.amdTap == w
}

// SetSpeakingTap sets a writer that receives decoded incoming PCM for
// voice activity detection.
func (l *SIPLeg) SetSpeakingTap(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.speakingTap = w
}

// ClearSpeakingTap removes the speaking detection tap.
func (l *SIPLeg) ClearSpeakingTap() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prim.speakingTap = nil
}

func (l *SIPLeg) OnDTMF(f func(digit rune)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onDTMF = f
}

// OnRTPTimeout sets a callback that fires when no RTP packets are received
// within the timeout period (30s). Called at most once.
func (l *SIPLeg) OnRTPTimeout(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onRTPTimeout = f
}

// Deprecated: use ApplyRemoteOffer, which also re-applies the peer's media
// address. Retained for callers that only have a direction string.
//
// ReInviteAnswerSDP builds an SDP body for responding to a remote re-INVITE.
// The direction is mirrored: if the remote sent "sendonly" (hold), we respond
// with "recvonly"; if "sendrecv" we respond with "sendrecv".
func (l *SIPLeg) ReInviteAnswerSDP(remoteDirection string) []byte {
	l.mu.RLock()
	defer l.mu.RUnlock()

	// Mirror the direction: remote sendonly → we recvonly, etc.
	ourDirection := "sendrecv"
	switch remoteDirection {
	case "sendonly":
		ourDirection = "recvonly"
	case "recvonly":
		ourDirection = "sendonly"
	case "inactive":
		ourDirection = "inactive"
	}

	if l.prim.rtpSess == nil {
		return nil
	}
	return sipmod.GenerateReInviteSDP(l.sdpConfig(), l.prim.codecType, l.prim.rtpPT, ourDirection)
}

// ApplyRemoteOffer processes a peer's re-INVITE/UPDATE offer and returns the
// SDP answer plus the offered direction (empty when the body carried none).
// An offer with no acceptable audio section changes nothing and returns
// sipmod.ErrNotAcceptable, so the caller can answer 488.
//
// Unlike the direction-only path it replaces, this re-applies the peer's media
// address: an SBC that re-anchors media on a re-INVITE used to leave the call
// one-way because nothing ever called SetRemote again.
func (l *SIPLeg) ApplyRemoteOffer(body []byte) (answer []byte, direction string, err error) {
	if len(body) == 0 {
		// A session-timer refresh with no offer: nothing to renegotiate.
		return nil, "", nil
	}

	remote, err := sipmod.ParseSDP(body)
	if err != nil {
		l.log.Warn("re-offer: parse SDP failed", "leg_id", l.id, "error", err)
		return l.reInviteSDP(sipmod.DirSendRecv), "", nil
	}

	// Re-plan the whole offer rather than just echoing a direction: a re-offer
	// may add or remove sections, and RFC 3264 §6 requires the answer to match
	// it section for section either way.
	textIdx := -1
	if l.textRtpSess != nil {
		textIdx = offeredTextMLine(remote, l.srtpMode)
	}
	plans := sipmod.PlanAnswer(remote, l.answerOptions(codec.CodecUnknown, textIdx))
	if len(sipmod.AcceptedAudio(plans)) == 0 {
		l.log.Warn("re-offer: no acceptable audio section, rejecting",
			"leg_id", l.id, "srtp_mode", l.srtpMode)
		return nil, "", sipmod.ErrNotAcceptable
	}

	direction = remote.Direction
	l.applyRemoteAudio(remote)
	if textIdx >= 0 && remote.Text != nil {
		if err := l.keyTextFromOffer(l.textRtpSess, remote.Text); err != nil {
			l.log.Warn("re-offer: text SRTP keying failed, dropping the text section",
				"leg_id", l.id, "error", err)
			textIdx = -1
			plans = sipmod.PlanAnswer(remote, l.answerOptions(codec.CodecUnknown, textIdx))
		}
	}
	sections := l.buildAnswerStreams(remote, plans)

	l.mu.RLock()
	cfg := sipmod.SDPConfig{
		Origin:  l.origin(),
		LocalIP: l.localIP,
		Codecs:  l.supportedCodecs,
		Streams: sections,
	}
	if textIdx >= 0 {
		l.fillTextConfig(&cfg)
	}
	selected, pt := l.prim.codecType, l.prim.rtpPT
	l.mu.RUnlock()

	answer = sipmod.GenerateAnswer(cfg, selected, pt, false)
	l.startAcceptedStreams()
	return answer, direction, nil
}

// applyAnswer takes the peer's answer to an offer we sent. It runs before the
// ACK, so the media state is settled by the time the peer may start sending.
func (l *SIPLeg) applyAnswer(body []byte) {
	if len(body) == 0 {
		return
	}
	remote, err := sipmod.ParseSDP(body)
	if err != nil {
		l.log.Warn("re-INVITE answer: parse SDP failed", "leg_id", l.id, "error", err)
		return
	}
	l.applyRemoteAudio(remote)
	l.applyAnswerSRTP(remote)
	l.applyAnswerText(remote)
}

// applyAnswerText re-keys the text session from the peer's answer to our
// offer and settles RTCP multiplexing on it.
func (l *SIPLeg) applyAnswerText(remote *sipmod.SDPMedia) {
	l.mu.RLock()
	rs, mux := l.textRtpSess, l.textRTCPMux
	l.mu.RUnlock()
	if rs == nil || remote.Text == nil {
		return
	}
	rs.SetRTCPMux(mux && remote.Text.RTCPMux)
	local := rs.LocalCrypto()
	if local == nil {
		return
	}
	lc, rc, ok := sipmod.AnswerCryptoFor([]sipmod.SDESCrypto{*local}, remote.Text.Crypto)
	if !ok {
		l.log.Warn("re-INVITE answer carries no matching text SRTP key; keeping the current one", "leg_id", l.id)
		return
	}
	if err := rs.SetSRTP(lc, rc); err != nil {
		l.log.Warn("re-INVITE answer: text SRTP keying failed", "leg_id", l.id, "error", err)
	}
}

// keyTextFromOffer keys rs for our answer to the offered text section and
// records what later SDP for the section must echo.
func (l *SIPLeg) keyTextFromOffer(rs *sipmod.RTPSession, t *sipmod.SDPTextMedia) error {
	offered, reason := sipmod.SelectAnswerCrypto(t.Proto, t.Crypto, l.srtpMode)
	if reason != "" {
		return fmt.Errorf("text section: %s", reason)
	}
	crypto, err := keyStreamSRTP(rs, offered)
	if err != nil {
		return err
	}
	var proto []string
	if crypto != nil {
		proto = t.Proto
	}
	rs.SetRTCPMux(t.RTCPMux)
	l.mu.Lock()
	l.textProto = proto
	l.textRTCPMux = t.RTCPMux
	l.mu.Unlock()
	return nil
}

// fillTextConfig adds the leg's m=text section to cfg. Callers hold l.mu.
func (l *SIPLeg) fillTextConfig(cfg *sipmod.SDPConfig) {
	if l.textRtpSess == nil {
		return
	}
	cfg.TextRTPPort = l.textRtpSess.LocalPort()
	cfg.TextT140PT = l.textT140PT
	cfg.TextREDPT = l.textREDPT
	cfg.RTTRedundancy = l.rttRedundancy
	cfg.TextCrypto = sessCrypto(l.textRtpSess)
	cfg.TextProto = l.textProto
	cfg.TextRTCPMux = l.textRTCPMux
}

// applyAnswerSRTP re-keys each SRTP stream from the peer's answer to our
// offer: the answerer may change its own key on every answer (RFC 4568
// §7.1.4). A stream we just offered SRTP on is keyed here for the first time.
func (l *SIPLeg) applyAnswerSRTP(remote *sipmod.SDPMedia) {
	for _, s := range l.audioStreams() {
		if s.rtpSess == nil {
			continue
		}
		l.mu.RLock()
		offered := s.offeredCrypto
		l.mu.RUnlock()
		if c := s.rtpSess.LocalCrypto(); c != nil {
			offered = []sipmod.SDESCrypto{*c}
		}
		if len(offered) == 0 {
			continue
		}
		ra := l.matchRemoteStream(s, remote)
		if ra == nil || ra.RemotePort == 0 {
			continue
		}
		local, rc, ok := sipmod.AnswerCryptoFor(offered, ra.Crypto)
		if !ok {
			l.log.Warn("re-INVITE answer carries no matching SRTP key; keeping the current one",
				"leg_id", l.id, "stream_id", s.id)
			continue
		}
		if err := s.rtpSess.SetSRTP(local, rc); err != nil {
			l.log.Warn("re-INVITE answer: SRTP keying failed",
				"leg_id", l.id, "stream_id", s.id, "error", err)
		}
	}
}

// applyRemoteAudio re-points each live stream at the address the peer's latest
// offer advertises. Streams are matched by a=mid when both sides carry one and
// positionally otherwise, per RFC 3264 §8.
func (l *SIPLeg) applyRemoteAudio(remote *sipmod.SDPMedia) {
	for _, s := range l.audioStreams() {
		ra := l.matchRemoteStream(s, remote)
		if ra == nil || ra.RemotePort == 0 || ra.RemoteIP == "" {
			continue
		}
		if s.rtpSess == nil {
			continue
		}
		if err := s.rtpSess.SetRemote(ra.RemoteIP, ra.RemotePort); err != nil {
			l.log.Warn("re-offer: set remote failed",
				"leg_id", l.id, "stream_id", s.id,
				"addr", ra.RemoteIP, "port", ra.RemotePort, "error", err)
			continue
		}
		l.mu.Lock()
		s.negotiatedDir = sipmod.MirrorDirection(ra.EffectiveDirection())
		mux := ra.RTCPMux && !s.omitRTCPMux
		l.mu.Unlock()
		s.rtpSess.SetRTCPMux(mux)
	}
}

// setPrimaryRTCPMux records whether the peer's answer to our offer, which
// always carries a=rtcp-mux, accepted multiplexing on its first audio section.
func setPrimaryRTCPMux(sess *sipmod.RTPSession, remote *sipmod.SDPMedia) {
	if sess == nil || remote == nil {
		return
	}
	p := remote.PrimaryStream()
	sess.SetRTCPMux(p != nil && p.RTCPMux)
}

// matchRemoteStream finds the offered audio section describing s.
func (l *SIPLeg) matchRemoteStream(s *mediaStream, remote *sipmod.SDPMedia) *sipmod.RemoteAudioStream {
	if s.mid != "" {
		if ra, ok := remote.AudioByMID(s.mid); ok {
			return ra
		}
	}
	// No mid on one side or the other — fall back to m-line position, which
	// RFC 3264 guarantees is stable for the life of the dialog.
	for i := range remote.Audio {
		if remote.Audio[i].Index == s.index {
			return &remote.Audio[i]
		}
	}
	if s.primary {
		return remote.PrimaryStream()
	}
	return nil
}

// reInviteSDP builds an offer body carrying the given direction, taking the
// lock sdpConfig requires. Returns nil when there is no media session yet.
func (l *SIPLeg) reInviteSDP(direction string) []byte {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.prim.rtpSess == nil {
		return nil
	}
	return sipmod.GenerateReInviteSDP(l.sdpConfig(), l.prim.codecType, l.prim.rtpPT, direction)
}

// sdpConfig returns an SDPConfig populated from the leg's current local media
// state (audio + optional text). Callers must hold l.mu (read or write): it
// walks the mutable stream and m-line state. Assumes the primary stream's RTP
// session is non-nil.
func (l *SIPLeg) sdpConfig() sipmod.SDPConfig {
	cfg := sipmod.SDPConfig{
		Origin:            l.origin(),
		LocalIP:           l.localIP,
		RTPPort:           l.prim.rtpSess.LocalPort(),
		Codecs:            l.supportedCodecs,
		AMRWBOctetAligned: l.prim.amrwbOctetAligned,
		AMRWBModeSet:      l.prim.amrwbModeSet,
		AMRNBOctetAligned: l.prim.amrnbOctetAligned,
		AMRNBModeSet:      l.prim.amrnbModeSet,
		DTMFPT:            l.prim.dtmfSendPT,
		DTMFClockRate:     l.prim.dtmfClockRate,
		OmitRTCPMux:       l.prim.omitRTCPMux,
		Crypto:            sessCrypto(l.prim.rtpSess),
		Proto:             l.prim.proto,
	}
	l.fillTextConfig(&cfg)
	return cfg
}

// origin is the o= line state every SDP this leg sends continues. An inbound
// leg starts one with its first answer; an outbound leg takes the offer's.
func (l *SIPLeg) origin() *sipmod.SDPOrigin {
	if o := l.sdpOrigin.Load(); o != nil {
		return o
	}
	l.sdpOrigin.CompareAndSwap(nil, sipmod.NewSDPOrigin())
	return l.sdpOrigin.Load()
}

// CallID returns the SIP Call-ID for this leg's dialog.
func (l *SIPLeg) CallID() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.callID
}

// IsHeld returns true if the call is currently on hold.
func (l *SIPLeg) IsHeld() bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.held
}

// OnHold registers a callback for when the leg is put on hold.
func (l *SIPLeg) OnHold(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onHold = f
}

// OnUnhold registers a callback for when the leg is taken off hold.
func (l *SIPLeg) OnUnhold(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onUnhold = f
}

// SetHeld updates hold state and manages the 2-hour auto-hangup timer.
func (l *SIPLeg) SetHeld(held bool) { l.setHeld(held) }

// setHeld reports whether the hold state changed.
func (l *SIPLeg) setHeld(held bool) bool {
	l.mu.Lock()
	if l.held == held {
		l.mu.Unlock()
		return false
	}
	l.held = held

	if held {
		l.state = StateHeld
		// Start 2-hour hold timer for auto-hangup.
		l.holdTimer = time.AfterFunc(2*time.Hour, func() {
			l.log.Info("hold timeout", "leg_id", l.id)
			l.mu.RLock()
			cb := l.onRTPTimeout
			l.mu.RUnlock()
			if cb != nil {
				cb()
			}
		})
	} else {
		l.state = StateConnected
		// Cancel hold timer.
		if l.holdTimer != nil {
			l.holdTimer.Stop()
			l.holdTimer = nil
		}
	}
	l.mu.Unlock()
	return true
}

// Hold puts the call on hold with a sendonly re-INVITE.
func (l *SIPLeg) Hold(ctx context.Context) error {
	l.requestHold(true)
	return l.reconcileHold(ctx)
}

// Unhold resumes the call with a sendrecv re-INVITE.
func (l *SIPLeg) Unhold(ctx context.Context) error {
	l.requestHold(false)
	return l.reconcileHold(ctx)
}

// SetHoldAsync records want as the requested hold state before returning and
// sends the re-INVITEs in the background. Requests take effect in the order
// they were made: an unhold issued while a hold re-INVITE is still waiting
// for its answer runs once that answer arrives.
func (l *SIPLeg) SetHoldAsync(want bool, onErr func(error)) {
	l.requestHold(want)
	go func() {
		if err := l.reconcileHold(context.Background()); err != nil && onErr != nil {
			onErr(err)
		}
	}()
}

func (l *SIPLeg) requestHold(want bool) {
	l.mu.Lock()
	l.holdWant = want
	l.mu.Unlock()
}

// reconcileHold sends re-INVITEs until the hold state matches the latest
// request.
func (l *SIPLeg) reconcileHold(ctx context.Context) error {
	l.holdMu.Lock()
	defer l.holdMu.Unlock()
	for {
		l.mu.RLock()
		want, held, st := l.holdWant, l.held, l.state
		l.mu.RUnlock()
		if want == held {
			return nil
		}
		if want && st != StateConnected {
			return fmt.Errorf("leg is %s, must be connected to hold", st)
		}
		send := l.holdReInvite
		if send == nil {
			send = l.sendHoldReInvite
		}
		if err := send(ctx, want); err != nil {
			return err
		}
		l.mu.Lock()
		l.localHeld = want
		l.mu.Unlock()
		if l.setHeld(want) {
			l.fireHoldCallback(want)
		}
	}
}

func (l *SIPLeg) sendHoldReInvite(ctx context.Context, hold bool) error {
	dir, what := sipmod.DirSendRecv, "unhold"
	if hold {
		dir, what = sipmod.DirSendOnly, "hold"
	}
	sdpBody := l.reInviteSDP(dir)
	if sdpBody == nil {
		return fmt.Errorf("no media session to %s", what)
	}

	var dialog interface{}
	if l.inbound != nil {
		dialog = l.inbound.Dialog
	} else if l.outbound != nil {
		dialog = l.outbound.Dialog
	} else {
		return fmt.Errorf("no dialog available")
	}

	if err := l.sendReInvite(ctx, dialog, sdpBody); err != nil {
		return fmt.Errorf("%s re-INVITE: %w", what, err)
	}
	return nil
}

func (l *SIPLeg) fireHoldCallback(held bool) {
	l.mu.RLock()
	cb := l.onUnhold
	if held {
		cb = l.onHold
	}
	l.mu.RUnlock()
	if cb != nil {
		cb()
	}
}

// HandleRemoteHold applies the direction of a remote offer. An offer without
// a direction attribute is sendrecv (RFC 4566 §6). The hold callbacks fire
// only when the state changes, so a codec re-offer is not reported as an
// unhold.
func (l *SIPLeg) HandleRemoteHold(direction string) {
	var held bool
	switch direction {
	case sipmod.DirSendOnly, sipmod.DirInactive:
		held = true
	case sipmod.DirSendRecv, sipmod.DirRecvOnly, "":
		held = false
	default:
		return
	}
	l.mu.RLock()
	local := l.localHeld
	l.mu.RUnlock()
	// A peer refreshing a call we hold offers recvonly; only our unhold ends
	// our hold.
	if !held && local {
		return
	}
	if l.setHeld(held) {
		l.fireHoldCallback(held)
	}
}

// SessionTimerParams returns the negotiated session timer interval and refresher.
// Returns (0, "") if session timers are not active.
func (l *SIPLeg) SessionTimerParams() (interval uint32, refresher string) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.sessionInterval, l.sessionRefresher
}

// OnSessionExpired registers a callback for when the session timer expires
// without a refresh. Typically used to hang up the call.
func (l *SIPLeg) OnSessionExpired(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onSessionExpired = f
}

// refreshesSessionLocked reports whether this side sends the refreshes. The
// refresher names a role in the initial INVITE: we were its UAS on an inbound
// leg and its UAC on an outbound one. Caller holds l.mu.
func (l *SIPLeg) refreshesSessionLocked() bool {
	if l.inbound != nil {
		return l.sessionRefresher == "uas"
	}
	return l.sessionRefresher == "uac"
}

// sessionRefreshSDP re-offers the direction the call already has, so a refresh
// never takes a held call off hold.
func (l *SIPLeg) sessionRefreshSDP() []byte {
	l.mu.RLock()
	dir := l.prim.negotiatedDir
	held := l.held
	l.mu.RUnlock()

	if dir == "" || dir == sipmod.DirSendRecv {
		dir = sipmod.HoldDirection(dir, held)
	}
	return l.reInviteSDP(dir)
}

// startSessionTimer starts the session refresh or expiry timer after the call
// is answered.
func (l *SIPLeg) startSessionTimer() {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.sessionInterval == 0 {
		return
	}
	l.log.Info("session timer started", "leg_id", l.id, "interval", l.sessionInterval, "local_refresher", l.refreshesSessionLocked())
	l.armSessionTimerLocked()
}

// armSessionTimerLocked starts the timer for the current interval and role, in
// place of any timer already running. Caller holds l.mu.
func (l *SIPLeg) armSessionTimerLocked() {
	interval := time.Duration(l.sessionInterval) * time.Second
	switch {
	case interval == 0:
		l.setSessionTimerLocked(0, nil)
	case l.refreshesSessionLocked():
		// We are the refresher: send a re-INVITE at half the interval.
		l.setSessionTimerLocked(interval/2, l.sessionRefresh)
	default:
		// The far end is the refresher: guard at the interval plus 32 s
		// (RFC 4028 §10 recommends a grace period of at least 32 seconds).
		l.setSessionTimerLocked(interval+32*time.Second, l.sessionExpired)
	}
}

// setSessionTimerLocked stops any running session timer and, unless f is nil,
// starts f after d in its place. Caller holds l.mu.
func (l *SIPLeg) setSessionTimerLocked(d time.Duration, f func()) {
	if l.sessionTimer != nil {
		l.sessionTimer.Stop()
		l.sessionTimer = nil
	}
	if f != nil {
		l.sessionTimer = time.AfterFunc(d, f)
	}
}

// refreshFailedLocked arms the expiry after our refresh failed. If a request
// from the far end replaced the timer that fired it (glare, then 491), that
// request refreshed the session and its timer stands. Caller holds l.mu.
func (l *SIPLeg) refreshFailedLocked(fired *time.Timer, remaining time.Duration) {
	if l.sessionTimer != fired || l.sessionInterval == 0 {
		return
	}
	l.setSessionTimerLocked(remaining, l.sessionExpired)
}

// sessionRefresh fires when we are the refresher and a refresh is due.
func (l *SIPLeg) sessionRefresh() {
	l.mu.RLock()
	st := l.state
	interval := l.sessionInterval
	refreshes := l.refreshesSessionLocked()
	fired := l.sessionTimer
	l.mu.RUnlock()

	// The far end may have taken the role after this timer fired. A refresh
	// from us now would name us refresher again.
	if st == StateHungUp || !refreshes {
		return
	}

	l.log.Info("session timer: sending refresh re-INVITE", "leg_id", l.id)

	sdpBody := l.sessionRefreshSDP()
	if sdpBody == nil {
		l.log.Error("session timer: could not generate refresh SDP", "leg_id", l.id)
		return
	}

	var dialog interface{}
	if l.inbound != nil {
		dialog = l.inbound.Dialog
	} else if l.outbound != nil {
		dialog = l.outbound.Dialog
	}
	if dialog == nil {
		return
	}

	if err := l.sendReInvite(l.ctx, dialog, sdpBody); err != nil {
		l.log.Error("session timer: refresh re-INVITE failed", "leg_id", l.id, "error", err)
		l.mu.Lock()
		l.refreshFailedLocked(fired, time.Duration(interval)*time.Second/4)
		l.mu.Unlock()
	}
}

// sendReInvite sends a re-INVITE of ours. Its 2xx refreshes the session
// (RFC 4028 §10), so a leg with a timer offers the interval and role it runs,
// then follows what the 2xx settles on.
func (l *SIPLeg) sendReInvite(ctx context.Context, dialog interface{}, offer []byte) error {
	l.mu.RLock()
	interval, refresher := l.sessionInterval, "uas"
	if l.refreshesSessionLocked() {
		refresher = "uac"
	}
	l.mu.RUnlock()

	var headers []sip.Header
	if interval > 0 {
		headers = sipmod.SessionRefreshHeaders(interval, refresher)
	}
	res, err := l.engine.SendReInviteResponse(ctx, dialog, offer, nil, l.applyAnswer, headers...)
	if err != nil {
		return err
	}
	if interval > 0 {
		l.mu.Lock()
		l.followSessionTimerLocked(sipmod.AnsweredSessionTimer(res), true)
		l.mu.Unlock()
	}
	return nil
}

// sessionExpired fires when the remote failed to refresh the session in time.
func (l *SIPLeg) sessionExpired() {
	l.log.Info("session timer expired", "leg_id", l.id)
	l.mu.RLock()
	cb := l.onSessionExpired
	l.mu.RUnlock()
	if cb != nil {
		cb()
	}
}

// ResetSessionTimer restarts the session timer when the far end sends a
// re-INVITE or UPDATE. timer is what that request and our 200 OK agreed, and
// replaces the interval and refresher. It is nil when the request named none.
func (l *SIPLeg) ResetSessionTimer(timer *sipmod.SessionTimerParams) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.followSessionTimerLocked(timer, false)
}

// followSessionTimerLocked applies the timer a mid-call request and its 2xx
// agreed on, and restarts it. ours tells whether we sent the request; the
// refresher in timer is relative to it. Caller holds l.mu.
func (l *SIPLeg) followSessionTimerLocked(timer *sipmod.SessionTimerParams, ours bool) {
	// Before the answer, the 200 OK to the INVITE still sets the timer.
	if l.state != StateConnected && l.state != StateHeld {
		return
	}

	if timer == nil {
		// RFC 4028: a request or 2xx without Session-Expires leaves the
		// session with no timer.
		l.sessionInterval = 0
		l.sessionRefresher = ""
	} else {
		l.sessionInterval = timer.Interval
		l.sessionRefresher = timer.Refresher
		// The role is kept relative to the initial INVITE. A request sent the
		// other way puts uac and uas the other way round.
		if ours == (l.inbound != nil) {
			if timer.Refresher == "uas" {
				l.sessionRefresher = "uac"
			} else {
				l.sessionRefresher = "uas"
			}
		}
	}
	l.log.Debug("session timer reset", "leg_id", l.id, "interval", l.sessionInterval, "local_refresher", l.refreshesSessionLocked())
	l.armSessionTimerLocked()
}

// stopSessionTimer stops the session timer. Called on hangup.
func (l *SIPLeg) stopSessionTimer() {
	l.mu.Lock()
	if l.sessionTimer != nil {
		l.sessionTimer.Stop()
		l.sessionTimer = nil
	}
	l.mu.Unlock()
}

func (l *SIPLeg) SendDTMF(ctx context.Context, digits string) error {
	if l.prim.dtmfCh == nil {
		return fmt.Errorf("no DTMF channel available")
	}
	select {
	case l.prim.dtmfCh <- digits:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// setupInboundTextMedia allocates an RTP session for RTT whenever the remote
// offer carries a usable m=text section. Returns the local port the SDP
// answer must advertise (0 means no RTT in the answer). When the remote
// advertised m=text but we cannot honor it (allocator exhausted, malformed
// payload type), the returned answerHasRejected is true so the SDP answer
// includes a port=0 m=text section per RFC 3264.
func (l *SIPLeg) setupInboundTextMedia(remote *sipmod.SDPMedia) (port int, t140PT, redPT uint8, answerHasRejected bool) {
	if remote == nil || remote.Text == nil {
		return 0, 0, 0, false
	}
	if remote.Text.T140PT == 0 {
		return 0, 0, 0, true
	}

	rs, err := l.newRTPSession()
	if err != nil {
		l.log.Warn("RTT: allocate text RTP session failed", "leg_id", l.id, "error", err)
		return 0, 0, 0, true
	}
	if err := rs.SetRemote(remote.Text.RemoteIP, remote.Text.RemotePort); err != nil {
		l.log.Warn("RTT: set remote on text RTP session failed", "leg_id", l.id, "error", err)
		rs.Close()
		return 0, 0, 0, true
	}
	if err := l.keyTextFromOffer(rs, remote.Text); err != nil {
		l.log.Warn("RTT: text SRTP keying failed", "leg_id", l.id, "error", err)
		rs.Close()
		return 0, 0, 0, true
	}

	l.mu.Lock()
	l.textRtpSess = rs
	l.textT140PT = remote.Text.T140PT
	l.textREDPT = remote.Text.REDPT
	l.rttLocalPort = rs.LocalPort()
	l.mu.Unlock()
	return rs.LocalPort(), remote.Text.T140PT, remote.Text.REDPT, false
}

// adoptOutboundTextSession takes ownership of the text RTPSession allocated
// by Engine.Invite when the answer accepts RTT.
func (l *SIPLeg) adoptOutboundTextSession(remote *sipmod.SDPMedia, rs *sipmod.RTPSession) {
	if rs == nil || remote == nil || remote.Text == nil || remote.Text.T140PT == 0 {
		if rs != nil {
			rs.Close()
		}
		return
	}
	l.mu.Lock()
	l.textRtpSess = rs
	l.textT140PT = remote.Text.T140PT
	l.textREDPT = remote.Text.REDPT
	l.rttLocalPort = rs.LocalPort()
	l.mu.Unlock()
}

// setupTextMedia constructs the encoder/decoder and starts the read/write
// loops once a text RTP session has been wired up. No-op when there is no
// text session.
func (l *SIPLeg) setupTextMedia() {
	l.mu.RLock()
	rs := l.textRtpSess
	t140PT := l.textT140PT
	redPT := l.textREDPT
	redundancy := l.rttRedundancy
	l.mu.RUnlock()
	if rs == nil {
		return
	}
	if redPT == 0 {
		redundancy = 0
	}
	rs.SetClockRate(1000)
	if l.engine != nil {
		rs.StartRTCP(l.engine.RTCPInterval())
	}
	l.textEncoder = t140.NewEncoder(redundancy, t140PT)
	l.textDecoder = t140.NewDecoder()
	l.textInCh = make(chan rttIn, 32)
	l.textOutCh = make(chan string, 32)
	l.acceptText.Store(true)
	l.rttNegotiated.Store(true)
	go l.textReadLoop()
	go l.textWriteLoop()
	go l.textDispatchLoop()
	l.log.Info("RTT enabled on leg",
		"leg_id", l.id,
		"t140_pt", l.textT140PT,
		"red_pt", l.textREDPT,
		"redundancy", redundancy,
		"local_port", l.rttLocalPort,
	)
}

// textReadLoop reads RTP packets from the text RTP session, decodes them,
// and forwards the resulting text to the dispatch loop.
func (l *SIPLeg) textReadLoop() {
	defer l.recoverLoop("textReadLoop")

	rs := l.textRtpSess
	t140PT := l.textT140PT
	redPT := l.textREDPT
	var rttSeq atomic.Uint64

	for {
		// Use the same hold/RTP-timeout policy as the audio path: a long
		// deadline when held; the regular rtpTimeout otherwise.
		l.mu.RLock()
		isHeld := l.held
		l.mu.RUnlock()
		if isHeld {
			rs.SetReadDeadline(time.Now().Add(2*time.Hour + time.Minute))
		} else {
			rs.SetReadDeadline(time.Now().Add(rtpTimeout))
		}

		pkt, err := rs.ReadRTP()
		if err != nil {
			select {
			case <-l.ctx.Done():
				return
			default:
			}
			if errors.Is(err, sipmod.ErrNotRTP) {
				continue
			}
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				// Don't propagate text-side timeouts as session timeouts —
				// audio path owns timeout semantics.
				continue
			}
			return
		}

		// Only honor packets carrying one of the negotiated PTs. Anything
		// else (mux'd RTCP that slipped past the lower-layer filter, or
		// foreign streams sharing the port) would otherwise be treated as
		// plain T.140 and produce garbage text.
		if pkt.PayloadType != t140PT && (redPT == 0 || pkt.PayloadType != redPT) {
			l.log.Debug("RTT skip non-text PT", "leg_id", l.id, "pt", pkt.PayloadType)
			continue
		}

		text, lost, derr := l.textDecoder.DecodePacket(pkt.SequenceNumber, pkt.Timestamp, pkt.PayloadType, t140PT, redPT, pkt.Payload)
		if derr != nil {
			l.log.Debug("RTT decode error", "leg_id", l.id, "error", derr)
			continue
		}
		if text == "" && !lost {
			continue
		}
		if !l.acceptText.Load() {
			continue
		}
		seq := rttSeq.Add(1)
		in := rttIn{seq: seq, text: text, lossMarker: lost}
		select {
		case l.textInCh <- in:
		default:
			// Buffer full: drop oldest then re-attempt. Both ops are
			// non-blocking so the read loop can never wedge on a stalled
			// dispatcher, regardless of writer/reader cardinality.
			select {
			case <-l.textInCh:
			default:
			}
			select {
			case l.textInCh <- in:
			default:
			}
		}
	}
}

// textDispatchLoop fires the OnTextReceived callback in a goroutine separate
// from textReadLoop so a slow consumer can't block RTP reads.
func (l *SIPLeg) textDispatchLoop() {
	for {
		select {
		case <-l.ctx.Done():
			return
		case in := <-l.textInCh:
			l.mu.RLock()
			cb := l.onText
			l.mu.RUnlock()
			if cb != nil {
				cb(in.text, in.lossMarker)
			}
		}
	}
}

// textWriteLoop drains the outbound text channel at the configured buffer
// interval and emits one RTP packet per tick if there are pending bytes.
func (l *SIPLeg) textWriteLoop() {
	defer l.recoverLoop("textWriteLoop")

	rs := l.textRtpSess
	enc := l.textEncoder
	bufferMs := l.rttBufferMs
	if bufferMs <= 0 {
		bufferMs = t140.DefaultBufferMs
	}
	t140PT := l.textT140PT
	redPT := l.textREDPT
	ssrc := rand.Uint32()
	seqNum := uint16(rand.Uint32()) // RFC 3550: random initial sequence number.
	tsBase := rand.Uint32()         // RFC 3550: random initial timestamp.
	firstPacket := true
	startNs := time.Now().UnixNano()

	ticker := time.NewTicker(time.Duration(bufferMs) * time.Millisecond)
	defer ticker.Stop()

	flush := func() {
		// Drain everything currently on the queue into the encoder.
		for {
			select {
			case s := <-l.textOutCh:
				enc.Push(s)
				continue
			default:
			}
			break
		}
		if !enc.HasPending() {
			return
		}
		// 1 kHz clock — milliseconds since loop start, offset by random base.
		ts := tsBase + uint32((time.Now().UnixNano()-startNs)/int64(time.Millisecond))
		payload, useRED := enc.Flush(ts)
		if payload == nil {
			return
		}
		pt := t140PT
		if useRED && redPT != 0 {
			pt = redPT
		}
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    pt,
				SequenceNumber: seqNum,
				Timestamp:      ts,
				SSRC:           ssrc,
				Marker:         firstPacket, // RFC 4103 §4.2: marker bit on first packet.
			},
			Payload: payload,
		}
		if err := rs.WriteRTP(pkt); err != nil {
			l.log.Debug("RTT WriteRTP failed", "leg_id", l.id, "error", err)
			return
		}
		l.log.Debug("rtt sent",
			"leg_id", l.id,
			"pt", pt,
			"seq", seqNum,
			"ts", ts,
			"red", useRED,
			"bytes", len(payload),
		)
		seqNum++
		firstPacket = false
	}

	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			flush()
		case s := <-l.textOutCh:
			enc.Push(s)
		}
	}
}

// SendText queues UTF-8 text for transmission as RFC 4103 RTP. Returns
// ErrRTTNotNegotiated when the SDP exchange did not agree on m=text.
func (l *SIPLeg) SendText(ctx context.Context, text string) error {
	if !l.rttNegotiated.Load() {
		return ErrRTTNotNegotiated
	}
	if text == "" {
		return nil
	}
	select {
	case l.textOutCh <- text:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OnTextReceived registers a callback for inbound T.140 text. The callback
// runs on the dispatcher goroutine so the caller can do moderately expensive
// work (e.g. publish webhook events) without blocking the RTP read loop.
func (l *SIPLeg) OnTextReceived(f func(text string, lossMarker bool)) {
	l.mu.Lock()
	l.onText = f
	l.mu.Unlock()
}

// AcceptText reports whether this leg currently accepts inbound RTT events.
func (l *SIPLeg) AcceptText() bool { return l.acceptText.Load() }

// SetAcceptText toggles inbound RTT event acceptance on this leg.
func (l *SIPLeg) SetAcceptText(accept bool) { l.acceptText.Store(accept) }

// RTTNegotiated reports whether SDP agreed on an m=text section for this leg.
func (l *SIPLeg) RTTNegotiated() bool { return l.rttNegotiated.Load() }

// samplesToBytes converts int16 samples to 16-bit LE PCM bytes.
func samplesToBytes(samples []int16) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], uint16(s))
	}
	return out
}

// bytesToSamples converts 16-bit LE PCM bytes to int16 samples.
func bytesToSamples(pcm []byte) []int16 {
	return bytesToSamplesInto(nil, pcm)
}

// bytesToSamplesInto is bytesToSamples reusing dst's storage when it fits.
func bytesToSamplesInto(dst []int16, pcm []byte) []int16 {
	n := len(pcm) / 2
	if cap(dst) < n {
		dst = make([]int16, n)
	}
	dst = dst[:n]
	for i := range dst {
		dst[i] = int16(binary.LittleEndian.Uint16(pcm[i*2:]))
	}
	return dst
}
