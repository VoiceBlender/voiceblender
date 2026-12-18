package sip

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

// adoptRemoteTargetTransport sends the dialog's later requests (ACK, BYE,
// re-INVITE, NOTIFY) over the transport the peer's Contact names. RFC 3261
// §12.2.1.1 resolves the remote target with RFC 3263, where an explicit
// transport parameter decides; sipgo instead stamps every in-dialog request
// with the INVITE's transport. A Contact without the parameter keeps the
// INVITE's transport, and a dialog set up to a sips: URI stays on TLS.
func adoptRemoteTargetTransport(ds *sipgo.DialogClientSession) {
	if ds == nil || ds.InviteRequest == nil || ds.InviteResponse == nil {
		return
	}
	// Requests that keep going to the preloaded next hop use its transport.
	if ds.InviteRequest.Route() != nil && len(ds.InviteResponse.GetHeaders("Record-Route")) == 0 {
		return
	}
	tp := contactTransport(ds.InviteResponse.Contact())
	if tp == "" {
		return
	}
	current := ds.InviteRequest.Transport()
	if strings.EqualFold(current, tp) {
		return
	}
	if ds.InviteRequest.Recipient.IsEncrypted() && tp != "TLS" {
		return
	}
	ds.InviteRequest.SetTransport(tp)
}

// contactTransport is the transport a Contact's URI names, or "" for none.
func contactTransport(c *sip.ContactHeader) string {
	if c == nil || c.Address.UriParams == nil {
		return ""
	}
	tp, ok := c.Address.UriParams.Get("transport")
	if !ok || tp == "" {
		return ""
	}
	tp = strings.ToUpper(tp)
	if c.Address.IsEncrypted() && tp == "TCP" {
		tp = "TLS"
	}
	return tp
}

// remoteTarget is where this side sends in-dialog requests (RFC 3261
// §12.2.1.1): the remote target URI and, for SIP_USE_SOURCE_SOCKET, the
// address the peer sent that target from.
type remoteTarget struct {
	uri    sip.Uri
	source string
}

// dialogTarget is a dialog's remote target. Target refresh requests
// (re-INVITE, UPDATE) and the 2xx to our own re-INVITE replace it (RFC 3261
// §12.2, RFC 3311 §5.1). sipgo derives the target from the dialog-creating
// messages, which other goroutines read concurrently, so the engine keeps its
// own copy instead of rewriting them.
type dialogTarget struct {
	// routed: requests follow the route set, which a refresh never changes.
	routed bool
	// transport is the dialog's: sipgo sends every in-dialog request on it.
	transport string
	// nextHop is where our INVITE's preloaded Route sent it. With no route
	// set, requests still go there, without a Route (RFC 3261 §8.1.2).
	nextHop string

	mu  sync.Mutex
	cur remoteTarget
}

func newDialogTarget(uri sip.Uri, source, transport string, routed bool) *dialogTarget {
	return &dialogTarget{
		routed:    routed,
		transport: transport,
		cur:       remoteTarget{uri: *uri.Clone(), source: source},
	}
}

// serverDialogTarget is the target a UAS dialog starts with: the INVITE's
// Contact and source.
func serverDialogTarget(d *sipgo.DialogServerSession) *dialogTarget {
	req := d.InviteRequest
	uri := req.Recipient
	if c := req.Contact(); c != nil {
		uri = c.Address
	} else if f := req.From(); f != nil {
		uri = f.Address
	}
	return newDialogTarget(uri, req.Source(), req.Transport(), len(req.GetHeaders("Record-Route")) > 0)
}

// clientDialogTarget is the target a UAC dialog starts with: the 2xx's
// Contact and source.
func clientDialogTarget(d *sipgo.DialogClientSession) *dialogTarget {
	res := d.InviteResponse
	uri := d.InviteRequest.Recipient
	if c := res.Contact(); c != nil {
		uri = c.Address
	}
	t := newDialogTarget(uri, res.Source(), d.InviteRequest.Transport(), len(res.GetHeaders("Record-Route")) > 0)
	if !t.routed && d.InviteRequest.Route() != nil {
		t.nextHop = d.InviteRequest.Destination()
	}
	return t
}

func (t *dialogTarget) current() remoteTarget {
	t.mu.Lock()
	defer t.mu.Unlock()
	return remoteTarget{uri: *t.cur.uri.Clone(), source: t.cur.source}
}

// refresh makes contact's URI the remote target and, when routable, source
// the address requests are pinned to. A Contact that cannot be a target
// changes nothing. It reports whether the target changed.
func (t *dialogTarget) refresh(contact *sip.ContactHeader, source string) (remoteTarget, bool) {
	if !validTargetContact(contact) {
		return remoteTarget{}, false
	}
	uri := contact.Address.Clone()
	t.mu.Lock()
	defer t.mu.Unlock()
	next := remoteTarget{uri: *uri, source: t.cur.source}
	if routableSource(source) {
		next.source = source
	}
	if next.source == t.cur.source && next.uri.String() == t.cur.uri.String() {
		return remoteTarget{}, false
	}
	t.cur = next
	return remoteTarget{uri: *next.uri.Clone(), source: next.source}, true
}

// validTargetContact reports whether c names a SIP URI a request can be sent
// to: not the "*" of a REGISTER, and not another scheme.
func validTargetContact(c *sip.ContactHeader) bool {
	if c == nil || c.Address.Wildcard || c.Address.Host == "" {
		return false
	}
	return strings.EqualFold(c.Address.Scheme, "sip") || strings.EqualFold(c.Address.Scheme, "sips")
}

// routableSource reports whether src is a real address. sipgo's Source falls
// back to a Via-derived ":port" form for a message that never hit the wire.
func routableSource(src string) bool {
	return src != "" && !strings.HasPrefix(src, ":")
}

// dialogTarget returns the remote target the dialog caches keep for dialog,
// or one derived from the dialog-creating messages once they no longer hold it.
func (e *Engine) dialogTarget(dialog interface{}) (*dialogTarget, error) {
	switch d := dialog.(type) {
	case *sipgo.DialogServerSession:
		if d == nil || d.InviteRequest == nil {
			return nil, fmt.Errorf("server dialog has no INVITE")
		}
		if t := e.dsCache.target(d); t != nil {
			return t, nil
		}
		return serverDialogTarget(d), nil
	case *sipgo.DialogClientSession:
		if d == nil || d.InviteRequest == nil || d.InviteResponse == nil {
			return nil, fmt.Errorf("client dialog has no INVITE response")
		}
		if t := e.dcCache.target(d); t != nil {
			return t, nil
		}
		return clientDialogTarget(d), nil
	default:
		return nil, fmt.Errorf("unsupported dialog type: %T", dialog)
	}
}

// newDialogRequest starts an in-dialog request to the dialog's current remote
// target. The dialog adds the dialog headers and route set when sending it.
func (e *Engine) newDialogRequest(method sip.RequestMethod, dialog interface{}) (*sip.Request, error) {
	t, err := e.dialogTarget(dialog)
	if err != nil {
		return nil, err
	}
	cur := t.current()
	req := sip.NewRequest(method, cur.uri)
	switch {
	case e.useSourceSocket && !t.routed && routableSource(cur.source):
		req.SetDestination(cur.source)
	case t.nextHop != "":
		req.SetDestination(t.nextHop)
	}
	return req, nil
}

// refreshRemoteTarget applies a target refresh received in a request, or in
// the 2xx to our own re-INVITE. A missing or unusable Contact changes nothing.
func (e *Engine) refreshRemoteTarget(dialog interface{}, contact *sip.ContactHeader, source, callID, trigger string) {
	var (
		t    *dialogTarget
		role string
	)
	switch d := dialog.(type) {
	case *sipgo.DialogServerSession:
		t, role = e.dsCache.target(d), "uas"
	case *sipgo.DialogClientSession:
		t, role = e.dcCache.target(d), "uac"
	}
	if t == nil {
		return
	}
	if !e.useSourceSocket {
		source = ""
	}
	cur, changed := t.refresh(contact, source)
	if !changed {
		return
	}
	args := []any{"call_id", callID, "trigger", trigger, "role", role, "target", cur.uri.String()}
	if e.useSourceSocket && !t.routed {
		args = append(args, "destination", cur.source)
	}
	e.log.Info("remote target refreshed", args...)
	// sipgo sends every in-dialog request on the transport the dialog was set
	// up on; that only matters when requests go to the Contact itself.
	if tp := contactTransport(contact); tp != "" && !t.routed && t.nextHop == "" && !strings.EqualFold(tp, t.transport) {
		e.log.Warn("remote target names another transport; in-dialog requests stay on the dialog's",
			"call_id", callID, "transport", tp, "dialog_transport", t.transport)
	}
}

// Bye ends an established dialog with a BYE to its current remote target.
// Use it instead of the dialog's own Bye, which addresses the Contact the
// dialog was set up with.
func (e *Engine) Bye(ctx context.Context, dialog interface{}) error {
	req, err := e.newDialogRequest(sip.BYE, dialog)
	if err != nil {
		return err
	}
	switch d := dialog.(type) {
	case *sipgo.DialogServerSession:
		return d.WriteBye(ctx, req)
	case *sipgo.DialogClientSession:
		return d.WriteBye(ctx, req)
	}
	return nil
}

// ack confirms the 2xx that established an outbound dialog.
func (e *Engine) ack(ctx context.Context, ds *sipgo.DialogClientSession) error {
	req, err := e.newDialogRequest(sip.ACK, ds)
	if err != nil {
		return err
	}
	e.appendDialogContact(req, ds)
	req.Laddr = ds.InviteRequest.Laddr
	return ds.WriteAck(ctx, req)
}
