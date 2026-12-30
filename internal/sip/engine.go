package sip

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/codec"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"golang.org/x/sync/errgroup"
)

// containsToken checks if a comma-separated header value contains a token
// (case-insensitive), e.g. containsToken("100rel, timer", "timer") → true.
func containsToken(headerValue, token string) bool {
	for _, t := range strings.Split(headerValue, ",") {
		if strings.EqualFold(strings.TrimSpace(t), token) {
			return true
		}
	}
	return false
}

// EngineConfig holds configuration for the SIP engine.
type EngineConfig struct {
	BindIP     string // IPv4 advertised address for SDP c= line / Contact (when v4 is in use)
	BindIPV6   string // IPv6 advertised address; empty = v6 not advertised
	ListenIP   string // IPv4 socket bind (default: same as BindIP). Special values: "0.0.0.0", "::" (dual-stack)
	ListenIPV6 string // IPv6 socket bind (default: same as BindIPV6). Used when configured separately from ListenIP.
	ExternalIP string // IPv4 public IP override for NAT/Docker (v6 has no equivalent — set BindIPV6 directly)
	PublicHost string // FQDN advertised in From/Contact/Via signaling headers; falls back to ExternalIP/BindIP when empty
	// LocalNets lists the networks that reach us on BindIP directly. Peers in
	// them are advertised BindIP in Contact and SDP, not ExternalIP/PublicHost.
	LocalNets []netip.Prefix
	// AllowedSources lists the only sources SIP requests are accepted from.
	// Empty accepts every source.
	AllowedSources []netip.Prefix
	BindPort       int
	TLSBindPort    int    // 0 = TLS disabled
	TLSCertPath    string // CA-signed cert (fullchain.pem) — required when TLSBindPort > 0
	TLSKeyPath     string // private key (privkey.pem) — required when TLSBindPort > 0
	// ClientTLS controls how the certificates of remote peers are trusted on
	// outbound TLS dials (registrars, proxies, SBCs).
	ClientTLS ClientTLSConfig
	SIPDebug  bool // dump full SIP request/response bodies on the debug channel
	SIPHost   string
	// UseSourceSocket forces SIP responses and in-dialog requests to be
	// routed back to the request's source socket (req.Source()) instead of
	// the peer's Contact URI / Via sent-by. Required when peers are behind
	// NAT and advertise unroutable addresses.
	UseSourceSocket bool
	Codecs          []codec.CodecType
	// AMRWBMode is the AMR-WB encoder speech mode (0..8) offered/transmitted.
	AMRWBMode int
	// AMRWBOctetAligned selects octet-aligned (true) vs bandwidth-efficient
	// (false) AMR-WB framing in generated offers.
	AMRWBOctetAligned bool
	// AMRNBMode is the AMR-NB encoder speech mode (0..7) offered/transmitted.
	AMRNBMode int
	// AMRNBOctetAligned selects octet-aligned (true) vs bandwidth-efficient
	// (false) AMR-NB framing in generated offers.
	AMRNBOctetAligned bool
	// OpusBitrate is the Opus encoder's target bitrate in bps, before the
	// peer's maxaveragebitrate caps it. 0 means codec.DefaultOpusBitrate.
	OpusBitrate   int
	Log           *slog.Logger
	PortAllocator *PortAllocator // nil = OS-assigned ports

	// Registrar, when non-nil, enables inbound REGISTER handling and AOR
	// resolution for outbound INVITEs.
	Registrar *Registrar

	// NonceTTL bounds the lifetime of an issued inbound-auth challenge nonce.
	// Zero falls back to the store default (60s).
	NonceTTL time.Duration

	// StrictMLineAnswer makes answers carry a port-0 placeholder for every
	// offered section we don't accept, per RFC 3264 §6.
	StrictMLineAnswer bool

	// SRTPMode is the SDES-SRTP policy for offers and answers. Empty behaves
	// as SRTPOptional.
	SRTPMode SRTPMode

	// RTCPInterval is the nominal RTCP report interval for SIP audio streams;
	// zero sends no RTCP.
	RTCPInterval time.Duration

	// TCPEnabled adds a TCP listener on BindPort alongside the UDP one. Needed
	// for inbound SIPREC: sipgo refuses to send a request over 1300 bytes on
	// UDP (RFC 3261 §18.1.1), and a recording INVITE always exceeds that.
	TCPEnabled bool

	// TerminateTxOnConnClose ends a pending transaction when its TCP or TLS
	// connection closes. A 1xx stops sipgo's Timer B, so without it an INVITE
	// whose peer went away after a provisional waits for the ring timeout.
	TerminateTxOnConnClose bool
}

// Engine wraps sipgo server/client + dialog caches for SIP signaling.
type Engine struct {
	ua      *sipgo.UserAgent
	server  *sipgo.Server
	client  *sipgo.Client
	dsCache *dialogServerCache
	dcCache *dialogClientCache

	onInvite          func(call *InboundCall)
	onRegisterAttempt func(*RegisterAttempt) RegisterDecision // nil = auto-accept (no inbound REGISTER auth)
	pendingAuth       *pendingAuthStore
	onReInvite        func(callID string, body *MessageBody, timer *SessionTimerParams) ([]byte, error) // SDP answer for the 200 OK; ErrNotAcceptable answers 488
	onUpdate          func(callID string, body *MessageBody, hasSDP bool, timer *SessionTimerParams) ([]byte, error)
	onRefer           func(callID string, target string, replaces *ReplacesParams, req *sip.Request, tx sip.ServerTransaction)
	onNotify          func(callID string, statusCode int, reason string, terminated bool)
	codecs            []codec.CodecType
	amrwbMode         int
	strictMLineAnswer bool
	srtpMode          SRTPMode
	rtcpInterval      time.Duration
	amrwbOctetAligned bool
	amrnbMode         int
	amrnbOctetAligned bool
	opusBitrate       int
	bindIP            string // IPv4 advertised address (SDP c= / Contact); empty if v6-only deployment
	bindIPV6          string // IPv6 advertised address; empty if v4-only
	localIP           string // IPv4 advertised to peers in localNets: bindIP before the ExternalIP override
	localNets         []netip.Prefix
	allowlist         *sourceAllowlist
	publicHost        string // hostname advertised in From/Contact/Via — equals SIPDomain when set, otherwise bindIP
	listenIP          string // primary listen address (for ListenAndServe). May be "::" / "0.0.0.0" / literal.
	listenIPV6        string // optional secondary IPv6 listen address (only used when both v4 and v6 literals are configured separately)
	bindPort          int
	tcpEnabled        bool
	tlsPort           int // 0 = TLS disabled
	tlsCert           string
	tlsKey            string
	sipHost           string
	portAlloc         *PortAllocator
	log               *slog.Logger
	sipDebug          bool
	useSourceSocket   bool
	destPinned        atomic.Uint64 // count of res.Destination overrides applied
	registrar         *Registrar
	trunks            *TrunkManager
	peerTrust         *peerTrust // peers exempted from certificate verification
	admission         atomic.Pointer[AdmissionFunc]
	onListening       func()
}

// AdmissionFunc reports whether new calls and out-of-dialog OPTIONS are
// accepted, and the Retry-After seconds to send with a 503 when they are not.
type AdmissionFunc func() (accept bool, retryAfter int)

// SetAdmission installs the gate consulted for new INVITEs and out-of-dialog
// OPTIONS. Nil accepts everything.
func (e *Engine) SetAdmission(fn AdmissionFunc) {
	if fn == nil {
		e.admission.Store(nil)
		return
	}
	e.admission.Store(&fn)
}

func (e *Engine) admit() (bool, int) {
	if fn := e.admission.Load(); fn != nil {
		return (*fn)()
	}
	return true, 0
}

// OnListening registers fn to run once every SIP listener started by Serve
// is bound. Call before Serve.
func (e *Engine) OnListening(fn func()) { e.onListening = fn }

func (e *Engine) respondUnavailable(tx sip.ServerTransaction, req *sip.Request, retryAfter int) error {
	res := sip.NewResponseFromRequest(req, sip.StatusServiceUnavailable, "Service Unavailable", nil)
	res.AppendHeader(e.ServerHeader())
	res.AppendHeader(e.AllowHeader())
	if retryAfter > 0 {
		res.AppendHeader(sip.NewHeader("Retry-After", strconv.Itoa(retryAfter)))
	}
	return e.respondMaybeFromSource(tx, req, res)
}

func hasToTag(req *sip.Request) bool {
	if to := req.To(); to != nil {
		if tag, ok := to.Params.Get("tag"); ok && tag != "" {
			return true
		}
	}
	return false
}

// logSIPMessage prints the full RFC 3261 wire form of a SIP request or
// response when SIP_DEBUG is on. Called from inbound handler wrappers and
// outbound ClientRequestOptions.
func (e *Engine) logSIPMessage(direction string, m sip.Message) {
	if !e.sipDebug || m == nil {
		return
	}
	e.log.Info("SIP "+direction, "message", "\n"+m.String())
}

// SIPDebug reports whether SIP_DEBUG is enabled. Consumers that send
// responses via sipgo (dialog.Respond / RespondSDP) use this to gate
// LogSyntheticResponse calls.
func (e *Engine) SIPDebug() bool { return e.sipDebug }

// LogSyntheticResponse constructs a response from a request (mirroring
// what sipgo would build internally) purely for SIP_DEBUG logging. The
// actual response still goes out through dialog.Respond / dialog.RespondSDP;
// this is a best-effort wire-form dump so the body and headers we ask sipgo
// to include are visible on the debug channel.
func (e *Engine) LogSyntheticResponse(req *sip.Request, statusCode int, reason string, body []byte, headers ...sip.Header) {
	if !e.sipDebug || req == nil {
		return
	}
	res := sip.NewResponseFromRequest(req, statusCode, reason, body)
	for _, h := range headers {
		res.AppendHeader(h)
	}
	if len(body) > 0 && res.ContentType() == nil {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	e.logSIPMessage("outbound (synthetic)", res)
}

// inviteIsTLS reports whether an inbound INVITE arrived over TLS (based on
// the topmost Via sent-by transport). Used to pick sip: vs sips: Contact.
func inviteIsTLS(req *sip.Request) bool {
	t := inviteTransport(req)
	return t == "TLS" || t == "WSS"
}

// inviteTransport returns the upper-cased transport of the topmost Via, which
// is the one the request arrived on, or "" when there is none.
func inviteTransport(req *sip.Request) string {
	if req == nil {
		return ""
	}
	via := req.Via()
	if via == nil {
		return ""
	}
	return strings.ToUpper(via.Transport)
}

// ContactForInvite is the public form of contactForInvite, used by callers
// outside this package that need to attach a transport-appropriate Contact
// header to a dialog response.
func (e *Engine) ContactForInvite(req *sip.Request) *sip.ContactHeader {
	return e.contactForInvite(req)
}

// contactForInvite returns a Contact that matches the transport on which
// the INVITE arrived — sips:<ip>:<tlsPort> for TLS, sip:<ip>:<udpPort>
// otherwise. The host is family-aware: when the INVITE arrived over IPv6
// and we have an IPv6 advertised address configured, the Contact uses
// that address so the peer's ACK / BYE routes back to us.
func (e *Engine) contactForInvite(req *sip.Request) *sip.ContactHeader {
	host := e.contactHostForRequest(req)
	if inviteIsTLS(req) && e.tlsPort != 0 {
		return &sip.ContactHeader{Address: sip.Uri{Scheme: "sips", Host: host, Port: e.tlsPort}}
	}
	return &sip.ContactHeader{Address: sip.Uri{Scheme: "sip", Host: host, Port: e.bindPort}}
}

// outboundContact is the Contact for an INVITE we send, or nil to keep the
// dialog default. An INVITE over TLS advertises the TLS listener: the peer
// takes the dialog's transport from our Contact and sends its in-dialog
// requests there. host overrides the advertised host when non-empty.
func (e *Engine) outboundContact(req *sip.Request, host string) *sip.ContactHeader {
	if strings.EqualFold(req.Transport(), "TLS") && e.tlsPort != 0 {
		if host == "" {
			host = e.publicHost
		}
		if strings.EqualFold(req.Recipient.Scheme, "sips") {
			return &sip.ContactHeader{Address: sip.Uri{Scheme: "sips", Host: host, Port: e.tlsPort}}
		}
		uri := sip.Uri{Scheme: "sip", Host: host, Port: e.tlsPort, UriParams: sip.NewParams()}
		uri.UriParams.Add("transport", "tls")
		return &sip.ContactHeader{Address: uri}
	}
	if host != "" {
		return e.contactWithHost(host)
	}
	return nil
}

// contactHostForRequest picks the Contact host for an inbound request based
// on the address family of the request's source. Falls back to publicHost
// when no family-specific advertised IP is configured.
func (e *Engine) contactHostForRequest(req *sip.Request) string {
	if req == nil {
		return e.publicHost
	}
	src := req.Source()
	if src == "" {
		return e.publicHost
	}
	host, _, err := net.SplitHostPort(src)
	if err != nil {
		return e.publicHost
	}
	switch AddressFamily(host) {
	case "IP6":
		if e.bindIPV6 != "" {
			return e.bindIPV6
		}
	case "IP4":
		if ip := e.localAdvertisedIP(host); ip != "" {
			return ip
		}
		if e.bindIP != "" {
			return e.bindIP
		}
	}
	return e.publicHost
}

// RespondInviteSDP sends a 2xx response to an inbound INVITE with a
// transport-appropriate Contact header. This is required for WhatsApp
// inbound calls, which arrive over TLS and need a sips: Contact pointing
// at our TLS port — otherwise the remote's ACK is routed to the wrong
// scheme/port, the dialog stays in Early state, and retransmits eventually
// kill the transaction.
func (e *Engine) RespondInviteSDP(dialog *sipgo.DialogServerSession, sdp []byte) error {
	if dialog == nil || dialog.InviteRequest == nil {
		return fmt.Errorf("RespondInviteSDP: dialog or InviteRequest is nil")
	}
	res := sip.NewResponseFromRequest(dialog.InviteRequest, sip.StatusOK, "OK", sdp)
	res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	res.AppendHeader(e.ServerHeader())
	res.AppendHeader(e.AllowHeader())
	res.AppendHeader(e.contactForInvite(dialog.InviteRequest))
	res.SetBody(sdp)
	e.pinDestinationToSource(dialog.InviteRequest, res)

	e.logSIPMessage("outbound", res)
	return dialog.WriteResponse(res)
}

// InboundCall wraps a sipgo DialogServerSession with parsed SDP.
type InboundCall struct {
	Dialog    *sipgo.DialogServerSession
	From      string    // caller URI user part
	To        string    // callee URI user part
	RemoteSDP *SDPMedia // parsed offer SDP
	Request   *sip.Request

	// Body is the parsed INVITE body. Multipart offers (SIPREC) carry the
	// rs-metadata document alongside the SDP.
	Body *MessageBody

	// Session timer (RFC 4028) — populated when remote requests timers.
	SessionTimer *SessionTimerParams // nil when remote didn't request timers

	tx sip.ServerTransaction
}

// Drop abandons an unanswered INVITE without sending a final response, ending
// the dialog. It is a no-op once a 2xx was sent or the dialog already ended.
func (c *InboundCall) Drop() {
	if c.tx == nil || c.Dialog.LoadState() >= sip.DialogStateEstablished {
		return
	}
	c.tx.Terminate()
}

// OutboundCall wraps a sipgo DialogClientSession with parsed answer SDP.
type OutboundCall struct {
	Dialog    *sipgo.DialogClientSession
	RemoteSDP *SDPMedia
	RTPSess   *RTPSession

	// ExtraRTPSess holds the media sockets for audio sections beyond the first,
	// in m-line order. Nil for single-stream calls. OfferedStreams describes
	// every audio section offered, including the first, so the leg can zip the
	// peer's answer onto them positionally.
	ExtraRTPSess   []*RTPSession
	OfferedStreams []AudioStream

	// Optional RTT (T.140 / RFC 4103) media. Populated when the remote's
	// answer accepts the offered m=text section. Nil otherwise.
	TextRTPSess *RTPSession

	// Session timer (RFC 4028) — populated when remote's 200 OK includes timers.
	SessionTimer *SessionTimerParams // nil when remote didn't include timers

	// LocalIP is the address advertised in the offer's c= line; later offers
	// and answers on this call must keep using it.
	LocalIP string

	// Origin is the o= line the offer used; later SDPs in the dialog continue it.
	Origin *SDPOrigin
}

// resolveExternalIPs probes the preferred outbound LAN IPs for both address
// families. No traffic is sent — UDP connect only sets routing. Either return
// value may be "" if that family has no outbound route. err is non-nil only
// when both probes fail.
func resolveExternalIPs() (v4, v6 string, err error) {
	v4, errV4 := probeOutboundIP("udp4", "8.8.8.8:53")
	v6, errV6 := probeOutboundIP("udp6", "[2606:4700:4700::1111]:53")
	if v4 == "" && v6 == "" {
		return "", "", fmt.Errorf("no outbound route (v4: %v, v6: %v)", errV4, errV6)
	}
	return v4, v6, nil
}

func probeOutboundIP(network, addr string) (string, error) {
	conn, err := net.Dial(network, addr)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

// NewEngine creates a SIP engine with the given configuration.
func NewEngine(cfg EngineConfig) (*Engine, error) {
	advertiseIP := cfg.BindIP
	advertiseIPV6 := cfg.BindIPV6
	listenIP := cfg.ListenIP
	listenIPV6 := cfg.ListenIPV6

	// Auto-detect when BindIP / BindIPV6 is unroutable. The wildcard listen
	// values are preserved for the socket; the advertised value gets the
	// detected literal so SDP / Contact have something resolvable.
	//
	// "Empty" BindIP is treated as a probe trigger only when no v6 is
	// configured either — otherwise the user explicitly wants a v6-only
	// deployment and we should not insist on a v4 probe (which would fail
	// on v6-only hosts).
	needV4Probe := advertiseIP == "0.0.0.0" || advertiseIP == "::" ||
		(advertiseIP == "" && advertiseIPV6 == "" && cfg.ExternalIP == "")
	needV6Probe := advertiseIPV6 == "::"
	if needV4Probe || needV6Probe {
		detectedV4, detectedV6, err := resolveExternalIPs()
		if err != nil {
			return nil, fmt.Errorf("SIP_BIND_IP=%q SIP_BIND_IPV6=%q; auto-detect failed: %w", cfg.BindIP, cfg.BindIPV6, err)
		}
		if needV4Probe {
			if listenIP == "" {
				listenIP = advertiseIP // keep the wildcard for the socket
			}
			advertiseIP = detectedV4
			// "::" wildcard with no v6 advertised IP yet — fill in if probe succeeded.
			if cfg.BindIP == "::" && advertiseIPV6 == "" && detectedV6 != "" {
				advertiseIPV6 = detectedV6
			}
		}
		if needV6Probe {
			if listenIPV6 == "" {
				listenIPV6 = advertiseIPV6
			}
			advertiseIPV6 = detectedV6
		}
	}

	if listenIP == "" {
		listenIP = advertiseIP
	}
	if listenIPV6 == "" && advertiseIPV6 != "" {
		listenIPV6 = advertiseIPV6
	}

	// Explicit external IPv4 overrides advertised v4 (NAT/Docker). IPv6 has
	// no equivalent — set BindIPV6 directly, since IPv6 deployments don't
	// typically NAT.
	localIP := advertiseIP
	if cfg.ExternalIP != "" {
		advertiseIP = cfg.ExternalIP
	}

	// publicHost is the canonical signalling identity used in
	// From/Contact/Via. SIP_DOMAIN takes precedence; otherwise we use the
	// advertised IPv4 IP, falling back to IPv6 in v6-only deployments.
	publicHost := cfg.PublicHost
	if publicHost == "" {
		if advertiseIP != "" {
			publicHost = advertiseIP
		} else {
			publicHost = advertiseIPV6
		}
	}

	// Route sipgo's own internal debug logs (transport/transaction layer) to
	// our logger when SIP_DEBUG is on. These cover messages sipgo sends or
	// receives automatically (100 Trying, 487 Request Terminated after CANCEL,
	// retransmits) that our handler-level wrappers can't observe.
	sipgoLog := cfg.Log
	if cfg.SIPDebug {
		sipgoLog = slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelDebug}))
		sip.SetDefaultLogger(sipgoLog)
	}

	uaOpts := []sipgo.UserAgentOption{
		sipgo.WithUserAgent(cfg.SIPHost),
		sipgo.WithUserAgentHostname(publicHost),
	}
	// sipgo keeps only the last set of transport-layer options it is given,
	// and the same for transaction-layer options.
	var tpOpts []sip.TransportLayerOption
	var txOpts []sip.TransactionLayerOption
	if cfg.TerminateTxOnConnClose {
		txOpts = append(txOpts, sip.WithTransactionLayerTerminateOnConnClose())
	}
	if cfg.SIPDebug {
		tpOpts = append(tpOpts, sip.WithTransportLayerLogger(sipgoLog))
		txOpts = append(txOpts, sip.WithTransactionLayerLogger(sipgoLog))
	}
	if len(txOpts) > 0 {
		uaOpts = append(uaOpts, sipgo.WithUserAgentTransactionLayerOptions(txOpts...))
	}
	allowlist := &sourceAllowlist{prefixes: cfg.AllowedSources, log: cfg.Log}
	if allowlist.enabled() {
		tpOpts = append(tpOpts, sip.WithTransportLayerReadFilter(allowlist.filterUDP))
	}
	if len(tpOpts) > 0 {
		uaOpts = append(uaOpts, sipgo.WithUserAgentTransportLayerOptions(tpOpts...))
	}
	// Used for outbound TLS dials (e.g. wa.meta.vc:5061). The listener's own
	// cert is still supplied separately via ListenAndServeTLS.
	trust := newPeerTrust()
	dialTLSConf, err := buildClientTLSConfig(cfg.ClientTLS, trust)
	if err != nil {
		return nil, err
	}
	uaOpts = append(uaOpts, sipgo.WithUserAgenTLSConfig(dialTLSConf))
	if cfg.Log != nil && cfg.ClientTLS.InsecureSkipVerify {
		cfg.Log.Warn("outbound SIP TLS peer certificate verification disabled")
	}
	ua, err := sipgo.NewUA(uaOpts...)
	if err != nil {
		return nil, fmt.Errorf("create UA: %w", err)
	}

	serverOpts := []sipgo.ServerOption{}
	if cfg.SIPDebug {
		serverOpts = append(serverOpts, sipgo.WithServerLogger(sipgoLog))
	}
	server, err := sipgo.NewServer(ua, serverOpts...)
	if err != nil {
		return nil, fmt.Errorf("create server: %w", err)
	}

	// Pin Via sent-by to publicHost — wildcard binds make the response
	// path unroutable, so peers black-hole our REFER/BYE/re-INVITE 200s.
	// WithClientNAT adds ;rport: sipgo dials outbound requests from an
	// ephemeral socket, so the pinned sent-by is not where a reply can
	// actually land. Without it a peer that answers to sent-by rather than
	// symmetrically leaves us waiting out Timer_B.
	clientOpts := []sipgo.ClientOption{
		sipgo.WithClientHostname(publicHost),
		sipgo.WithClientPort(cfg.BindPort),
		sipgo.WithClientNAT(),
	}
	if cfg.SIPDebug {
		clientOpts = append(clientOpts, sipgo.WithClientLogger(sipgoLog))
	}
	client, err := sipgo.NewClient(ua, clientOpts...)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}

	contactHdr := sip.ContactHeader{
		Address: sip.Uri{
			Scheme: "sip",
			Host:   publicHost,
			Port:   cfg.BindPort,
		},
	}

	if cfg.TLSBindPort != 0 {
		if cfg.TLSCertPath == "" || cfg.TLSKeyPath == "" {
			return nil, fmt.Errorf("TLS enabled (port %d) but TLSCertPath/TLSKeyPath not set", cfg.TLSBindPort)
		}
		if _, err := tls.LoadX509KeyPair(cfg.TLSCertPath, cfg.TLSKeyPath); err != nil {
			return nil, fmt.Errorf("load TLS cert: %w", err)
		}
	}

	// No RewriteContact: it pins in-dialog requests to the source of the
	// dialog-creating message for good. newDialogRequest pins them to the
	// current remote target's source instead.
	serverUA := &sipgo.DialogUA{
		Client:     client,
		ContactHDR: contactHdr,
	}
	clientUA := &sipgo.DialogUA{
		Client:     client,
		ContactHDR: contactHdr,
	}

	e := &Engine{
		ua:                ua,
		server:            server,
		client:            client,
		dsCache:           newDialogServerCache(serverUA),
		dcCache:           newDialogClientCache(clientUA),
		codecs:            cfg.Codecs,
		amrwbMode:         cfg.AMRWBMode,
		strictMLineAnswer: cfg.StrictMLineAnswer,
		srtpMode:          cfg.SRTPMode,
		rtcpInterval:      cfg.RTCPInterval,
		amrwbOctetAligned: cfg.AMRWBOctetAligned,
		amrnbMode:         cfg.AMRNBMode,
		amrnbOctetAligned: cfg.AMRNBOctetAligned,
		opusBitrate:       cfg.OpusBitrate,
		bindIP:            advertiseIP,
		bindIPV6:          advertiseIPV6,
		localIP:           localIP,
		localNets:         cfg.LocalNets,
		allowlist:         allowlist,
		publicHost:        publicHost,
		listenIP:          listenIP,
		listenIPV6:        listenIPV6,
		bindPort:          cfg.BindPort,
		tcpEnabled:        cfg.TCPEnabled,
		tlsPort:           cfg.TLSBindPort,
		tlsCert:           cfg.TLSCertPath,
		tlsKey:            cfg.TLSKeyPath,
		sipHost:           cfg.SIPHost,
		portAlloc:         cfg.PortAllocator,
		log:               cfg.Log,
		sipDebug:          cfg.SIPDebug,
		useSourceSocket:   cfg.UseSourceSocket,
		registrar:         cfg.Registrar,
		trunks:            NewTrunkManager(),
		peerTrust:         trust,
		pendingAuth:       newPendingAuthStore(cfg.NonceTTL),
	}

	if cfg.Log != nil {
		warnIfBindV6OnlyConflict(cfg.Log, listenIP, listenIPV6)
		v4Source := "SIP_BIND_IP"
		switch {
		case cfg.ExternalIP != "":
			v4Source = "SIP_EXTERNAL_IP"
		case needV4Probe:
			v4Source = "auto-detected"
		}
		// Debug only: these are network addresses.
		cfg.Log.Debug("SIP advertised addresses",
			"ipv4", advertiseIP, "ipv4_source", v4Source, "ipv6", advertiseIPV6,
			"host", publicHost, "local_ipv4", localIP, "local_nets", len(cfg.LocalNets))
	}

	e.registerHandlers()
	return e, nil
}

// OnInvite registers a handler for inbound INVITE requests.
func (e *Engine) OnInvite(handler func(*InboundCall)) {
	e.onInvite = handler
}

// OnRegisterAttempt registers the decision callback consulted for each inbound
// REGISTER that would create or remove a binding. The handler returns whether
// to accept, challenge (401), or reject the REGISTER. When nil (handler not
// registered) every REGISTER is auto-accepted, preserving the unauthenticated
// default.
func (e *Engine) OnRegisterAttempt(handler func(*RegisterAttempt) RegisterDecision) {
	e.onRegisterAttempt = handler
}

// ChallengeInvite sends a 401 Unauthorized carrying a digest WWW-Authenticate
// challenge on an unanswered inbound INVITE and records the pending challenge
// so the credentialed re-INVITE (same Call-ID) can be verified by
// VerifyInboundAuth.
func (e *Engine) ChallengeInvite(call *InboundCall, p ChallengeParams) error {
	val := e.recordChallenge(callIDOf(call.Request), p, AuthGrant{})
	return e.DialogRespond(call.Dialog, sip.StatusUnauthorized, "Unauthorized", nil,
		e.ServerHeader(), sip.NewHeader("WWW-Authenticate", val))
}

// OnReInvite registers a handler for in-dialog re-INVITE requests (hold/unhold).
// The handler receives the SIP Call-ID and the SDP direction attribute, and
// returns the SDP body to include in the 200 OK response (nil = no SDP). An
// error rejects the offer with 488 and leaves the session as it was. timer is
// the session timer the request asks for, nil when it names none.
func (e *Engine) OnReInvite(handler func(callID string, body *MessageBody, timer *SessionTimerParams) ([]byte, error)) {
	e.onReInvite = handler
}

// OnUpdate registers a handler for in-dialog UPDATE requests (RFC 3311),
// used for session-timer refresh (RFC 4028) and mid-dialog media changes.
// hasSDP indicates whether the UPDATE carried an SDP offer; when true,
// direction is the parsed a=sendrecv/sendonly/recvonly/inactive attribute
// and the returned []byte is the SDP answer for the 200 OK. When false,
// direction is "" and the handler should only refresh session-timer state.
// An error rejects the offer with 488. timer is the session timer the request
// asks for, nil when it names none.
func (e *Engine) OnUpdate(handler func(callID string, body *MessageBody, hasSDP bool, timer *SessionTimerParams) ([]byte, error)) {
	e.onUpdate = handler
}

// OnRefer registers a handler for in-dialog REFER requests (transfer). The
// handler is responsible for sending the SIP response (typically 202
// Accepted, or 603 Decline when transfers are disabled). req is provided
// so the handler can pass it to sip.NewResponseFromRequest.
func (e *Engine) OnRefer(handler func(callID string, target string, replaces *ReplacesParams, req *sip.Request, tx sip.ServerTransaction)) {
	e.onRefer = handler
}

// OnNotify registers a handler for in-dialog NOTIFY requests carrying a
// "refer" subscription (RFC 3515 sipfrag). It is invoked once per NOTIFY
// with the subscription's terminal/transient SIP status parsed from the
// sipfrag body.
func (e *Engine) OnNotify(handler func(callID string, statusCode int, reason string, terminated bool)) {
	e.onNotify = handler
}

// handleReInvite processes an in-dialog re-INVITE (e.g. hold/unhold).
func (e *Engine) handleReInvite(req *sip.Request, tx sip.ServerTransaction) {
	callID := req.CallID()
	if callID == nil {
		e.log.Error("re-INVITE missing Call-ID")
		res := sip.NewResponseFromRequest(req, sip.StatusBadRequest, "Missing Call-ID", nil)
		if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
			e.log.Error("re-INVITE: respond 400 failed", "error", rerr)
		}
		return
	}

	// Update the existing dialog's CSeq tracking so that the subsequent
	// ACK (which carries the same CSeq as this re-INVITE) can be matched
	// by dsCache.ReadAck / dcCache without "invalid CSEQ number" errors.
	dialog, err := e.readInDialogRequest(req, tx)
	if err != nil {
		e.rejectOutOfOrder(tx, req, "re-INVITE", err)
		return
	}

	// The SDP part goes to the handler untouched: only the leg holds the
	// m-line table this re-offer has to be matched against positionally. A
	// body we cannot split is passed through as a single part rather than
	// failing the re-INVITE.
	body, berr := BodyOf(req)
	if berr != nil {
		e.log.Warn("re-INVITE: parse body failed, treating as single part", "error", berr)
		body = &MessageBody{Raw: req.Body(), Parts: []BodyPart{{Data: req.Body()}}}
	}

	// Call the handler before responding so it can provide the SDP answer
	// and update hold state.
	timer := requestedSessionTimer(req)
	var answerSDP []byte
	if e.onReInvite != nil {
		var err error
		if answerSDP, err = e.onReInvite(callID.Value(), body, timer); err != nil {
			e.rejectOffer(tx, req, "re-INVITE", err)
			return
		}
	}

	// Respond 200 OK with SDP answer (RFC 3261 §14.2 requires SDP in 200).
	res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", answerSDP)
	res.AppendHeader(e.ServerHeader())
	res.AppendHeader(e.AllowHeader())
	res.AppendHeader(e.inDialogContact(req))
	if len(answerSDP) > 0 {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	// Echo Session-Expires in the re-INVITE 200 OK if present (RFC 4028).
	if timer != nil {
		for _, h := range SessionTimerHeaders(timer.Interval, timer.Refresher) {
			res.AppendHeader(h)
		}
	}
	// Only an accepted target refresh moves the target (RFC 6141 §4.6).
	if dialog != nil {
		e.refreshRemoteTarget(dialog, req.Contact(), req.Source(), callID.Value(), "re-INVITE")
	}
	if err := e.respondMaybeFromSource(tx, req, res); err != nil {
		e.log.Error("re-INVITE: respond failed", "error", err)
		return
	}

	_, hadSDP := body.SDP()
	e.log.Info("re-INVITE handled", "call_id", callID.Value(), "has_sdp", hadSDP)
}

// readInDialogRequest finds the dialog req belongs to and advances its remote
// CSeq. It returns a nil dialog when neither cache holds one.
func (e *Engine) readInDialogRequest(req *sip.Request, tx sip.ServerTransaction) (interface{}, error) {
	if ds, err := e.dsCache.MatchDialogRequest(req); err == nil {
		return ds, ds.ReadRequest(req, tx)
	}
	if dc, err := e.dcCache.MatchRequestDialog(req); err == nil {
		return dc, dc.ReadRequest(req, tx)
	}
	return nil, nil
}

// rejectOutOfOrder answers an in-dialog request whose CSeq is below the last
// one with 500 (RFC 3261 §12.2.2).
func (e *Engine) rejectOutOfOrder(tx sip.ServerTransaction, req *sip.Request, method string, err error) {
	e.log.Info(method+" rejected: out of order", "call_id", req.CallID().Value(), "error", err)
	res := sip.NewResponseFromRequest(req, sip.StatusInternalServerError, "Server Internal Error", nil)
	res.AppendHeader(e.ServerHeader())
	if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
		e.log.Error(method+": respond 500 failed", "error", rerr)
	}
}

// rejectOffer answers an in-dialog offer the handler refused with 488.
func (e *Engine) rejectOffer(tx sip.ServerTransaction, req *sip.Request, method string, err error) {
	e.log.Info(method+" offer rejected", "call_id", req.CallID().Value(), "error", err)
	res := sip.NewResponseFromRequest(req, sip.StatusNotAcceptableHere, "Not Acceptable Here", nil)
	res.AppendHeader(e.ServerHeader())
	if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
		e.log.Error(method+": respond 488 failed", "error", rerr)
	}
}

// handleUpdate processes an in-dialog UPDATE (RFC 3311). Typical uses are
// session-timer refresh without an SDP body (RFC 4028) and mid-dialog media
// renegotiation with an SDP offer.
func (e *Engine) handleUpdate(req *sip.Request, tx sip.ServerTransaction) {
	callID := req.CallID()
	if callID == nil {
		e.log.Error("UPDATE missing Call-ID")
		res := sip.NewResponseFromRequest(req, sip.StatusBadRequest, "Missing Call-ID", nil)
		res.AppendHeader(e.ServerHeader())
		if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
			e.log.Error("UPDATE: respond 400 failed", "error", rerr)
		}
		return
	}

	// RFC 3311 §5.2: UPDATE must target an existing dialog. Find it on
	// either the UAS or UAC dialog cache so we advance the CSeq tracker.
	dialog, err := e.readInDialogRequest(req, tx)
	if err != nil {
		e.rejectOutOfOrder(tx, req, "UPDATE", err)
		return
	}
	if dialog == nil {
		e.log.Debug("UPDATE: no matching dialog, replying 481", "call_id", callID.Value())
		res := sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil)
		res.AppendHeader(e.ServerHeader())
		if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
			e.log.Error("UPDATE: respond 481 failed", "error", rerr)
		}
		return
	}

	body, berr := BodyOf(req)
	if berr != nil {
		e.log.Warn("UPDATE: parse body failed", "error", berr)
		res := sip.NewResponseFromRequest(req, sip.StatusBadRequest, "Bad Request Body", nil)
		res.AppendHeader(e.ServerHeader())
		if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
			e.log.Error("UPDATE: respond 400 failed", "error", rerr)
		}
		return
	}
	offer, hasSDP := body.SDP()
	if hasSDP {
		// Reject a malformed offer up front; the handler renegotiates against
		// the leg's m-line table only once the body is known to parse.
		if _, err := ParseSDP(offer); err != nil {
			e.log.Warn("UPDATE: parse SDP failed", "error", err)
			res := sip.NewResponseFromRequest(req, sip.StatusBadRequest, "Bad SDP", nil)
			res.AppendHeader(e.ServerHeader())
			if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
				e.log.Error("UPDATE: respond 400 failed", "error", rerr)
			}
			return
		}
	}

	timer := requestedSessionTimer(req)
	var answerSDP []byte
	if e.onUpdate != nil {
		var err error
		if answerSDP, err = e.onUpdate(callID.Value(), body, hasSDP, timer); err != nil {
			e.rejectOffer(tx, req, "UPDATE", err)
			return
		}
	}

	res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", answerSDP)
	res.AppendHeader(e.ServerHeader())
	res.AppendHeader(e.AllowHeader())
	res.AppendHeader(e.inDialogContact(req))
	if len(answerSDP) > 0 {
		res.AppendHeader(sip.NewHeader("Content-Type", "application/sdp"))
	}
	// Echo Session-Expires per RFC 4028 §9.
	if timer != nil {
		for _, h := range SessionTimerHeaders(timer.Interval, timer.Refresher) {
			res.AppendHeader(h)
		}
	}
	e.refreshRemoteTarget(dialog, req.Contact(), req.Source(), callID.Value(), "UPDATE")
	if err := e.respondMaybeFromSource(tx, req, res); err != nil {
		e.log.Error("UPDATE: respond failed", "error", err)
		return
	}

	e.log.Info("UPDATE handled", "call_id", callID.Value(), "has_sdp", hasSDP)
}

// SendReInvite sends a re-INVITE within an existing dialog for hold/unhold,
// discarding the peer's answer. Prefer SendReInviteAnswer when the answer
// matters — which it does for anything beyond a plain direction flip.
// dialog must be either *sipgo.DialogServerSession or *sipgo.DialogClientSession.
func (e *Engine) SendReInvite(ctx context.Context, dialog interface{}, sdpBody []byte) error {
	_, err := e.SendReInviteAnswer(ctx, dialog, sdpBody, nil)
	return err
}

// SendReInviteAnswer sends a re-INVITE and returns the peer's answer body from
// the 200 OK. When apply is non-nil it is invoked with that body *before* the
// ACK is written, so local media state is already consistent by the time the
// peer is cleared to send. Any headers given are added to the request.
func (e *Engine) SendReInviteAnswer(ctx context.Context, dialog interface{}, sdpBody []byte, apply func(answer []byte), headers ...sip.Header) ([]byte, error) {
	return e.SendReInviteBody(ctx, dialog, sdpBody, nil, apply, headers...)
}

// SendReInviteBody is SendReInviteAnswer with extra body parts appended, so a
// re-INVITE can carry an updated SIPREC metadata document alongside the offer.
// With no extra parts the request is byte-identical to the plain SDP form.
func (e *Engine) SendReInviteBody(ctx context.Context, dialog interface{}, sdpBody []byte, extra []BodyPart, apply func(answer []byte), headers ...sip.Header) ([]byte, error) {
	res, err := e.SendReInviteResponse(ctx, dialog, sdpBody, extra, apply, headers...)
	if res == nil {
		return nil, err
	}
	return res.Body(), err
}

// SendReInviteResponse is SendReInviteBody returning the whole 2xx, for
// callers that read its headers.
func (e *Engine) SendReInviteResponse(ctx context.Context, dialog interface{}, sdpBody []byte, extra []BodyPart, apply func(answer []byte), headers ...sip.Header) (*sip.Response, error) {
	var (
		do  func(context.Context, *sip.Request) (*sip.Response, error)
		ack func(*sip.Request) error
	)
	switch d := dialog.(type) {
	case *sipgo.DialogServerSession:
		do, ack = d.Do, d.WriteRequest
	case *sipgo.DialogClientSession:
		do, ack = d.Do, d.WriteRequest
	default:
		return nil, fmt.Errorf("unsupported dialog type: %T", dialog)
	}
	req, err := e.newDialogRequest(sip.INVITE, dialog)
	if err != nil {
		return nil, err
	}
	e.appendDialogContact(req, dialog)
	if err := setRequestBody(req, sdpBody, extra); err != nil {
		return nil, err
	}
	req.AppendHeader(e.AllowHeader())
	for _, h := range headers {
		req.AppendHeader(h)
	}

	res, err := do(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("re-INVITE Do: %w", err)
	}
	if !res.IsSuccess() {
		return nil, fmt.Errorf("re-INVITE rejected: %d %s", res.StatusCode, res.Reason)
	}
	// RFC 3261 §12.2.1.2: the 2xx to a target refresh can move the remote target.
	e.refreshRemoteTarget(dialog, res.Contact(), res.Source(), callIDOf(req), "re-INVITE 2xx")

	if apply != nil {
		apply(res.Body())
	}

	ackReq, err := e.newDialogRequest(sip.ACK, dialog)
	if err != nil {
		return res, err
	}
	return res, ack(ackReq)
}

func (e *Engine) registerHandlers() {
	// wrap puts the source allowlist and SIP_DEBUG message dumping in front
	// of a handler. Identity wrapper when both are off.
	wrap := func(h sipgo.RequestHandler) sipgo.RequestHandler {
		if !e.sipDebug && !e.allowlist.enabled() {
			return h
		}
		return func(req *sip.Request, tx sip.ServerTransaction) {
			if !e.allowlist.allows(req.Source()) {
				e.dropUnlisted(req, tx)
				return
			}
			if e.sipDebug {
				e.logSIPMessage("inbound", req)
			}
			h(req, tx)
		}
	}

	e.server.OnInvite(wrap(func(req *sip.Request, tx sip.ServerTransaction) {
		if hasToTag(req) {
			e.handleReInvite(req, tx)
			return
		}
		// Refused before ReadInvite so no dialog is created and the 503
		// beats sipgo's automatic 100 Trying.
		if ok, retryAfter := e.admit(); !ok {
			e.log.Info("INVITE refused: not accepting new calls", "call_id", callIDOf(req), "source", req.Source())
			if rerr := e.respondUnavailable(tx, req, retryAfter); rerr != nil {
				e.log.Error("INVITE: respond 503 failed", "error", rerr)
			}
			return
		}

		ds, err := e.dsCache.ReadInvite(req, tx)
		if err != nil {
			e.log.Error("read invite failed", "error", err)
			res := sip.NewResponseFromRequest(req, sip.StatusInternalServerError, "Internal Server Error", nil)
			res.AppendHeader(e.ServerHeader())
			res.AppendHeader(e.AllowHeader())
			if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
				e.log.Error("INVITE: respond 500 failed", "error", rerr)
			}
			return
		}

		body, err := BodyOf(req)
		if err != nil {
			e.log.Error("parse INVITE body failed", "error", err)
			ds.Respond(sip.StatusBadRequest, "Bad Request Body", nil, e.ServerHeader(), e.AllowHeader())
			return
		}
		offer, ok := body.SDP()
		if !ok {
			e.log.Error("INVITE carries no SDP offer")
			ds.Respond(sip.StatusBadRequest, "Bad SDP", nil, e.ServerHeader(), e.AllowHeader())
			return
		}
		remoteSDP, err := ParseSDP(offer)
		if err != nil {
			e.log.Error("parse offer SDP failed", "error", err)
			ds.Respond(sip.StatusBadRequest, "Bad SDP", nil, e.ServerHeader(), e.AllowHeader())
			return
		}

		from := ""
		if f := req.From(); f != nil {
			from = f.Address.User
		}
		to := ""
		if t := req.To(); t != nil {
			to = t.Address.User
		}

		// Parse session timer headers (RFC 4028).
		var sessionTimer *SessionTimerParams
		if seHdr := req.GetHeader("Session-Expires"); seHdr != nil {
			interval, refresher := ParseSessionExpires(seHdr.Value())
			if interval > 0 {
				var minSE uint32
				if mseHdr := req.GetHeader("Min-SE"); mseHdr != nil {
					minSE = ParseMinSE(mseHdr.Value())
				}
				// Enforce our minimum.
				if minSE < DefaultMinSE {
					minSE = DefaultMinSE
				}
				if interval < minSE {
					interval = minSE
				}
				// Default refresher: prefer uac if they support timer.
				if refresher == "" {
					refresher = "uac"
					if sup := req.GetHeader("Supported"); sup != nil {
						if !containsToken(sup.Value(), "timer") {
							refresher = "uas"
						}
					} else {
						refresher = "uas"
					}
				}
				sessionTimer = &SessionTimerParams{
					Interval:  interval,
					Refresher: refresher,
					MinSE:     minSE,
				}
			}
		}

		call := &InboundCall{
			Dialog:       ds,
			From:         from,
			To:           to,
			RemoteSDP:    remoteSDP,
			Request:      req,
			Body:         body,
			SessionTimer: sessionTimer,
			tx:           tx,
		}

		if e.onInvite != nil {
			// Must block — sipgo calls tx.TerminateGracefully() when this
			// handler returns, which would kill the transaction before any
			// response is sent.  HandleInboundCall blocks until the call ends.
			e.onInvite(call)
		}
	}))

	e.server.OnAck(wrap(func(req *sip.Request, tx sip.ServerTransaction) {
		if err := e.dsCache.ReadAck(req, tx); err != nil {
			e.log.Debug("read ack failed", "error", err)
		}
	}))

	e.server.OnBye(wrap(func(req *sip.Request, tx sip.ServerTransaction) {
		if err := e.dsCache.ReadBye(req, tx); err != nil {
			if err := e.dcCache.ReadBye(req, tx); err != nil {
				// RFC 3261 §8.2.2.1
				e.log.Debug("BYE: no matching dialog, replying 481", "error", err)
				if rerr := e.respondFromSource(tx, req, 481, "Call/Transaction Does Not Exist"); rerr != nil {
					e.log.Error("BYE: respond 481 failed", "error", rerr)
				}
			}
		}
	}))

	e.server.OnCancel(wrap(func(req *sip.Request, tx sip.ServerTransaction) {
		// This handler fires only for CANCELs that didn't match an active
		// INVITE transaction.  For matched CANCELs, sipgo's transaction
		// layer handles both 487 (for INVITE) and 200 OK (for CANCEL)
		// automatically.  Respond 481 per RFC 3261 §9.2.
		callID := ""
		if c := req.CallID(); c != nil {
			callID = c.Value()
		}
		e.log.Info("CANCEL received (unmatched)", "call_id", callID, "source", req.Source())
		res := sip.NewResponseFromRequest(req, 481, "Call/Transaction Does Not Exist", nil)
		res.AppendHeader(e.ServerHeader())
		if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
			e.log.Error("CANCEL: respond 481 failed", "error", rerr)
		}
	}))

	e.server.OnOptions(wrap(func(req *sip.Request, tx sip.ServerTransaction) {
		if !hasToTag(req) {
			if ok, retryAfter := e.admit(); !ok {
				if rerr := e.respondUnavailable(tx, req, retryAfter); rerr != nil {
					e.log.Error("OPTIONS: respond 503 failed", "error", rerr)
				}
				return
			}
		}
		res := sip.NewResponseFromRequest(req, sip.StatusOK, "OK", nil)
		res.AppendHeader(e.ServerHeader())
		res.AppendHeader(e.AllowHeader())
		if rerr := e.respondMaybeFromSource(tx, req, res); rerr != nil {
			e.log.Error("OPTIONS: respond 200 failed", "error", rerr)
		}
	}))

	e.server.OnUpdate(wrap(e.handleUpdate))
	e.server.OnRefer(wrap(e.handleRefer))
	e.server.OnNotify(wrap(e.handleNotify))
	e.server.OnRegister(wrap(e.handleRegister))
	e.server.OnNoRoute(wrap(e.handleNoRoute))
}

// Registrar returns the engine's AOR registry (may be nil when the engine
// was created without one).
func (e *Engine) Registrar() *Registrar { return e.registrar }

// Trunks returns the engine's outbound SIP trunk manager. Always non-nil.
func (e *Engine) Trunks() *TrunkManager { return e.trunks }

// RespondFromSource pins the response destination to the request's UDP
// source so peers with unroutable Via headers still get our reply.
func (e *Engine) RespondFromSource(tx sip.ServerTransaction, req *sip.Request, statusCode int, reason string) error {
	res := sip.NewResponseFromRequest(req, statusCode, reason, nil)
	res.AppendHeader(e.ServerHeader())
	if src := req.Source(); src != "" {
		res.SetDestination(src)
	}
	return tx.Respond(res)
}

func (e *Engine) respondFromSource(tx sip.ServerTransaction, req *sip.Request, statusCode int, reason string) error {
	return e.RespondFromSource(tx, req, statusCode, reason)
}

// pinDestinationToSource sets res.Destination to req.Source() when the
// SIP_USE_SOURCE_SOCKET flag is on. No-op when the flag is off, or when
// req.Source() doesn't resolve to a real address (sipgo's Request.Source
// falls back to a Via-derived ":port" form when SetSource has never been
// called — that's a synthetic request, not something we should route to).
func (e *Engine) pinDestinationToSource(req *sip.Request, res *sip.Response) {
	if !e.useSourceSocket {
		return
	}
	src := req.Source()
	if src == "" || strings.HasPrefix(src, ":") {
		return
	}
	res.SetDestination(src)
	e.destPinned.Add(1)
}

// DestinationsPinned returns the cumulative count of responses whose
// destination has been overridden via SIP_USE_SOURCE_SOCKET. Tests use this
// to assert the flag actually fired rather than silently no-op'd.
func (e *Engine) DestinationsPinned() uint64 {
	return e.destPinned.Load()
}

// respondMaybeFromSource sends a pre-built response, pinning the destination
// to req.Source() when SIP_USE_SOURCE_SOCKET is enabled. Use this for
// response paths that already build their own *sip.Response (to attach
// Server / Content-Type / Session-Expires headers etc).
func (e *Engine) respondMaybeFromSource(tx sip.ServerTransaction, req *sip.Request, res *sip.Response) error {
	e.pinDestinationToSource(req, res)
	return tx.Respond(res)
}

// DialogRespond sends a response on a UAS dialog, pinning the destination to
// the original INVITE source when SIP_USE_SOURCE_SOCKET is enabled. Replaces
// direct calls to dialog.Respond / dialog.RespondSDP — those reach
// tx.Respond internally without giving us a hook to override Destination.
func (e *Engine) DialogRespond(d *sipgo.DialogServerSession, statusCode int, reason string, body []byte, headers ...sip.Header) error {
	res := sip.NewResponseFromRequest(d.InviteRequest, statusCode, reason, body)
	for _, h := range headers {
		res.AppendHeader(h)
	}
	res.AppendHeader(e.AllowHeader())
	if res.Contact() == nil {
		if c := e.inboundDialogContact(d.InviteRequest); c != nil {
			res.AppendHeader(c)
		}
	}
	e.pinDestinationToSource(d.InviteRequest, res)
	return d.WriteResponse(res)
}

// handleRefer dispatches inbound REFER to the onRefer hook (which decides 202 vs decline).
func (e *Engine) handleRefer(req *sip.Request, tx sip.ServerTransaction) {
	e.log.Info("REFER received", "call_id", req.CallID().Value(), "from", req.From().Address.String(), "source", req.Source())
	callID := ""
	if cid := req.CallID(); cid != nil {
		callID = cid.Value()
	}
	hdr := req.GetHeader("Refer-To")
	if hdr == nil {
		if err := e.respondFromSource(tx, req, sip.StatusBadRequest, "Missing Refer-To"); err != nil {
			e.log.Error("REFER: respond 400 failed", "error", err)
		}
		return
	}
	target, replaces, err := ParseReferTo(hdr.Value())
	if err != nil {
		e.log.Error("REFER: bad Refer-To", "error", err, "value", hdr.Value())
		if err := e.respondFromSource(tx, req, sip.StatusBadRequest, "Bad Refer-To"); err != nil {
			e.log.Error("REFER: respond 400 failed", "error", err)
		}
		return
	}
	if e.onRefer == nil {
		if err := e.respondFromSource(tx, req, 501, "Not Implemented"); err != nil {
			e.log.Error("REFER: respond 501 failed", "error", err)
		}
		return
	}
	if tx == nil {
		e.onRefer(callID, target, replaces, req, tx)
		return
	}
	// sipgo ends the transaction when this handler returns. A REFER parked
	// for the application's decision would then be answered outside it, and
	// its retransmissions taken for new REFERs, so stay until it is answered.
	rtx := newReferTx(tx)
	e.onRefer(callID, target, replaces, req, rtx)
	rtx.wait(referAnswerWait)
}

// handleNotify acks any in-dialog NOTIFY and dispatches "refer" sipfrag bodies.
func (e *Engine) handleNotify(req *sip.Request, tx sip.ServerTransaction) {
	if err := e.respondFromSource(tx, req, sip.StatusOK, "OK"); err != nil {
		e.log.Error("NOTIFY: respond 200 failed", "error", err)
	}

	if e.onNotify == nil {
		return
	}
	if ev := req.GetHeader("Event"); ev == nil || !strings.HasPrefix(strings.ToLower(ev.Value()), "refer") {
		return
	}
	terminated := false
	if ss := req.GetHeader("Subscription-State"); ss != nil {
		terminated = strings.HasPrefix(strings.ToLower(ss.Value()), "terminated")
	}
	code, reason := ParseSipfrag(req.Body())
	callID := ""
	if cid := req.CallID(); cid != nil {
		callID = cid.Value()
	}
	e.onNotify(callID, code, reason, terminated)
}

// Serve starts the SIP server and blocks until ctx is cancelled. When
// TLSBindPort is configured it runs UDP and TLS listeners concurrently; if
// either fails the other is torn down via ctx cancellation. A secondary
// UDP listener is started when listenIPV6 is set to a literal distinct from
// listenIP (rare dual-bind case for hosts with bindv6only=1).
func (e *Engine) Serve(ctx context.Context) error {
	udpNet := UDPNetwork(e.listenIP)
	udpAddr := JoinHostPort(e.listenIP, e.bindPort)

	dualBind := e.listenIPV6 != "" && e.listenIPV6 != e.listenIP && UDPNetwork(e.listenIP) != "udp"

	if e.onListening != nil {
		listeners := 1
		if dualBind {
			listeners++
		}
		if e.tcpEnabled {
			listeners++
		}
		if e.tlsPort != 0 {
			listeners++
		}
		var mu sync.Mutex
		bound := 0
		notify := e.onListening
		ctx = context.WithValue(ctx, sipgo.ListenReadyCtxKey, sipgo.ListenReadyFuncCtxValue(func(network, addr string) {
			mu.Lock()
			bound++
			done := bound == listeners
			mu.Unlock()
			if done {
				notify()
			}
		}))
	}

	if e.tlsPort == 0 && !dualBind && !e.tcpEnabled {
		return e.server.ListenAndServe(ctx, udpNet, udpAddr)
	}

	g, gCtx := errgroup.WithContext(ctx)
	g.Go(func() error {
		if err := e.server.ListenAndServe(gCtx, udpNet, udpAddr); err != nil && gCtx.Err() == nil {
			return fmt.Errorf("UDP listener: %w", err)
		}
		return nil
	})

	if dualBind {
		v6Net := UDPNetwork(e.listenIPV6)
		v6Addr := JoinHostPort(e.listenIPV6, e.bindPort)
		g.Go(func() error {
			if err := e.server.ListenAndServe(gCtx, v6Net, v6Addr); err != nil && gCtx.Err() == nil {
				return fmt.Errorf("UDP v6 listener: %w", err)
			}
			return nil
		})
	}

	if e.tcpEnabled {
		tcpAddr := JoinHostPort(e.listenIP, e.bindPort)
		g.Go(func() error {
			if err := e.server.ListenAndServe(gCtx, "tcp", tcpAddr); err != nil && gCtx.Err() == nil {
				return fmt.Errorf("TCP listener: %w", err)
			}
			return nil
		})
	}

	if e.tlsPort != 0 {
		cert, err := tls.LoadX509KeyPair(e.tlsCert, e.tlsKey)
		if err != nil {
			return fmt.Errorf("load TLS cert: %w", err)
		}
		tlsCfg := &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
		tlsAddr := JoinHostPort(e.listenIP, e.tlsPort)
		g.Go(func() error {
			if err := e.server.ListenAndServeTLS(gCtx, "tls", tlsAddr, tlsCfg); err != nil && gCtx.Err() == nil {
				return fmt.Errorf("TLS listener: %w", err)
			}
			return nil
		})
	}

	return g.Wait()
}

// TLSPort returns the configured SIP TLS port (0 = disabled).
func (e *Engine) TLSPort() int { return e.tlsPort }

// ForkTarget identifies one branch of a parallel-forked INVITE: an explicit
// transport-layer destination (ip:port) that overrides the routing implied
// by the Request-URI's host. Used when dialing a registered AOR with one or
// more bound contacts; one ForkTarget per bound contact.
type ForkTarget struct {
	Socket    string // "ip:port"
	Transport string // "udp" | "tcp" | "tls"
}

// InviteOptions holds optional parameters for outbound INVITE.
type InviteOptions struct {
	Codecs       []codec.CodecType                              // Override engine codecs for this call; nil = use engine default
	Headers      []sip.Header                                   // Extra SIP headers to include in the INVITE
	FromUser     string                                         // Override the user part of the From header (caller ID)
	FromHost     string                                         // Override the host part of the From/P-Asserted-Identity URI (e.g. a registered trunk's AOR realm); empty = engine publicHost
	OnEarlyMedia func(remoteSDP *SDPMedia, rtpSess *RTPSession) // Called on first 183 with SDP
	AuthUsername string                                         // SIP digest auth username (optional)
	AuthPassword string                                         // SIP digest auth password (optional)
	CallID       string                                         // Call-ID for the INVITE (every forked branch shares it); empty = random

	// ForkTargets, when non-empty, routes the INVITE to the listed transport
	// addresses. A single target overrides the destination for a single
	// outbound dialog; multiple targets parallel-fork the INVITE and race
	// for the first 2xx (RFC 3261 §16).
	ForkTargets []ForkTarget

	// RouteURI, when set, adds a single loose-route header pointing at the
	// given URI (typically a trunk's upstream proxy/registrar). The ";lr"
	// param is appended if not already present.
	RouteURI *sip.Uri

	// ProxyURI, when set, is an explicitly configured outbound proxy
	// (leg > trunk > SIP_OUTBOUND_PROXY). It outranks RouteURI, which is only
	// the implicit route through a matched trunk's registrar.
	ProxyURI *sip.Uri

	// RTT (T.140 / RFC 4103) parameters. RTTEnabled offers m=text alongside
	// audio in the INVITE. RTTRedundancy controls the RFC 2198 RED depth
	// (0 = plain T.140, no RED).
	RTTEnabled    bool
	RTTRedundancy int

	// Streams, when it holds more than one entry, offers that many m=audio
	// sections. The first is the call's primary bidirectional audio; the rest
	// are additional streams (e.g. a translated feed). Empty or single-entry
	// offers emit exactly the SDP a single-stream call always has.
	Streams []OfferStream

	// SRTP offers SDES-SRTP (RTP/SAVP) on every audio section. The policy
	// outranks it: required always offers SRTP, disabled never does.
	SRTP bool
	// SRTPMode replaces the engine's policy for this call, as a trunk's srtp
	// setting does; empty keeps the engine's.
	SRTPMode SRTPMode

	// BodyParts, when non-empty, sends the offer as a multipart/mixed body with
	// the SDP as its first part and these appended — how RFC 7866 carries the
	// rs-metadata document alongside the offer. Empty emits the plain
	// application/sdp body every other call uses.
	BodyParts []BodyPart
}

// OfferStream describes one m=audio section to offer beyond the defaults.
type OfferStream struct {
	Direction string // "" means sendrecv
	Lang      string // BCP 47 tag for a=lang
	Content   string // a=content, e.g. "main" or "alt"
	Label     string // a=label
}

// zero reports whether the stream carries no attributes, i.e. it is the plain
// bidirectional audio section a legacy offer would emit.
func (o OfferStream) zero() bool {
	return o.Direction == "" && o.Lang == "" && o.Content == "" && o.Label == ""
}

// buildOfferStreams populates cfg.Streams when an offer carries more than the
// one plain audio section, allocating a media socket per extra stream. It
// leaves cfg untouched for a legacy single-stream offer, so that SDP stays
// byte-for-byte what deployed peers already negotiate.
//
// The returned sessions cover only the extra streams; the caller owns the first.
func (e *Engine) buildOfferStreams(cfg *SDPConfig, first *RTPSession, codecs []codec.CodecType, streams []OfferStream) ([]*RTPSession, []AudioStream, error) {
	srtp := len(cfg.Crypto) > 0
	if len(streams) == 0 || (len(streams) == 1 && streams[0].zero()) {
		return nil, nil, nil
	}

	// The first section reuses the socket the caller already bound.
	base := offerStream(*cfg)
	sessions := make([]*RTPSession, 0, len(streams)-1)
	offered := make([]AudioStream, 0, len(streams))

	for i, os := range streams {
		sess := first
		if i > 0 {
			s, err := NewRTPSessionFromAllocator(e.portAlloc)
			if err != nil {
				return sessions, nil, fmt.Errorf("create RTP session for stream %d: %w", i, err)
			}
			sessions = append(sessions, s)
			sess = s
		}
		as := base
		if i > 0 && srtp {
			c, err := NewOfferCrypto()
			if err != nil {
				return sessions, nil, err
			}
			as.Crypto = c
		}
		as.Codecs = codecs
		as.Port = sess.LocalPort()
		as.MID = strconv.Itoa(i)
		as.Direction = os.Direction
		as.Lang = os.Lang
		as.Content = os.Content
		as.Label = os.Label
		offered = append(offered, as)
	}

	cfg.Streams = offered
	return sessions, offered, nil
}

// offeredCrypto lists the attributes offered per audio section, in m-line
// order: from the multi-stream sections when there are any, else the single
// legacy section's.
func offeredCrypto(single []SDESCrypto, streams []AudioStream) [][]SDESCrypto {
	if len(streams) == 0 {
		return [][]SDESCrypto{single}
	}
	out := make([][]SDESCrypto, len(streams))
	for i := range streams {
		out[i] = streams[i].Crypto
	}
	return out
}

// fromIdentity builds the From header and the matching P-Asserted-Identity
// header for an outbound INVITE. The host part comes from opts.FromHost,
// falling back to the engine's publicHost when that is empty.
//
// Returns (nil, nil) when no caller ID was supplied, so the request goes out
// with no explicit From and sipgo synthesizes one (a tagged From derived from
// the client hostname). sipgo only fills in a From when the request has none —
// it never rewrites one we supplied — so callers that do set FromUser keep
// full control of both headers.
//
// P-Asserted-Identity is derived from the same URI as From by construction,
// which is what keeps the asserted identity and the signalled identity in
// lock-step (RFC 3325).
func (e *Engine) fromIdentity(opts InviteOptions) (*sip.FromHeader, sip.Header) {
	if opts.FromUser == "" {
		return nil, nil
	}
	host := opts.FromHost
	if host == "" {
		host = e.publicHost
	}
	fromURI := sip.Uri{Scheme: "sip", User: opts.FromUser, Host: host}
	from := &sip.FromHeader{Address: fromURI}
	from.Params.Add("tag", sip.GenerateTagN(16))
	return from, sip.NewHeader("P-Asserted-Identity", fromURI.String())
}

// Invite sends an outbound INVITE and returns an OutboundCall on success.
// When opts.ForkTargets has more than one entry the INVITE is parallel-forked
// (RFC 3261 §16); the first branch to reach a 2xx response wins and the others
// are CANCELled.
func (e *Engine) Invite(ctx context.Context, recipient sip.Uri, opts InviteOptions) (*OutboundCall, error) {
	call, err := e.invite(ctx, recipient, opts)
	if err == nil {
		return call, nil
	}
	if headers, minSE, ok := raiseSessionExpires(err, opts.Headers); ok {
		e.log.Info("422 Session Interval Too Small, retrying with the peer's Min-SE", "recipient", recipient.String(), "min_se", minSE)
		opts.Headers = headers
		return e.invite(ctx, recipient, opts)
	}
	return nil, err
}

// appendCallID pins the request's Call-ID; with none set, sipgo generates one.
func appendCallID(req *sip.Request, callID string) {
	if callID == "" {
		return
	}
	h := sip.CallIDHeader(callID)
	req.AppendHeader(&h)
}

func (e *Engine) invite(ctx context.Context, recipient sip.Uri, opts InviteOptions) (*OutboundCall, error) {
	if len(opts.ForkTargets) > 1 {
		return e.inviteFork(ctx, recipient, opts)
	}

	// Create RTP session for media
	rtpSess, err := NewRTPSessionFromAllocator(e.portAlloc)
	if err != nil {
		return nil, fmt.Errorf("create RTP session: %w", err)
	}

	var (
		textRtpSess *RTPSession
		ds          *sipgo.DialogClientSession
		committed   bool
		byeOnError  bool
	)
	defer func() {
		if committed {
			return
		}
		if byeOnError && ds != nil {
			e.Bye(ctx, ds)
		}
		rtpSess.Close()
		if textRtpSess != nil {
			textRtpSess.Close()
		}
	}()

	codecs := e.codecs
	if len(opts.Codecs) > 0 {
		codecs = opts.Codecs
	}

	e.log.Info("outbound INVITE", "recipient", recipient.String(), "codecs", fmt.Sprintf("%v", codecs))

	// Pick the advertised IP from the host the INVITE is sent to. Literal
	// hosts decide directly; hostnames go through the OS resolver.
	localIP, localPeer := e.advertisedIPForRecipient(ctx, opts.nextHopHost(recipient))

	offerCrypto, err := e.offerCrypto(opts.SRTPMode, opts.SRTP)
	if err != nil {
		return nil, err
	}

	// Optionally allocate a second RTP session for RTT (m=text).
	cfg := SDPConfig{
		LocalIP:           localIP,
		RTPPort:           rtpSess.LocalPort(),
		Codecs:            codecs,
		AMRWBOctetAligned: e.amrwbOctetAligned,
		AMRNBOctetAligned: e.amrnbOctetAligned,
		Crypto:            offerCrypto,
		Origin:            NewSDPOrigin(),
	}
	extraSess, offered, oerr := e.buildOfferStreams(&cfg, rtpSess, codecs, opts.Streams)
	if oerr != nil {
		for _, s := range extraSess {
			s.Close()
		}
		return nil, oerr
	}

	if opts.RTTEnabled {
		ts, terr := NewRTPSessionFromAllocator(e.portAlloc)
		if terr != nil {
			for _, s := range extraSess {
				s.Close()
			}
			return nil, fmt.Errorf("create text RTP session: %w", terr)
		}
		textRtpSess = ts
		cfg.TextRTPPort = ts.LocalPort()
		cfg.TextT140PT = 99
		cfg.TextREDPT = 98
		cfg.RTTRedundancy = opts.RTTRedundancy
		if offerCrypto != nil {
			if cfg.TextCrypto, terr = NewOfferCrypto(); terr != nil {
				for _, s := range extraSess {
					s.Close()
				}
				return nil, terr
			}
		}
	}

	// Generate SDP offer
	sdpOffer := GenerateOffer(cfg)

	// Build the INVITE request. We construct it manually so we can set
	// a proper typed FromHeader when FromUser is specified (appending a
	// generic "From" header would create a duplicate).
	req := sip.NewRequest(sip.INVITE, recipient)
	if err := setRequestBody(req, sdpOffer, opts.BodyParts); err != nil {
		for _, s := range extraSess {
			s.Close()
		}
		return nil, err
	}
	req.AppendHeader(e.AllowHeader())
	req.AppendHeader(e.UserAgentHeader())
	appendCallID(req, opts.CallID)

	if from, pai := e.fromIdentity(opts); from != nil {
		req.AppendHeader(from)
		req.AppendHeader(pai)
	}

	for _, h := range opts.Headers {
		req.AppendHeader(h)
	}

	// Optional loose-route header — used to route the INVITE through a proxy
	// or a trunk's upstream registrar even when the Request-URI's host would
	// route elsewhere (RFC 3261 §16.12.1).
	//
	// Next-hop precedence: a recipient that resolved to a locally-registered
	// contact is not an outbound call, so a configured proxy does not apply to
	// it; otherwise an explicit proxy outranks a trunk's registrar route.
	route := opts.RouteURI
	if opts.ProxyURI != nil && len(opts.ForkTargets) == 0 {
		route = opts.ProxyURI
	}
	// sipgo honours a ";transport=" param on the next hop but leaves a "sips:"
	// one on UDP, so set the transport ourselves rather than rely on its
	// fallback order. Fork targets override this below.
	if tp := nextHopTransport(route, recipient); tp != "" && !strings.EqualFold(tp, "udp") {
		req.SetTransport(strings.ToUpper(tp))
	}
	if route != nil {
		req.AppendHeader(looseRouteHeader(*route))
	}

	// Single-contact AOR resolution produced one ForkTarget: pin the transport
	// destination to the bound contact socket while leaving the Request-URI as
	// the dialed AOR. RFC 3261 §9.1 requires a CANCEL to reuse the INVITE's
	// Request-URI and be sent to the same next hop; sipgo builds the CANCEL
	// from the INVITE but does NOT preserve SetDestination — it only copies
	// Route headers — so without a Route the CANCEL would re-resolve the AOR
	// host (possibly ourselves). We therefore add a loose Route to the contact
	// socket, which both directs the INVITE and survives onto the CANCEL. A
	// route header already provides this, so skip it then.
	if len(opts.ForkTargets) == 1 {
		t := opts.ForkTargets[0]
		if t.Transport != "" {
			req.SetTransport(strings.ToUpper(t.Transport))
		}
		if t.Socket != "" {
			if route == nil {
				host, port := splitHostPort(t.Socket)
				contactRoute := sip.Uri{Scheme: "sip", Host: host, Port: port}
				req.AppendHeader(looseRouteHeader(contactRoute))
			}
			req.SetDestination(t.Socket)
		}
	}

	contactHost := ""
	if localPeer {
		contactHost = localIP
	}
	if c := e.outboundContact(req, contactHost); c != nil {
		req.AppendHeader(c)
	}

	e.logSIPMessage("outbound", req)

	// Send INVITE via dialog client cache
	ds, err = e.dcCache.WriteInvite(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("invite: %w", err)
	}

	// Wait for 200 OK, processing provisional responses (183) for early media
	var earlyMediaSent bool
	answerOpts := sipgo.AnswerOptions{
		Username: opts.AuthUsername,
		Password: opts.AuthPassword,
	}
	answerOpts.OnResponse = func(res *sip.Response) error {
		e.logSIPMessage("inbound", res)
		if opts.OnEarlyMedia == nil {
			return nil
		}
		if earlyMediaSent {
			return nil
		}
		if res.StatusCode != sip.StatusSessionInProgress {
			return nil
		}
		body := res.Body()
		if len(body) == 0 {
			return nil
		}
		remoteSDP, err := ParseSDPMessage(res)
		if err != nil {
			e.log.Warn("early media: parse 183 SDP failed", "error", err)
			return nil // non-fatal, keep waiting for 200
		}
		if err := applyAnswerSRTP([]*RTPSession{rtpSess}, [][]SDESCrypto{offerCrypto}, remoteSDP); err != nil {
			e.log.Warn("early media: ignoring 183", "error", err)
			return nil
		}
		if err := rtpSess.SetRemote(remoteSDP.RemoteIP, remoteSDP.RemotePort); err != nil {
			e.log.Warn("early media: set remote failed", "error", err)
			return nil
		}
		earlyMediaSent = true
		// Send a burst of silence RTP for NAT port-latching before
		// the leg's media pipeline starts its own writeLoop.
		if len(remoteSDP.Codecs) > 0 {
			rtpSess.SendKeepalive(remoteSDP.Codecs[0].PayloadType(), 3)
		}
		opts.OnEarlyMedia(remoteSDP, rtpSess)
		return nil
	}
	if err := ds.WaitAnswer(ctx, answerOpts); err != nil {
		return nil, fmt.Errorf("wait answer: %w", err)
	}
	if ds.InviteResponse != nil {
		e.logSIPMessage("inbound", ds.InviteResponse)
	}

	if err := e.ack(ctx, ds); err != nil {
		return nil, fmt.Errorf("ack: %w", err)
	}
	// Dialog fully established — any subsequent error must BYE.
	byeOnError = true

	// Parse answer SDP from 200 OK response
	remoteSDP, err := ParseSDPMessage(ds.InviteResponse)
	if err != nil {
		return nil, fmt.Errorf("parse answer SDP: %w", err)
	}

	if err := applyAnswerSRTP(append([]*RTPSession{rtpSess}, extraSess...), offeredCrypto(offerCrypto, offered), remoteSDP); err != nil {
		return nil, err
	}
	if c := rtpSess.LocalCrypto(); c != nil {
		e.log.Info("SRTP negotiated", "recipient", recipient.String(), "suite", c.Suite)
	}

	// Set remote RTP address
	if err := rtpSess.SetRemote(remoteSDP.RemoteIP, remoteSDP.RemotePort); err != nil {
		return nil, fmt.Errorf("set remote: %w", err)
	}

	// Send a burst of silence RTP for NAT port-latching. The leg's full
	// media pipeline (writeLoop) starts shortly after, but this ensures
	// the first packets go out immediately after we learn the remote address.
	if len(remoteSDP.Codecs) > 0 {
		rtpSess.SendKeepalive(remoteSDP.Codecs[0].PayloadType(), 3)
	}

	// Wire the text RTP session to the answer's text section, if accepted.
	// Mirrors the acceptance test in SIPLeg.adoptOutboundTextSession so the
	// engine never returns a session the leg will discard.
	if textRtpSess != nil {
		if remoteSDP.Text != nil && remoteSDP.Text.RemotePort != 0 && remoteSDP.Text.T140PT != 0 {
			if err := keyAnswerText(textRtpSess, cfg.TextCrypto, remoteSDP.Text); err != nil {
				return nil, err
			}
			if err := textRtpSess.SetRemote(remoteSDP.Text.RemoteIP, remoteSDP.Text.RemotePort); err != nil {
				e.log.Warn("text RTP set remote failed", "error", err)
				textRtpSess.Close()
				textRtpSess = nil
			}
		} else {
			// Peer rejected RTT (no m=text, port=0, or no t140/1000 codec).
			textRtpSess.Close()
			textRtpSess = nil
		}
	}

	sessionTimer := AnsweredSessionTimer(ds.InviteResponse)

	committed = true
	return &OutboundCall{
		Dialog:         ds,
		RemoteSDP:      remoteSDP,
		RTPSess:        rtpSess,
		ExtraRTPSess:   extraSess,
		OfferedStreams: offered,
		TextRTPSess:    textRtpSess,
		SessionTimer:   sessionTimer,
		LocalIP:        localIP,
		Origin:         cfg.Origin,
	}, nil
}

// Codecs returns the engine's supported codecs.
func (e *Engine) Codecs() []codec.CodecType {
	return e.codecs
}

// StrictMLineAnswer reports whether answers cover every offered m= section.
func (e *Engine) StrictMLineAnswer() bool { return e.strictMLineAnswer }

// SRTPMode returns the configured SDES-SRTP policy.
func (e *Engine) SRTPMode() SRTPMode {
	if e.srtpMode == "" {
		return SRTPOptional
	}
	return e.srtpMode
}

// EffectiveSRTPMode returns override when set, else the engine's policy.
func (e *Engine) EffectiveSRTPMode(override SRTPMode) SRTPMode {
	if override != "" {
		return override
	}
	return e.SRTPMode()
}

// RTCPInterval returns the RTCP report interval, or zero when RTCP is off.
func (e *Engine) RTCPInterval() time.Duration { return e.rtcpInterval }

// offerCrypto returns the a=crypto attributes for a new offer's audio section,
// or nil when the call carries plain RTP. The policy outranks the call's own
// request.
func (e *Engine) offerCrypto(override SRTPMode, requested bool) ([]SDESCrypto, error) {
	switch e.EffectiveSRTPMode(override) {
	case SRTPRequired:
	case SRTPDisabled:
		return nil, nil
	default:
		if !requested {
			return nil, nil
		}
	}
	return NewOfferCrypto()
}

// applyAnswerSRTP keys each offered audio section's session from the peer's
// answer, matched positionally. A section offered with SRTP that the peer
// accepted without a matching attribute fails the call rather than fall back
// to plain RTP.
func applyAnswerSRTP(sessions []*RTPSession, offered [][]SDESCrypto, answer *SDPMedia) error {
	for i, sess := range sessions {
		if i >= len(offered) || len(offered[i]) == 0 {
			continue
		}
		if i >= len(answer.Audio) || answer.Audio[i].RemotePort == 0 {
			continue
		}
		ra := &answer.Audio[i]
		local, remote, ok := AnswerCryptoFor(offered[i], ra.Crypto)
		if !ok || !protoIsSDES(ra.Proto) {
			return fmt.Errorf("%w: audio stream %d: answer accepts none of the offered SRTP crypto suites", ErrNotAcceptable, i)
		}
		if err := sess.SetSRTP(local, remote); err != nil {
			return fmt.Errorf("audio stream %d: %w", i, err)
		}
	}
	return nil
}

// keyAnswerText keys the text session from the answer to an offer that
// carried the given text crypto. As with audio, an SRTP offer the peer
// accepts without one of our keys fails rather than falling back to plain.
func keyAnswerText(sess *RTPSession, offered []SDESCrypto, answer *SDPTextMedia) error {
	if len(offered) == 0 {
		return nil
	}
	local, remote, ok := AnswerCryptoFor(offered, answer.Crypto)
	if !ok || !protoIsSDES(answer.Proto) {
		return fmt.Errorf("%w: text stream: answer accepts none of the offered SRTP crypto suites", ErrNotAcceptable)
	}
	return sess.SetSRTP(local, remote)
}

// AMRWBMode returns the configured AMR-WB encoder speech mode (0..8).
func (e *Engine) AMRWBMode() int { return e.amrwbMode }

// AMRWBOctetAligned reports whether AMR-WB offers advertise octet-aligned framing.
func (e *Engine) AMRWBOctetAligned() bool { return e.amrwbOctetAligned }

// AMRNBMode returns the configured AMR-NB encoder speech mode (0..7).
func (e *Engine) AMRNBMode() int { return e.amrnbMode }

// OpusBitrate returns the configured Opus target bitrate in bps (0 = default).
func (e *Engine) OpusBitrate() int { return e.opusBitrate }

// AMRNBOctetAligned reports whether AMR-NB offers advertise octet-aligned framing.
func (e *Engine) AMRNBOctetAligned() bool { return e.amrnbOctetAligned }

// BindIP returns the engine's IPv4 advertised address. May be empty in
// IPv6-only deployments.
func (e *Engine) BindIP() string {
	return e.bindIP
}

// BindIPV6 returns the engine's IPv6 advertised address. Empty when no v6
// is configured.
func (e *Engine) BindIPV6() string {
	return e.bindIPV6
}

// AdvertisedIPForFamily returns the configured advertised IP for the given
// SDP address family token ("IP4" or "IP6"). Falls back to the other family
// when the requested one is unconfigured. Returns empty when neither is
// configured (caller should reject the call).
func (e *Engine) AdvertisedIPForFamily(family string) string {
	switch family {
	case "IP6":
		if e.bindIPV6 != "" {
			return e.bindIPV6
		}
		return e.bindIP
	default:
		if e.bindIP != "" {
			return e.bindIP
		}
		return e.bindIPV6
	}
}

// advertisedIPForRecipient picks the advertised IP for an outbound INVITE
// based on the resolved family of the target host. Literal hosts decide
// directly; hostnames are resolved with a short timeout and fall back to
// the IPv4 advertised IP on failure (preserves prior behavior). local
// reports that the target is on a local network and got the local address.
func (e *Engine) advertisedIPForRecipient(ctx context.Context, host string) (ip string, local bool) {
	// SIP URI hosts may carry the IPv6 brackets ("[::1]"); strip for parsing.
	host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
	if family := AddressFamily(host); family != "" {
		if ip := e.localAdvertisedIP(host); ip != "" {
			return ip, true
		}
		return e.AdvertisedIPForFamily(family), false
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, err := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if err != nil || len(addrs) == 0 {
		return e.AdvertisedIPForFamily("IP4"), false
	}
	for _, a := range addrs {
		if a.IP.To4() != nil {
			if ip := e.localAdvertisedIP(a.IP.String()); ip != "" {
				return ip, true
			}
			if e.bindIP != "" {
				return e.bindIP, false
			}
			break
		}
	}
	for _, a := range addrs {
		if a.IP.To4() == nil && a.IP.To16() != nil {
			if e.bindIPV6 != "" {
				return e.bindIPV6, false
			}
			break
		}
	}
	return e.AdvertisedIPForFamily("IP4"), false
}

// PublicHost returns the canonical signalling hostname (SIP_DOMAIN when
// set, otherwise the advertised IP).
func (e *Engine) PublicHost() string {
	return e.publicHost
}

func (e *Engine) SIPHost() string {
	return e.sipHost
}

// ServerHeader returns a SIP Server header for UAS responses.
func (e *Engine) ServerHeader() sip.Header {
	return sip.NewHeader("Server", e.sipHost)
}

// UserAgentHeader returns a SIP User-Agent header for UAC requests.
// Mirrors the Server header so peers see the same identity in both directions.
func (e *Engine) UserAgentHeader() sip.Header {
	return sip.NewHeader("User-Agent", e.sipHost)
}

// AllowHeader returns an Allow header listing every SIP method this UA
// answers (RFC 3261 §20.5). The list comes from sipgo's registered request
// handlers so it can never drift from the methods we actually accept.
func (e *Engine) AllowHeader() sip.Header {
	methods := e.server.RegisteredMethods()
	if len(methods) == 0 {
		return sip.NewHeader("Allow", "")
	}
	order := []string{"INVITE", "ACK", "CANCEL", "BYE", "UPDATE", "INFO", "PRACK", "REFER", "NOTIFY", "OPTIONS", "MESSAGE", "REGISTER", "SUBSCRIBE", "PUBLISH"}
	seen := make(map[string]bool, len(methods))
	for _, m := range methods {
		seen[m] = true
	}
	out := make([]string, 0, len(methods))
	for _, m := range order {
		if seen[m] {
			out = append(out, m)
			delete(seen, m)
		}
	}
	for m := range seen {
		out = append(out, m)
	}
	return sip.NewHeader("Allow", strings.Join(out, ", "))
}

// PortAllocator returns the engine's port allocator (nil if OS-assigned).
func (e *Engine) PortAllocator() *PortAllocator {
	return e.portAlloc
}
