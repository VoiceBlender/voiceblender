package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/VoiceBlender/voiceblender/internal/audiofilter"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/amd"
	"github.com/VoiceBlender/voiceblender/internal/codec"
	"github.com/VoiceBlender/voiceblender/internal/events"
	"github.com/VoiceBlender/voiceblender/internal/leg"
	"github.com/VoiceBlender/voiceblender/internal/mixer"
	"github.com/VoiceBlender/voiceblender/internal/room"
	sipmod "github.com/VoiceBlender/voiceblender/internal/sip"
	"github.com/VoiceBlender/voiceblender/internal/speaking"
	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
	"github.com/go-chi/chi/v5"
)

func (s *Server) toLegView(l leg.Leg) LegView {
	return LegView{
		ID:         l.ID(),
		Type:       l.Type(),
		State:      l.State(),
		RoomID:     l.RoomID(),
		Muted:      l.IsMuted(),
		Deaf:       l.IsDeaf(),
		AcceptDTMF: l.AcceptDTMF(),
		Held:       l.IsHeld(),
		Role:       l.Role(),
		AppID:      l.AppID(),
		SIPHeaders: l.SIPHeaders(),
		Headers:    l.Headers(),
		CustomData: s.Bus.CustomData.Leg(l.ID()),
		Filters:    fromFilterSpecs(s.effectiveFilters(l)),
		SIPCallID:  sipCallID(l),
	}
}

// sipCallID is the SIP Call-ID of a SIP-signalled leg, empty for any other.
func sipCallID(l leg.Leg) string {
	if c, ok := l.(interface{ CallID() string }); ok {
		return c.CallID()
	}
	return ""
}

// effectiveFilters is the chain that actually runs for a leg: its own when it
// chose one, else the server default. Mirrors Room.legFilters, which makes the
// same decision when the participant is built.
func (s *Server) effectiveFilters(l leg.Leg) []audiofilter.Spec {
	if f := l.Filters(); f != nil {
		return f
	}
	return s.RoomMgr.DefaultFilters()
}

func fromFilterSpecs(in []audiofilter.Spec) []FilterSpec {
	if len(in) == 0 {
		return nil
	}
	out := make([]FilterSpec, 0, len(in))
	for _, f := range in {
		out = append(out, FilterSpec{Type: f.Type, Params: map[string]float64(f.Params)})
	}
	return out
}

// Observer keys on a leg's filter chain. Each detection path attaches under
// its own key so they coexist and detach independently.
const (
	observerVAD = "vad"
	observerAMD = "amd"
)

// disconnectData builds the typed event data for a leg.disconnected event,
// including CDR (reason, timing) and optional quality metrics.
func disconnectData(l leg.Leg, reason string) *events.LegDisconnectedData {
	now := time.Now()
	d := &events.LegDisconnectedData{
		LegScope:  events.LegScope{LegID: l.ID(), AppID: l.AppID()},
		SIPCallID: sipCallID(l),
		CDR: events.CallCDR{
			Reason:        reason,
			DurationTotal: roundTo2(now.Sub(l.CreatedAt()).Seconds()),
		},
	}
	if answered := l.AnsweredAt(); !answered.IsZero() {
		d.CDR.DurationAnswered = roundTo2(now.Sub(answered).Seconds())
	}
	if stats := l.RTPStats(); stats.PacketsReceived > 0 {
		d.Quality = &events.CallQuality{
			MOSScore:        stats.MOSScore,
			PacketsReceived: stats.PacketsReceived,
			PacketsLost:     stats.PacketsLost,
			JitterMs:        stats.JitterMs,
		}
		if o := stats.Outbound; o != nil {
			d.Quality.Outbound = &events.OutboundQuality{
				PacketsSent: o.PacketsSent,
				PacketsLost: o.PacketsLost,
				JitterMs:    o.JitterMs,
				RTTMs:       o.RTTMs,
			}
		}
	}
	return d
}

// publishDisconnect publishes leg.disconnected then clears the per-leg
// webhook. Order matters: the clear must follow publish so the event has
// a route. ClaimDisconnect gates racing termination paths.
func (s *Server) publishDisconnect(l leg.Leg, reason string) {
	if !l.ClaimDisconnect() {
		return
	}
	s.Bus.Publish(events.LegDisconnected, disconnectData(l, reason))
	s.Webhooks.ClearLegWebhook(l.ID())
	s.Bus.CustomData.ClearLeg(l.ID())
}

// validateCustomData enforces CUSTOM_DATA_MAX_BYTES. The JSON decoder already
// guarantees well-formed input and any JSON value is accepted, so size is the
// only check.
func (s *Server) validateCustomData(cd events.CustomData) error {
	if max := s.Config.CustomDataMaxBytes; max > 0 && len(cd) > max {
		return newAPIError(http.StatusBadRequest,
			"custom_data is %d bytes, exceeds limit of %d", len(cd), max)
	}
	return nil
}

// parseCustomDataQuery reads a custom_data query parameter, which carries the
// JSON value directly rather than arriving through a body decoder.
func (s *Server) parseCustomDataQuery(raw string) (events.CustomData, error) {
	if raw == "" {
		return nil, nil
	}
	if !json.Valid([]byte(raw)) {
		return nil, newAPIError(http.StatusBadRequest, "custom_data is not valid JSON")
	}
	cd := events.CustomData(raw)
	if err := s.validateCustomData(cd); err != nil {
		return nil, err
	}
	return cd, nil
}

// applyCustomData attaches cd to legID. An omitted value leaves any existing
// data untouched; an explicit JSON null clears it.
func (s *Server) applyCustomData(legID string, cd events.CustomData) {
	switch {
	case len(cd) == 0:
	case cd.IsNull():
		s.Bus.CustomData.ClearLeg(legID)
	default:
		s.Bus.CustomData.SetLeg(legID, cd)
	}
}

// doSetLegCustomData replaces the leg's custom data. A JSON null clears it,
// matching the semantics of the answer/ring/early-media bodies.
func (s *Server) doSetLegCustomData(legID string, req SetLegCustomDataRequest) (LegView, error) {
	l, ok := s.LegMgr.Get(legID)
	if !ok {
		return LegView{}, newAPIError(http.StatusNotFound, "leg not found")
	}
	if len(req.CustomData) == 0 {
		return LegView{}, newAPIError(http.StatusBadRequest, "custom_data is required")
	}
	if err := s.validateCustomData(req.CustomData); err != nil {
		return LegView{}, err
	}
	s.applyCustomData(legID, req.CustomData)
	return s.toLegView(l), nil
}

// doSetLegFilters replaces a leg's ingress chain while the call is up.
func (s *Server) doSetLegFilters(legID string, req SetLegFiltersRequest) (LegView, error) {
	l, ok := s.LegMgr.Get(legID)
	if !ok {
		return LegView{}, newAPIError(http.StatusNotFound, "leg not found")
	}
	specs, err := s.toFilterSpecs(req.Filters)
	if err != nil {
		return LegView{}, err
	}
	if specs == nil {
		specs = []audiofilter.Spec{}
	}

	// The live chain lives on the mixer participant, so the leg must be in a
	// room for there to be anything to change.
	roomID := l.RoomID()
	if roomID == "" {
		return LegView{}, newAPIError(http.StatusConflict, "leg is not in a room, so it has no audio chain to change")
	}
	rm, ok := s.RoomMgr.Get(roomID)
	if !ok {
		return LegView{}, newAPIError(http.StatusConflict, "leg's room not found")
	}
	found, err := rm.SetLegFilters(legID, specs)
	if err != nil {
		return LegView{}, newAPIError(http.StatusConflict, "%s", err.Error())
	}
	if !found {
		return LegView{}, newAPIError(http.StatusConflict, "leg has no audio chain in its room")
	}

	// Keep the leg's own record in step, so the view and any later room move
	// carry the chain that is actually running.
	l.SetFilters(specs)
	return s.toLegView(l), nil
}

func (s *Server) setLegFilters(w http.ResponseWriter, r *http.Request) {
	var req SetLegFiltersRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	view, err := s.doSetLegFilters(chi.URLParam(r, "id"), req)
	if err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) doDeleteLegCustomData(legID string) (LegView, error) {
	l, ok := s.LegMgr.Get(legID)
	if !ok {
		return LegView{}, newAPIError(http.StatusNotFound, "leg not found")
	}
	s.Bus.CustomData.ClearLeg(legID)
	return s.toLegView(l), nil
}

func (s *Server) setLegCustomData(w http.ResponseWriter, r *http.Request) {
	var req SetLegCustomDataRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	view, err := s.doSetLegCustomData(chi.URLParam(r, "id"), req)
	if err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) deleteLegCustomData(w http.ResponseWriter, r *http.Request) {
	view, err := s.doDeleteLegCustomData(chi.URLParam(r, "id"))
	if err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func roundTo2(v float64) float64 {
	return math.Round(v*100) / 100
}

// inviteFailureReason maps a SIP INVITE error to a disconnect reason string.
func inviteFailureReason(err error, hasRingTimeout bool, ctx context.Context) string {
	// Ring timeout — context deadline exceeded while waiting for answer.
	if hasRingTimeout && ctx.Err() == context.DeadlineExceeded {
		return "ring_timeout"
	}

	// SIP response codes from sipgo's ErrDialogResponse.
	// sipgo returns both *ErrDialogResponse and ErrDialogResponse, so try both.
	var dialogErrPtr *sipgo.ErrDialogResponse
	var dialogErr sipgo.ErrDialogResponse
	var res *sip.Response
	if errors.As(err, &dialogErrPtr) {
		res = dialogErrPtr.Res
	} else if errors.As(err, &dialogErr) {
		res = dialogErr.Res
	}
	if res != nil {
		switch res.StatusCode {
		case sip.StatusBusyHere: // 486
			return "busy"
		case 480: // Temporarily Unavailable
			return "unavailable"
		case sip.StatusNotFound: // 404
			return "not_found"
		case sip.StatusForbidden: // 403
			return "forbidden"
		case 401, 407: // Unauthorized / Proxy Authentication Required
			return "unauthorized"
		case 408: // Request Timeout
			return "timeout"
		case 487: // Request Terminated (CANCEL was sent)
			return "cancelled"
		case 488: // Not Acceptable Here
			return "not_acceptable"
		case 503: // Service Unavailable
			return "service_unavailable"
		case 603: // Decline
			return "declined"
		default:
			if res.StatusCode >= 400 {
				return fmt.Sprintf("sip_%d", res.StatusCode)
			}
		}
	}
	if errors.Is(err, sipmod.ErrNotAcceptable) {
		return "not_acceptable"
	}

	return "invite_failed"
}

func (s *Server) listLegs(w http.ResponseWriter, r *http.Request) {
	legs := s.LegMgr.List()
	views := make([]LegView, len(legs))
	for i, l := range legs {
		views[i] = s.toLegView(l)
	}
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) getLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	l, ok := s.LegMgr.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "leg not found")
		return
	}
	writeJSON(w, http.StatusOK, s.toLegView(l))
}

func (s *Server) doAnswerLeg(id string, speechDetection *bool, codecName string, streams []AnswerLegStream, customData events.CustomData, filters []FilterSpec) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}
	if err := s.validateCustomData(customData); err != nil {
		return err
	}
	if err := s.applyFilters(l, filters); err != nil {
		return err
	}

	switch tl := l.(type) {
	case *leg.SIPLeg:
		if l.State() != leg.StateRinging && l.State() != leg.StateEarlyMedia {
			return newAPIError(http.StatusConflict, "leg is %s, expected ringing or early_media", l.State())
		}
		preferred := codec.CodecUnknown
		if codecName != "" {
			c, err := resolveOfferedCodec(tl, codecName)
			if err != nil {
				return err
			}
			preferred = c
		}
		if len(streams) > 0 {
			for i, st := range streams {
				if st.RoomID == "" {
					continue
				}
				if _, ok := s.RoomMgr.Get(st.RoomID); !ok {
					return newAPIError(http.StatusNotFound, "streams[%d]: room %q not found", i, st.RoomID)
				}
			}
			s.setStreamRoomsOverride(id, streams)
		}
		if speechDetection != nil {
			s.setSpeechOverride(id, speechDetection)
		}
		s.applyCustomData(id, customData)
		tl.SignalAnswer(preferred)
		return nil
	case *leg.WhatsAppLeg:
		if codecName != "" {
			return newAPIError(http.StatusBadRequest, "codec selection is not supported for WhatsApp legs")
		}
		if len(streams) > 0 {
			return newAPIError(http.StatusBadRequest, "multiple audio streams are not supported for WhatsApp legs")
		}
		s.applyCustomData(id, customData)
		if err := tl.RequestAnswer(); err != nil {
			return newAPIError(http.StatusConflict, "%s", err.Error())
		}
		return nil
	default:
		return newAPIError(http.StatusBadRequest, "only SIP and WhatsApp inbound legs can be answered")
	}
}

// buildOfferedCodecs emits a 1-based priority list matching the m= line
// preference order in the offer.
func buildOfferedCodecs(remote *sipmod.SDPMedia) []events.OfferedCodec {
	if remote == nil || len(remote.Codecs) == 0 {
		return nil
	}
	out := make([]events.OfferedCodec, 0, len(remote.Codecs))
	for i, c := range remote.Codecs {
		pt := c.PayloadType()
		if remote.CodecPTs != nil {
			if remotePT, ok := remote.CodecPTs[c]; ok {
				pt = remotePT
			}
		}
		rate := c.ClockRate()
		if remote.CodecRates != nil {
			if r, ok := remote.CodecRates[c]; ok {
				rate = r
			}
		}
		out = append(out, events.OfferedCodec{
			Name:        c.String(),
			PayloadType: pt,
			ClockRate:   rate,
			Priority:    i + 1,
		})
	}
	return out
}

// publishCommandFailed emits a leg.command_failed event for an async command
// that failed after the HTTP handler had already returned 202. command is a
// short verb identifying the action ("ring", "early_media", "hold", etc.).
func (s *Server) publishCommandFailed(l leg.Leg, command string, err error) {
	s.Log.Error("async leg command failed", "leg_id", l.ID(), "command", command, "error", err)
	s.Bus.Publish(events.LegCommandFailed, &events.LegCommandFailedData{
		LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
		Command:  command,
		Error:    err.Error(),
	})
}

// resolveOfferedCodec maps a codec name from a request body to a CodecType,
// rejecting unknown codecs, codecs not in the leg's remote offer, and codecs
// the engine isn't configured to support. The last check is needed so the
// caller learns about the mismatch instead of silently getting whichever
// codec NegotiateCodecPreferred falls back to.
func resolveOfferedCodec(l *leg.SIPLeg, name string) (codec.CodecType, error) {
	c := codec.CodecTypeFromName(name)
	if c == codec.CodecUnknown {
		return c, newAPIError(http.StatusBadRequest, "unknown codec %q", name)
	}
	inOffer := false
	for _, o := range l.RemoteOfferCodecs() {
		if o == c {
			inOffer = true
			break
		}
	}
	if !inOffer {
		return c, newAPIError(http.StatusBadRequest, "codec %q not in remote offer", name)
	}
	for _, s := range l.SupportedCodecs() {
		if s == c {
			return c, nil
		}
	}
	return c, newAPIError(http.StatusBadRequest, "codec %q not in engine's supported codecs", name)
}

func (s *Server) answerLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")

	var req AnswerLegRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
			return
		}
	}

	if err := s.doAnswerLeg(id, req.SpeechDetection, req.Codec, req.Streams, req.CustomData, req.Filters); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "answering"})
}

func (s *Server) doRingLeg(id string, customData events.CustomData) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}
	if err := s.validateCustomData(customData); err != nil {
		return err
	}
	sipLeg, ok := l.(*leg.SIPLeg)
	if !ok {
		return newAPIError(http.StatusBadRequest, "only SIP inbound legs can be rung")
	}
	if l.State() != leg.StateRinging {
		return newAPIError(http.StatusConflict, "leg is %s, not ringing", l.State())
	}
	s.applyCustomData(id, customData)
	go func() {
		if err := sipLeg.SendRinging(context.Background()); err != nil {
			s.publishCommandFailed(sipLeg, "ring", err)
		}
	}()
	return nil
}

func (s *Server) ringLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req RingLegRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
			return
		}
	}
	if err := s.doRingLeg(id, req.CustomData); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "ringing"})
}

func (s *Server) doEarlyMediaLeg(id, codecName string, customData events.CustomData) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}
	if err := s.validateCustomData(customData); err != nil {
		return err
	}
	sipLeg, ok := l.(*leg.SIPLeg)
	if !ok {
		return newAPIError(http.StatusBadRequest, "only SIP inbound legs support early media")
	}
	if l.State() != leg.StateRinging {
		return newAPIError(http.StatusConflict, "leg is %s, not ringing", l.State())
	}
	preferred := codec.CodecUnknown
	if codecName != "" {
		c, err := resolveOfferedCodec(sipLeg, codecName)
		if err != nil {
			return err
		}
		preferred = c
	}
	s.applyCustomData(id, customData)
	go func() {
		if err := sipLeg.EnableEarlyMedia(context.Background(), preferred); err != nil {
			s.publishCommandFailed(sipLeg, "early_media", err)
		}
	}()
	return nil
}

func (s *Server) earlyMediaLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req EarlyMediaLegRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
			return
		}
	}
	if err := s.doEarlyMediaLeg(id, req.Codec, req.CustomData); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "early_media"})
}

func (s *Server) doMuteLeg(id string) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}

	l.SetMuted(true)

	if roomID := l.RoomID(); roomID != "" {
		if rm, ok := s.RoomMgr.Get(roomID); ok {
			rm.Mixer().SetParticipantMuted(id, true)
		}
	}

	s.Bus.Publish(events.LegMuted, &events.LegMutedData{LegScope: events.LegScope{LegID: id, AppID: l.AppID()}})
	return nil
}

func (s *Server) muteLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.doMuteLeg(id); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "muted"})
}

func (s *Server) doUnmuteLeg(id string) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}

	l.SetMuted(false)

	if roomID := l.RoomID(); roomID != "" {
		if rm, ok := s.RoomMgr.Get(roomID); ok {
			rm.Mixer().SetParticipantMuted(id, false)
		}
	}

	s.Bus.Publish(events.LegUnmuted, &events.LegUnmutedData{LegScope: events.LegScope{LegID: id, AppID: l.AppID()}})
	return nil
}

func (s *Server) unmuteLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.doUnmuteLeg(id); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "unmuted"})
}

func (s *Server) doDeafLeg(id string) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}

	l.SetDeaf(true)

	if roomID := l.RoomID(); roomID != "" {
		if rm, ok := s.RoomMgr.Get(roomID); ok {
			rm.Mixer().SetParticipantDeaf(id, true)
		}
	}

	s.Bus.Publish(events.LegDeaf, &events.LegDeafData{LegScope: events.LegScope{LegID: id, AppID: l.AppID()}})
	return nil
}

func (s *Server) deafLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.doDeafLeg(id); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deaf"})
}

func (s *Server) doUndeafLeg(id string) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}

	l.SetDeaf(false)

	if roomID := l.RoomID(); roomID != "" {
		if rm, ok := s.RoomMgr.Get(roomID); ok {
			rm.Mixer().SetParticipantDeaf(id, false)
		}
	}

	s.Bus.Publish(events.LegUndeaf, &events.LegUndeafData{LegScope: events.LegScope{LegID: id, AppID: l.AppID()}})
	return nil
}

func (s *Server) undeafLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if err := s.doUndeafLeg(id); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "undeaf"})
}

// resolveHoldLeg validates that the leg exists and supports hold/unhold,
// returning the typed SIPLeg for async dispatch. Used by both hold and
// unhold handlers. Rejects legs that are not connected or already held —
// Hold/Unhold themselves are no-ops in those states, but the synchronous
// 409 keeps the API contract clear for callers.
func (s *Server) resolveHoldLeg(id string) (*leg.SIPLeg, error) {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return nil, newAPIError(http.StatusNotFound, "leg not found")
	}
	if _, ok := l.(*leg.WhatsAppLeg); ok {
		return nil, newAPIError(http.StatusConflict, "hold is not supported for WhatsApp legs (Meta disallows re-INVITE)")
	}
	sipLeg, ok := l.(*leg.SIPLeg)
	if !ok {
		return nil, newAPIError(http.StatusBadRequest, "only SIP legs support hold")
	}
	st := sipLeg.State()
	if st != leg.StateConnected && st != leg.StateHeld {
		return nil, newAPIError(http.StatusConflict, "leg is %s, expected connected or held", st)
	}
	return sipLeg, nil
}

func (s *Server) holdLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sipLeg, err := s.resolveHoldLeg(id)
	if err != nil {
		handleAPIError(w, err)
		return
	}
	sipLeg.SetHoldAsync(true, func(err error) { s.publishCommandFailed(sipLeg, "hold", err) })
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "holding"})
}

// setupHoldCallbacks wires hold/unhold event publishing on a SIPLeg.
func (s *Server) setupHoldCallbacks(l *leg.SIPLeg) {
	l.OnHold(func() {
		s.Bus.Publish(events.LegHold, &events.LegHoldData{
			LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
			LegType:  string(l.Type()),
		})
	})
	l.OnUnhold(func() {
		s.Bus.Publish(events.LegUnhold, &events.LegUnholdData{
			LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
			LegType:  string(l.Type()),
		})
	})
}

// setupLegEventForwarding wires DTMF, RTT, and RTP-timeout callbacks on a
// SIPLeg to publish bus events and (for DTMF/RTT) broadcast to peer legs.
func (s *Server) setupLegEventForwarding(l *leg.SIPLeg) {
	var dtmfSeq atomic.Uint64
	l.OnDTMF(func(digit rune) {
		seq := dtmfSeq.Add(1)
		s.Bus.Publish(events.DTMFReceived, &events.DTMFReceivedData{
			LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
			Digit:    string(digit),
			Seq:      seq,
		})
		s.broadcastDTMF(l.ID(), digit)
	})

	var rttSeq atomic.Uint64
	l.OnTextReceived(func(text string, lossMarker bool) {
		seq := rttSeq.Add(1)
		s.Bus.Publish(events.RTTReceived, &events.RTTReceivedData{
			LegScope:   events.LegScope{LegID: l.ID(), AppID: l.AppID()},
			Text:       text,
			Seq:        seq,
			LossMarker: lossMarker,
		})
		s.broadcastRTT(l.ID(), text)
	})

	l.OnRTPTimeout(func() {
		if l.State() != leg.StateHungUp {
			s.teardownLeg(l, "rtp_timeout")
		}
	})
}

// HandleReInvite processes a remote re-INVITE by finding the matching SIPLeg
// via Call-ID and delegating to its hold/unhold handler. Returns the SDP
// answer to include in the 200 OK response.
//
// A SIPREC re-INVITE may also carry an updated recording metadata document,
// with or without SDP. The SDP is applied first so any newly negotiated stream
// exists and carries its a=label before the metadata is joined to it.
func (s *Server) HandleReInvite(callID string, body *sipmod.MessageBody, timer *sipmod.SessionTimerParams) ([]byte, error) {
	sl := s.LegMgr.FindSIPByCallID(callID)
	if sl == nil {
		s.Log.Warn("re-INVITE: no matching leg", "call_id", callID)
		return nil, nil
	}

	var answer []byte
	if offer, ok := body.SDP(); ok {
		var direction string
		var err error
		if answer, direction, err = sl.ApplyRemoteOffer(offer); err != nil {
			return nil, err
		}
		sl.HandleRemoteHold(direction)
	}
	// Only an accepted request refreshes the session (RFC 4028 §10). A
	// refused offer gets a 488 with no Session-Expires, so nothing changed.
	sl.ResetSessionTimer(timer)
	s.applySIPRECMetadata(sl, body)
	return answer, nil
}

// HandleUpdate processes a remote in-dialog UPDATE (RFC 3311). For session-
// timer refresh (no SDP), it only resets the session timer. When an SDP
// offer is included, it reuses the re-INVITE path to renegotiate media and
// returns the SDP answer for the 200 OK response.
func (s *Server) HandleUpdate(callID string, body *sipmod.MessageBody, hasSDP bool, timer *sipmod.SessionTimerParams) ([]byte, error) {
	sl := s.LegMgr.FindSIPByCallID(callID)
	if sl == nil {
		s.Log.Warn("UPDATE: no matching leg", "call_id", callID)
		return nil, nil
	}

	var answer []byte
	if hasSDP {
		if offer, ok := body.SDP(); ok {
			var direction string
			var err error
			if answer, direction, err = sl.ApplyRemoteOffer(offer); err != nil {
				return nil, err
			}
			sl.HandleRemoteHold(direction)
		}
	}
	sl.ResetSessionTimer(timer)
	s.applySIPRECMetadata(sl, body)
	return answer, nil
}

func (s *Server) unholdLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	sipLeg, err := s.resolveHoldLeg(id)
	if err != nil {
		handleAPIError(w, err)
		return
	}
	sipLeg.SetHoldAsync(false, func(err error) { s.publishCommandFailed(sipLeg, "unhold", err) })
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "unholding"})
}

// cleanupLeg tears down the leg. Order matters: room removal first so the
// mixer stops pushing frames before Hangup closes the socket.
// Caller MUST publish LegDisconnected before any webhook is cleared.
func (s *Server) cleanupLeg(l leg.Leg) {
	// Secondary streams may be mixed into rooms other than the leg's own, so
	// they have to be detached explicitly — removing the leg from its room only
	// reaches the streams parked there.
	s.detachLegStreams(l)

	if roomID := l.RoomID(); roomID != "" {
		// A failed removal is logged and swallowed: the rest of the teardown
		// still has to run, so this never returns an error to abort on.
		_ = s.roomScopedLegRemoval(roomID, l.ID(), func() error {
			if err := s.RoomMgr.RemoveLeg(roomID, l.ID()); err != nil {
				s.Log.Debug("remove leg from room on cleanup", "leg_id", l.ID(), "room_id", roomID, "error", err)
			}
			return nil
		})
	}

	if err := l.Hangup(context.Background()); err != nil {
		s.Log.Debug("cleanupLeg hangup", "leg_id", l.ID(), "error", err)
	}

	s.stopSpeakingDetector(l.ID())
	s.cleanupLegAgent(l.ID(), true)
	s.stopLegRecording(l.ID(), l)
	s.cleanupSIPRECSession(l)
	s.cleanupSIPRECSRC(l)
	s.pendingRooms.clear(l.ID())
	s.LegMgr.Remove(l.ID())
}

// registeredAppID returns the app owning the registration bound to the
// INVITE's source socket, narrowed by the From AOR when a device registers
// several AORs claimed by different apps. "" when unclaimed or ambiguous.
func (s *Server) registeredAppID(source string, from *sip.FromHeader) string {
	reg := s.SIPEngine.Registrar()
	if reg == nil {
		return ""
	}
	bindings := reg.LookupBySocket(source)
	if app, ok := sharedAppID(bindings); ok {
		return app
	}
	if from == nil {
		return ""
	}
	fromAOR := sipmod.CanonicalizeAOR(from.Address)
	var matched []sipmod.Binding
	for _, b := range bindings {
		if b.AOR == fromAOR {
			matched = append(matched, b)
		}
	}
	app, _ := sharedAppID(matched)
	return app
}

// sharedAppID reports the single app_id every binding carries; ok is false
// when bindings is empty or they disagree.
func sharedAppID(bindings []sipmod.Binding) (string, bool) {
	if len(bindings) == 0 {
		return "", false
	}
	app := bindings[0].AppID
	for _, b := range bindings[1:] {
		if b.AppID != app {
			return "", false
		}
	}
	return app, true
}

// applyLegWebhook routes this leg's events to the per-leg webhook named by the
// INVITE's X-Webhook-URL header, falling back to the configured default.
func (s *Server) applyLegWebhook(l leg.Leg, call *sipmod.InboundCall) {
	webhookURL := ""
	if h := call.Request.GetHeader("X-Webhook-URL"); h != nil {
		webhookURL = h.Value()
	}
	if webhookURL == "" {
		webhookURL = s.Config.WebhookURL
	}
	webhookSecret := ""
	if h := call.Request.GetHeader("X-Webhook-Secret"); h != nil {
		webhookSecret = h.Value()
	}
	if webhookSecret == "" {
		webhookSecret = s.Config.WebhookSecret
	}
	if webhookURL != "" {
		s.Webhooks.SetLegWebhook(l.ID(), webhookURL, webhookSecret)
	}
}

// detachLegStreams removes every secondary audio stream of l from whichever
// room it was attached to.
func (s *Server) detachLegStreams(l leg.Leg) {
	sl, ok := l.(*leg.SIPLeg)
	if !ok {
		return
	}
	for streamID, roomID := range sl.StreamRooms() {
		rm, ok := s.RoomMgr.Get(roomID)
		if !ok {
			continue
		}
		rm.RemoveLegStream(room.StreamParticipantID(l.ID(), streamID))
	}
}

// watchLegDialogEnd blocks until a connected leg ends, then tears it down and
// publishes leg.disconnected — unless it was already torn down locally. It
// returns when the dialog ends (the remote BYE), when maxDuration elapses
// (skipped when <= 0), or when the leg's own context is cancelled.
//
// The leg context is in the select because a local teardown — an API hangup, a
// room delete, an RTP timeout — hangs the leg up and cancels its context, but
// our BYE to a vanished peer may never get the 200 that ends the sipgo dialog,
// so waiting on the dialog alone would block for the process lifetime. Every
// path that cancels a leg's context sets StateHungUp first, so the state guard
// below can only suppress the disconnect that teardown already published; it
// never publishes a spurious one.
func (s *Server) watchLegDialogEnd(l leg.Leg, dialogCtx context.Context, maxDuration time.Duration) {
	// A nil channel blocks forever, which is what "no cap" means here.
	var maxC <-chan time.Time
	if maxDuration > 0 {
		maxTimer := time.NewTimer(maxDuration)
		defer maxTimer.Stop()
		maxC = maxTimer.C
	}

	reason := "remote_bye"
	select {
	case <-dialogCtx.Done():
	case <-l.Context().Done():
	case <-maxC:
		reason = "max_duration"
		s.Log.Info("max duration reached", "leg_id", l.ID(), "max_duration", maxDuration)
	}

	if l.State() != leg.StateHungUp {
		s.teardownLeg(l, reason)
	}
}

// awaitInboundAnswer blocks until an unanswered inbound leg is answered and
// reports true. Otherwise the INVITE is dropped without a final response, the
// leg is torn down, and it reports false.
func (s *Server) awaitInboundAnswer(l leg.Leg, call *sipmod.InboundCall, answerCh <-chan struct{}) bool {
	var timeoutC <-chan time.Time
	if d := time.Duration(s.Config.SIPInboundRingTimeoutSeconds) * time.Second; d > 0 {
		timer := time.NewTimer(d)
		defer timer.Stop()
		timeoutC = timer.C
	}

	reason := "caller_cancel"
	select {
	case <-answerCh:
		return true
	case <-call.Dialog.Context().Done():
	case <-l.Context().Done():
	case <-timeoutC:
		// An API teardown already under way owns the final response.
		if l.State() == leg.StateHungUp {
			return false
		}
		reason = "ring_timeout"
		s.Log.Info("inbound ring timeout", "leg_id", l.ID(), "timeout_seconds", s.Config.SIPInboundRingTimeoutSeconds)
	}

	call.Drop()
	// API path already published; ClaimDisconnect would no-op anyway.
	if l.State() != leg.StateHungUp {
		s.teardownLeg(l, reason)
	}
	return false
}

// rejectionMapping maps a user-supplied disconnect reason to a SIP final
// status code + reason phrase, used when the leg is rejected before answer.
// Unknown reasons return ok=false; the handler then returns 400.
func rejectionMapping(reason string) (code int, phrase string, ok bool) {
	switch reason {
	case "busy":
		return 486, "Busy Here", true
	case "declined", "rejected":
		return 603, "Decline", true
	case "unavailable":
		return 480, "Temporarily Unavailable", true
	case "not_found":
		return 404, "Not Found", true
	case "forbidden":
		return 403, "Forbidden", true
	case "server_error":
		return 500, "Server Internal Error", true
	}
	return 0, "", false
}

func (s *Server) doDeleteLeg(id string, reason string) error {
	// Validate reason early so a malformed request never claims the leg.
	var (
		rejectCode   int
		rejectPhrase string
		canReject    bool
	)
	if reason != "" {
		c, p, mapped := rejectionMapping(reason)
		if !mapped {
			// Only fail-fast on unknown reason if we still have a SIP inbound
			// leg in a rejectable state — otherwise the reason would be
			// ignored anyway, and we want to keep DELETE permissive.
			if l, ok := s.LegMgr.Get(id); ok {
				if sl, isSIP := l.(*leg.SIPLeg); isSIP {
					st := sl.State()
					if st == leg.StateRinging || st == leg.StateEarlyMedia {
						return newAPIError(http.StatusBadRequest, "unknown reason %q", reason)
					}
				}
			}
		} else {
			rejectCode, rejectPhrase, canReject = c, p, true
		}
	}

	// Atomically claim the leg. If another DELETE (or any termination path)
	// already removed it, return 404 — there is no leg left to operate on,
	// and we must not spawn a second BYE/Reject.
	l, ok := s.LegMgr.Remove(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}

	// Reject path: only honored for unanswered SIP inbound legs.
	if canReject {
		if sl, isSIP := l.(*leg.SIPLeg); isSIP {
			st := sl.State()
			if st == leg.StateRinging || st == leg.StateEarlyMedia {
				sl.SetDisconnectReason(reason)
				s.teardowns.add()
				go func() {
					defer s.teardowns.done()
					if err := sl.Reject(context.Background(), rejectCode, rejectPhrase); err != nil {
						s.Log.Warn("reject error", "leg_id", sl.ID(), "error", err)
					}
					s.teardownLeg(sl, reason)
				}()
				return nil
			}
		}
	}

	s.teardowns.add()
	go func() {
		defer s.teardowns.done()
		if err := l.Hangup(context.Background()); err != nil {
			s.Log.Warn("hangup error", "leg_id", l.ID(), "error", err)
		}
		s.teardownLeg(l, "api_hangup")
	}()
	return nil
}

func (s *Server) deleteLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req DeleteLegRequest
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid request body: %v", err))
			return
		}
	}
	if err := s.doDeleteLeg(id, req.Reason); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "hanging_up"})
}

func (s *Server) createLeg(w http.ResponseWriter, r *http.Request) {
	var req CreateLegRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := s.validateCustomData(req.CustomData); err != nil {
		handleAPIError(w, err)
		return
	}
	if err := s.admitNew(); err != nil {
		handleAPIError(w, err)
		return
	}

	switch req.Type {
	case "sip":
		s.createSIPOutboundLeg(w, r, req)
	case "whatsapp":
		s.createWhatsAppOutboundLeg(w, r, req)
	case "websocket":
		s.createWebSocketOutboundLeg(w, r, req)
	case "livekit_room":
		s.createLiveKitRoomLeg(w, r, req)
	default:
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported leg type: %s", req.Type))
	}
}

func (s *Server) createSIPOutboundLeg(w http.ResponseWriter, r *http.Request, req CreateLegRequest) {
	view, err := s.doCreateSIPOutboundLeg(req)
	if err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, view)
}

// splitFromIdentity splits a POST /v1/legs `from` value into the user and host
// parts of the outbound From URI.
//
// A full SIP URI ("sip:alice@pbx.example.com") yields both parts. Anything else
// ("alice", "+15551234567", "tel:+15551234567") yields the raw value as the
// user with an empty host, leaving the host to the matched trunk's AOR realm or
// the engine's public host.
//
// The accept condition matches the full-URI branch of the trunk lookup below,
// so the two can never disagree about what counts as a full URI. The lookup's
// user-only fallback deliberately does NOT reuse the split user: a `from` that
// names a host matching no trunk AOR is a caller asking for a different
// identity, and must not silently borrow a trunk's credentials on a user-part
// collision.
//
// Port and URI params are discarded on purpose: a From URI should carry
// neither. The host is lowercased to match CanonicalizeAOR, so the wire form
// does not vary with the caller's spelling.
func splitFromIdentity(from string) (user, host string) {
	if from == "" {
		return "", ""
	}
	u := sip.Uri{}
	if err := sip.ParseUri(from, &u); err == nil && u.User != "" && u.Host != "" {
		return u.User, strings.ToLower(u.Host)
	}
	return from, ""
}

// applyFromIdentity resolves the identity and upstream of an outbound INVITE.
// The trunk is t when the caller named one, else the trunk whose AOR matches
// `from` (as a full URI or just a user-part). A trunk attaches its digest
// credentials, routes the INVITE at its upstream, and places the From /
// P-Asserted-Identity in its realm. Credentials already on opts
// (caller-supplied auth) win.
//
// Returns the trunk ID, or "" when no trunk applies.
//
// Shared by POST /v1/legs and the REFER originate path so a transferred call
// claims the same identity — and reaches the same upstream — as one the app
// dialled itself.
//
// Also applies SIP_OUTBOUND_PROXY when nothing more specific chose a next hop.
func (s *Server) applyFromIdentity(t sipmod.Trunk, from string, recipient sip.Uri, opts *sipmod.InviteOptions) string {
	if t == nil {
		t = s.trunkForFrom(from)
	} else if from == "" {
		// An upstream that authenticated an identity rejects any other From.
		from = t.AOR()
	}
	opts.FromUser, opts.FromHost = splitFromIdentity(from)

	trunkID := ""
	if t != nil {
		route := t.OutboundRoute(recipient)
		if opts.AuthUsername == "" && opts.AuthPassword == "" {
			opts.AuthUsername, opts.AuthPassword = route.AuthUsername, route.AuthPassword
		}
		opts.RouteURI = route.RouteURI
		// The trunk already carries its own proxy or the global default,
		// resolved at create time.
		if route.ProxyURI != nil {
			opts.ProxyURI = route.ProxyURI
		}
		if opts.FromHost == "" {
			opts.FromHost = route.FromHost
		}
		opts.SRTPMode = t.SRTPMode()
		trunkID = t.ID()
	}

	// The global default must not displace a trunk's own route: setting the
	// env var would otherwise silently redirect calls on every already-working
	// trunk.
	if t == nil && opts.ProxyURI == nil && s.Config.SIPOutboundProxy != "" {
		u, err := sipmod.ParseProxyURI(s.Config.SIPOutboundProxy)
		if err != nil {
			s.Log.Warn("SIP_OUTBOUND_PROXY is invalid; ignoring", "error", err)
		} else {
			opts.ProxyURI = &u
		}
	}
	return trunkID
}

// trunkForFrom returns the trunk whose AOR matches `from`, or nil.
func (s *Server) trunkForFrom(from string) sipmod.Trunk {
	if from == "" {
		return nil
	}
	fromURI := sip.Uri{}
	if err := sip.ParseUri(from, &fromURI); err == nil && fromURI.User != "" && fromURI.Host != "" {
		if t := s.SIPEngine.Trunks().LookupByFromAOR(sipmod.CanonicalizeAOR(fromURI)); t != nil {
			return t
		}
	}
	// User-only fallback (POST /v1/legs with `from: "alice"`).
	return s.SIPEngine.Trunks().LookupByAORUser(from)
}

// outboundSRTP resolves whether an outbound SIP leg offers SDES-SRTP: the
// request's own srtp field when set, else the policy of the trunk the call
// goes through, else SIP_SRTP.
func (s *Server) outboundSRTP(req CreateLegRequest, trunk sipmod.Trunk) (bool, error) {
	var override sipmod.SRTPMode
	source := "SIP_SRTP"
	if trunk != nil && trunk.SRTPMode() != "" {
		override, source = trunk.SRTPMode(), "trunk "+trunk.ID()+" srtp"
	}
	mode := s.SIPEngine.EffectiveSRTPMode(override)
	use := mode == sipmod.SRTPRequired
	if req.SRTP != nil {
		switch {
		case *req.SRTP && mode == sipmod.SRTPDisabled:
			return false, newAPIError(http.StatusBadRequest, "srtp is disabled for this call (%s=disabled)", source)
		case !*req.SRTP && mode == sipmod.SRTPRequired:
			return false, newAPIError(http.StatusBadRequest, "srtp cannot be turned off: %s=required", source)
		}
		use = *req.SRTP
	}
	return use, nil
}

// inboundTrunk returns the trunk an inbound INVITE's source address claims it
// for, and whether that trunk is the only candidate.
func (s *Server) inboundTrunk(call *sipmod.InboundCall) (sipmod.Trunk, bool) {
	sourceAddr := call.Request.Source()
	if sourceAddr == "" {
		return nil, false
	}
	host, portStr, err := net.SplitHostPort(sourceAddr)
	if err != nil {
		return nil, false
	}
	port, _ := strconv.Atoi(portStr)
	var to sip.Uri
	if h := call.Request.To(); h != nil {
		to = h.Address
	}
	return s.SIPEngine.Trunks().LookupInbound(host, port, call.Request.Recipient.User, to)
}

// doCreateSIPOutboundLeg performs the synchronous validation + leg setup for an
// outbound SIP originate and kicks off the async INVITE, returning the leg view.
// Shared by the REST handler and the VSI create_leg dispatch.
func (s *Server) doCreateSIPOutboundLeg(req CreateLegRequest) (LegView, error) {
	target := req.To
	if target == "" {
		target = req.URI
	}
	recipient := sip.Uri{}
	if err := sip.ParseUri(target, &recipient); err != nil {
		return LegView{}, newAPIError(http.StatusBadRequest, "invalid SIP URI: %v", err)
	}

	var legProxy *sip.Uri
	if req.OutboundProxy != "" {
		u, err := sipmod.ParseProxyURI(req.OutboundProxy)
		if err != nil {
			return LegView{}, newAPIError(http.StatusBadRequest, "invalid outbound_proxy: %v", err)
		}
		legProxy = &u
	}

	var trunk sipmod.Trunk
	if req.TrunkID != "" {
		if trunk = s.SIPEngine.Trunks().Get(req.TrunkID); trunk == nil {
			return LegView{}, newAPIError(http.StatusNotFound, "trunk not found")
		}
	}

	// Reject a malformed multi-stream offer up front: letting it through would
	// surface as a failed INVITE, which reads like a network problem.
	if len(req.Streams) > 0 {
		for i, st := range req.Streams {
			switch st.Direction {
			case "", sipmod.DirSendRecv, sipmod.DirSendOnly, sipmod.DirRecvOnly, sipmod.DirInactive:
			default:
				return LegView{}, newAPIError(http.StatusBadRequest, "streams[%d]: invalid direction %q", i, st.Direction)
			}
			if st.RoomID != "" {
				if _, ok := s.RoomMgr.Get(st.RoomID); !ok {
					return LegView{}, newAPIError(http.StatusNotFound, "streams[%d]: room %q not found", i, st.RoomID)
				}
			}
		}
	}

	srtpTrunk := trunk
	if srtpTrunk == nil {
		srtpTrunk = s.trunkForFrom(req.From)
	}
	useSRTP, err := s.outboundSRTP(req, srtpTrunk)
	if err != nil {
		return LegView{}, err
	}

	// Parse codec overrides from request.
	var codecs []codec.CodecType
	for _, name := range req.Codecs {
		ct := codec.CodecTypeFromName(name)
		if ct == codec.CodecUnknown {
			return LegView{}, newAPIError(http.StatusBadRequest, "unknown codec: %s", name)
		}
		codecs = append(codecs, ct)
	}

	// Ensure room exists if room_id is specified; create it if it doesn't.
	if req.RoomID != "" {
		if _, ok := s.RoomMgr.Get(req.RoomID); !ok {
			if _, err := s.RoomMgr.Create(req.RoomID, req.AppID, s.Config.DefaultSampleRate); err != nil {
				return LegView{}, newAPIError(http.StatusInternalServerError, "create room: %v", err)
			}
		}
	}

	l := leg.NewSIPOutboundPendingLeg(s.SIPEngine, codecs, s.Log)

	if err := s.applyFilters(l, req.Filters); err != nil {
		return LegView{}, err
	}

	// Apply server-default jitter buffer. No per-request override: jitter
	// buffer tuning is operator-driven via the SIP_JITTER_BUFFER_MS env var.
	l.SetJitterBuffer(s.Config.SIPJitterBufferMs, s.Config.SIPJitterBufferMaxMs)

	if req.AcceptDTMF != nil {
		l.SetAcceptDTMF(*req.AcceptDTMF)
	}
	if req.AppID != "" {
		l.SetAppID(req.AppID)
	}

	s.setupLegEventForwarding(l)
	s.setupHoldCallbacks(l)

	// addToRoom adds the leg to the requested room at most once (on early
	// media or on connect, whichever comes first). It reports false when the
	// room was deleted meanwhile and the leg has been hung up as a result.
	var roomJoinOnce sync.Once
	roomJoined := true
	addToRoom := func() bool {
		if req.RoomID == "" {
			return true
		}
		roomJoinOnce.Do(func() {
			roomJoined = s.joinPendingRoom(l, req.RoomID)
		})
		return roomJoined
	}

	// Prepare AMD if requested.
	var startAMD func()
	if req.AMD != nil {
		var err error
		startAMD, err = s.prepareAMD(l, req.AMD)
		if err != nil {
			return LegView{}, newAPIError(http.StatusBadRequest, "%s", err.Error())
		}
	} else {
		startAMD = func() {}
	}

	// Build invite options.
	inviteOpts := sipmod.InviteOptions{Codecs: codecs, CallID: l.CallID()}
	if req.Auth != nil {
		inviteOpts.AuthUsername = req.Auth.Username
		inviteOpts.AuthPassword = req.Auth.Password
	}
	if req.RTT {
		inviteOpts.RTTEnabled = true
	}
	inviteOpts.SRTP = useSRTP
	trunkIDForLeg := s.applyFromIdentity(trunk, req.From, recipient, &inviteOpts)
	if req.SRTP != nil {
		// An explicit srtp holds for the whole call, as the first answer is held to it.
		inviteOpts.SRTPMode = sipmod.SRTPDisabled
		if *req.SRTP {
			inviteOpts.SRTPMode = sipmod.SRTPRequired
		}
	}
	if legProxy != nil {
		inviteOpts.ProxyURI = legProxy
	}
	l.SetOriginatingIdentity(inviteOpts.FromUser, inviteOpts.FromHost)
	l.SetTrunkID(trunkIDForLeg)
	l.SetSRTPMode(inviteOpts.SRTPMode)

	// AOR auto-resolve: if the recipient URI matches a known registration,
	// route the INVITE to the bound socket(s) instead of letting sipgo
	// resolve the URI's host:port. Multi-contact AORs parallel-fork.
	if reg := s.SIPEngine.Registrar(); reg != nil {
		aor := sipmod.CanonicalizeAOR(recipient)
		if bindings := reg.LookupAll(aor); len(bindings) > 0 {
			targets := make([]sipmod.ForkTarget, 0, len(bindings))
			for _, b := range bindings {
				targets = append(targets, sipmod.ForkTarget{
					Socket:    b.Socket,
					Transport: b.Transport,
				})
			}
			inviteOpts.ForkTargets = targets
			s.Log.Info("AOR resolved", "aor", aor, "bindings", len(bindings))
			if inviteOpts.ProxyURI != nil {
				s.Log.Warn("outbound_proxy ignored: recipient is an AOR registered here",
					"leg_id", l.ID(), "aor", aor)
			}
		}
	}
	inviteOpts.OnEarlyMedia = func(remoteSDP *sipmod.SDPMedia, rtpSess *sipmod.RTPSession) {
		if err := l.SetupEarlyMediaOutbound(remoteSDP, rtpSess); err != nil {
			s.Log.Warn("outbound early media failed", "leg_id", l.ID(), "error", err)
			return
		}
		s.Bus.Publish(events.LegEarlyMedia, &events.LegEarlyMediaData{
			LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
			LegType:  string(l.Type()),
		})
		// NOTE: AMD is NOT started here — early media carries ringback
		// tones whose cadence (e.g. 2s on / 4s off) mimics a short human
		// greeting and would cause false "human" classifications. AMD
		// starts only after the call is answered (200 OK).
		addToRoom()
	}
	if len(req.Streams) > 0 {
		// The engine's first entry is the call's primary audio; the request
		// lists only the extras, so prepend an unadorned primary section.
		inviteOpts.Streams = make([]sipmod.OfferStream, 0, len(req.Streams)+1)
		inviteOpts.Streams = append(inviteOpts.Streams, sipmod.OfferStream{})
		for _, st := range req.Streams {
			inviteOpts.Streams = append(inviteOpts.Streams, sipmod.OfferStream{
				Direction: st.Direction,
				Lang:      st.Lang,
				Content:   st.Content,
				Label:     st.Label,
			})
		}
	}
	if req.Privacy != "" {
		inviteOpts.Headers = append(inviteOpts.Headers, sip.NewHeader("Privacy", req.Privacy))
	}
	for k, v := range req.Headers {
		inviteOpts.Headers = append(inviteOpts.Headers, sip.NewHeader(k, v))
	}

	s.LegMgr.Add(l)
	if req.RoomID != "" {
		s.pendingRooms.set(l.ID(), req.RoomID)
	}
	if req.WebhookURL != "" {
		s.Webhooks.SetLegWebhook(l.ID(), req.WebhookURL, req.WebhookSecret)
	}
	s.applyCustomData(l.ID(), req.CustomData)
	s.Bus.Publish(events.LegRinging, &events.LegRingingData{
		LegScope:   events.LegScope{LegID: l.ID(), AppID: l.AppID()},
		LegType:    string(l.Type()),
		URI:        target,
		From:       req.From,
		SIPHeaders: req.Headers,
		TrunkID:    trunkIDForLeg,
		SIPCallID:  l.CallID(),
	})

	go func() {
		// Derive invite context from the leg's context so that
		// Hangup (via DELETE) cancels the INVITE and sends CANCEL.
		ctx := l.Context()
		ringTimeout := s.ringTimeout(req)
		if ringTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, ringTimeout)
			defer cancel()
		}

		call, err := s.SIPEngine.Invite(ctx, recipient, inviteOpts)
		if err != nil {
			s.Log.Info("outbound invite failed", "leg_id", l.ID(), "error", err)
			if l.State() != leg.StateHungUp { // not already deleted via API
				reason := inviteFailureReason(err, ringTimeout > 0, ctx)
				s.teardownLeg(l, reason)
			}
			return
		}

		if err := l.ConnectOutbound(call); err != nil {
			s.Log.Error("connect outbound failed", "leg_id", l.ID(), "error", err)
			call.RTPSess.Close()
			s.SIPEngine.Bye(context.Background(), call.Dialog)
			s.teardownLeg(l, "connect_failed")
			return
		}

		// Wire session timer expiry to hangup + event.
		l.OnSessionExpired(func() {
			if l.State() != leg.StateHungUp {
				s.teardownLeg(l, "session_expired")
			}
		})

		s.Bus.Publish(events.LegConnected, &events.LegConnectedData{
			LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
			LegType:  string(l.Type()),
		})
		// Join first: AMD and voice activity detection both want the leg's
		// filtered audio, and once the chain exists they can share it rather
		// than each running a denoise pass of their own.
		if !addToRoom() {
			return
		}
		s.maybeStartSpeakingDetector(l, req.SpeechDetection)
		startAMD()
		s.attachOfferedStreamRooms(l, req.Streams)

		// Monitor for remote hangup or max duration.
		s.watchLegDialogEnd(l, call.Dialog.Context(), time.Duration(req.MaxDuration)*time.Second)
	}()

	return s.toLegView(l), nil
}

// HandleInboundCall is called from the SIP engine for inbound INVITE requests.
func (s *Server) HandleInboundCall(call *sipmod.InboundCall) {
	// WhatsApp INVITEs: meta.vc From host plus still-encrypted DTLS-SRTP
	// media. A fronting proxy that terminates ICE+DTLS into plain RTP
	// keeps the Meta From but takes the classic SIP path below.
	if sipmod.IsWhatsAppInvite(call) {
		s.handleWhatsAppInbound(call)
		return
	}
	if sipmod.IsMetaFromHost(call) {
		s.Log.Info("meta From host without DTLS media; taking the classic SIP path",
			"from", call.From, "to", call.To)
	}
	// A trunk claiming the call by its source brings its own SRTP policy.
	inTrunk, uniqueTrunk := s.inboundTrunk(call)
	var srtpOverride sipmod.SRTPMode
	if inTrunk != nil {
		srtpOverride = inTrunk.SRTPMode()
	}
	srtpMode := s.SIPEngine.EffectiveSRTPMode(srtpOverride)

	// No audio section on a transport the SRTP policy allows (plain RTP under
	// required, SRTP under disabled, DTLS-SRTP, SDES with no usable suite):
	// answering would only yield silent audio.
	if !call.RemoteSDP.AudioTransportAcceptable(srtpMode) {
		s.Log.Warn("rejecting INVITE: no audio section has an acceptable media transport",
			"from", call.From, "to", call.To, "srtp_mode", srtpMode)
		if err := s.SIPEngine.DialogRespond(call.Dialog, sip.StatusNotAcceptableHere, "Unsupported Media Transport", nil, s.SIPEngine.ServerHeader()); err != nil {
			s.Log.Error("failed to send 488 Not Acceptable Here", "error", err)
		}
		return
	}

	// A SIPREC recording session (RFC 7866) is not a call: it is answered
	// receive-only and its m= sections carry other parties' audio. An INVITE
	// the recording path declines to claim carries on as an ordinary call.
	if s.ClaimSIPREC(call, srtpOverride) {
		return
	}

	// Inbound digest auth: a credentialed re-INVITE (the retry after a prior
	// 401 challenge) is verified here before the call is surfaced. An invalid
	// response is rejected with 403; a valid one is surfaced as authenticated.
	var authenticated bool
	var authUsername string
	if call.Request.GetHeader("Authorization") != nil {
		switch res, user, _ := s.SIPEngine.VerifyInboundAuth(call.Request, "INVITE"); res {
		case sipmod.AuthValid:
			authenticated = true
			authUsername = user
		case sipmod.AuthInvalid:
			if err := s.SIPEngine.DialogRespond(call.Dialog, sip.StatusForbidden, "Forbidden", nil, s.SIPEngine.ServerHeader()); err != nil {
				s.Log.Error("failed to send 403 Forbidden", "error", err)
			}
			return
		}
		// AuthNone (no live challenge matched): surface as unauthenticated so
		// the client can issue a fresh challenge.
	}

	// 100 Trying is always sent so the UAC can stop INVITE retransmissions.
	if err := s.SIPEngine.DialogRespond(call.Dialog, sip.StatusTrying, "Trying", nil, s.SIPEngine.ServerHeader()); err != nil {
		s.Log.Error("failed to send 100 Trying", "error", err)
		return
	}
	// 180 Ringing is opt-in via SIP_AUTO_RINGING; otherwise the API caller
	// drives ringing explicitly via POST /v1/legs/{id}/ring (or skips straight
	// to /early-media or /answer).
	if s.Config.SIPAutoRinging {
		if err := s.SIPEngine.DialogRespond(call.Dialog, sip.StatusRinging, "Ringing", nil, s.SIPEngine.ServerHeader()); err != nil {
			s.Log.Error("failed to send 180 Ringing", "error", err)
			return
		}
	}

	// Tag the call with a trunk_id when the INVITE's source matches a known
	// trunk's upstream.
	var trunkID, ownerAppID string
	sourceAddr := call.Request.Source()
	if inTrunk != nil {
		trunkID = inTrunk.ID()
		if uniqueTrunk {
			ownerAppID = inTrunk.AppID()
		}
	}
	if trunkID == "" {
		ownerAppID = s.registeredAppID(sourceAddr, call.Request.From())
	}

	l := leg.NewSIPInboundLeg(call, s.SIPEngine, s.Log)
	// A trunk's or registration's app_id overrides X-App-ID, which the peer controls.
	if ownerAppID != "" {
		l.SetAppID(ownerAppID)
	} else if appID, ok := sipmod.LookupHeader(l.SIPHeaders(), "X-App-ID"); ok {
		l.SetAppID(appID)
	}
	l.SetTrunkID(trunkID)
	l.SetSRTPMode(srtpOverride)
	s.LegMgr.Add(l)

	// Apply server-default jitter buffer to inbound legs. No per-call
	// override for inbound: inbound tuning is operator-driven via the
	// SIP_JITTER_BUFFER_MS env var.
	l.SetJitterBuffer(s.Config.SIPJitterBufferMs, s.Config.SIPJitterBufferMaxMs)

	s.applyLegWebhook(l, call)

	s.Bus.Publish(events.LegRinging, &events.LegRingingData{
		LegScope:      events.LegScope{LegID: l.ID(), AppID: l.AppID()},
		LegType:       string(l.Type()),
		From:          call.From,
		To:            call.To,
		SIPHeaders:    l.SIPHeaders(),
		OfferedCodecs: buildOfferedCodecs(call.RemoteSDP),
		TrunkID:       trunkID,
		SourceAddress: sourceAddr,
		Authenticated: authenticated,
		AuthUsername:  authUsername,
		SIPCallID:     l.CallID(),
	})

	if !s.awaitInboundAnswer(l, call, l.AnswerCh()) {
		return
	}

	if err := l.Answer(context.Background()); err != nil {
		s.Log.Error("answer failed", "leg_id", l.ID(), "error", err)
		s.LegMgr.Remove(l.ID())
		s.Webhooks.ClearLegWebhook(l.ID())
		s.Bus.CustomData.ClearLeg(l.ID())
		return
	}

	s.setupLegEventForwarding(l)
	s.setupHoldCallbacks(l)

	// Wire session timer expiry to hangup + event.
	l.OnSessionExpired(func() {
		if l.State() != leg.StateHungUp {
			s.teardownLeg(l, "session_expired")
		}
	})

	s.Bus.Publish(events.LegConnected, &events.LegConnectedData{
		LegScope: events.LegScope{LegID: l.ID(), AppID: l.AppID()},
		LegType:  string(l.Type()),
	})
	s.maybeStartSpeakingDetector(l, s.takeSpeechOverride(l.ID()))
	s.attachAnsweredStreamRooms(l, s.takeStreamRoomsOverride(l.ID()))

	// Block until call ends (BYE received or context cancelled)
	s.watchLegDialogEnd(l, call.Dialog.Context(), 0)
}

// amdLeg is the slice of a leg the AMD driver needs: identity to scope its
// events, and tap teardown once the analysis finishes.
type amdLeg interface {
	ID() string
	AppID() string
	ClearAMDTapIf(w io.Writer) bool
	OwnsAMDTap(w io.Writer) bool
}

// amdDriver drives an AMD analyzer in push mode. Its Write is installed as the
// leg's AMD tap, so frames are classified inline on the leg's readLoop — the
// goroutine that already stops on teardown — and no AMD goroutine ever parks on
// a read. A single watch goroutine bounds the analysis in wall-clock time.
//
// The analyzer's push surface is single-threaded by design, so mu serializes
// every Feed/FeedBeep/OnDeadline call between the readLoop and watch. mu is
// held only across those analyzer calls: publishing and clearing the tap reach
// into other subsystems with their own locks, and are done after it is
// released.
type amdDriver struct {
	s        *Server
	l        amdLeg
	analyzer *amd.Analyzer

	// tap is the writer this driver installed on the leg. It is written before
	// the tap is published to the leg and never mutated after, so the
	// SetAMDTap/go-watch statements that follow supply the happens-before.
	//
	// It is nil when the leg is in a room: the driver observes the room's
	// filter chain instead, and detachObserver removes it.
	tap            io.Writer
	detachObserver func() // guarded by mu

	mu      sync.Mutex
	beeping bool // classified as machine; now waiting for the voicemail beep
	done    bool // terminal state reached; later frames are ignored
	pending bool // machine verdict resolving its tap ownership; watch defers to it
}

// Write feeds decoded PCM into the analyzer. It runs on the leg's readLoop, so
// it never blocks: Feed and FeedBeep drain whole frames and return.
func (d *amdDriver) Write(p []byte) (int, error) {
	d.mu.Lock()
	if d.done {
		d.mu.Unlock()
		return len(p), nil
	}

	if d.beeping {
		beep, ok := d.analyzer.FeedBeep(p)
		if !ok {
			d.mu.Unlock()
			return len(p), nil
		}
		d.done = true
		d.mu.Unlock()

		if !d.clearTap() {
			return len(p), nil
		}
		if beep.Detected {
			d.publishBeep(beep)
		}
		return len(p), nil
	}

	det, ok := d.analyzer.Feed(p)
	if !ok {
		d.mu.Unlock()
		return len(p), nil
	}
	// A machine verdict with beep detection enabled keeps the tap installed
	// through the beep window; every other verdict is terminal.
	waitBeep := det.Result == amd.ResultMachine && d.analyzer.Params().BeepTimeout > 0
	if !waitBeep {
		d.done = true
		d.mu.Unlock()
		// A terminal verdict claims ownership by clearing the tap: the readLoop
		// snapshots the tap and releases the leg's lock before writing, so a
		// frame in flight can reach a superseded driver after a later AMD start
		// replaced the tap, and that analysis owns no verdict for the leg.
		if !d.clearTap() {
			return len(p), nil
		}
		d.publishResult(det)
		return len(p), nil
	}
	// A machine verdict keeps the tap installed for the beep window, so it gates
	// its publish on ownership without clearing. pending marks the window
	// between here and that publish: if watch's deadline fires in it, watch
	// leaves the tap and the publish to this goroutine rather than clearing the
	// tap — which would sink the ownership check below — or publishing twice.
	d.beeping = true
	d.pending = true
	d.mu.Unlock()

	owns := d.ownsTap()

	d.mu.Lock()
	d.pending = false
	deadlinePassed := d.done
	if !owns {
		// A later AMD start replaced the tap; this analysis owns no verdict.
		d.done = true
		d.beeping = false
		d.mu.Unlock()
		return len(p), nil
	}
	d.mu.Unlock()

	d.publishResult(det)
	if deadlinePassed {
		// watch's deadline fired while this verdict was resolving and deferred
		// the tap to it; the beep window is over, so end the analysis now.
		d.clearTap()
	}
	return len(p), nil
}

// watch bounds the analysis in wall-clock time. It is the only goroutine AMD
// starts, and it selects purely on a timer and the leg's context — it never
// touches a reader, so it cannot outlive the leg.
func (d *amdDriver) watch(ctx context.Context, budget time.Duration) {
	timer := time.NewTimer(budget)
	defer timer.Stop()

	select {
	case <-timer.C:
	case <-ctx.Done():
		// The leg is gone. Drop the tap and publish nothing: a verdict for a
		// torn-down call is noise, and the leg reports its own disconnect.
		d.mu.Lock()
		d.done = true
		d.mu.Unlock()
		d.clearTap()
		return
	}

	d.mu.Lock()
	if d.done {
		d.mu.Unlock()
		return
	}
	d.done = true
	if d.pending {
		// The readLoop reached a machine verdict and is still resolving its tap
		// ownership. The beep window is over, but clearing the tap here would
		// sink that ownership check and drop the verdict, so leave the tap and
		// the publish to it.
		d.mu.Unlock()
		return
	}
	// Mid-beep-window the classification was already published and only the
	// beep is outstanding, so the budget expiring means no beep arrived.
	publish := !d.beeping
	var det amd.Detection
	if publish {
		det = d.analyzer.OnDeadline()
	}
	d.mu.Unlock()

	// Ownership gates the verdict, not just the clear: a later AMD start
	// replaced the tap, so this analysis was superseded and its frozen state
	// owns no verdict for the leg.
	if !d.clearTap() {
		return
	}
	if publish {
		d.publishResult(det)
	}
}

// publishResult emits the terminal classification. Exactly one amd.result is
// emitted per call: the done flag under d.mu elects a single deadline-or-
// terminal publisher, and the pending handshake hands a machine verdict's
// publish to the readLoop alone.
func (d *amdDriver) publishResult(det amd.Detection) {
	d.s.Bus.Publish(events.AMDResult, &events.AMDResultData{
		LegScope:           events.LegScope{LegID: d.l.ID(), AppID: d.l.AppID()},
		Result:             string(det.Result),
		InitialSilenceMs:   det.InitialSilenceMs,
		GreetingDurationMs: det.GreetingDurationMs,
		TotalAnalysisMs:    det.TotalAnalysisMs,
	})
}

func (d *amdDriver) publishBeep(beep amd.BeepResult) {
	d.s.Bus.Publish(events.AMDBeep, &events.AMDBeepData{
		LegScope: events.LegScope{LegID: d.l.ID(), AppID: d.l.AppID()},
		BeepMs:   beep.BeepMs,
	})
}

// clearTap stops the leg feeding a finished analysis, reporting whether this
// driver still owned the tap. False means a later AMD start replaced it. It
// takes the leg's own lock, so it is never called while holding d.mu.
// clearTap removes the AMD feed and releases whatever it holds. The feed may
// be a filter chain, whose denoise state would otherwise stay checked out of
// the pool for the life of the process.
func (d *amdDriver) clearTap() bool {
	if d.tap == nil {
		// Observing the room's chain; there is no leg tap to claim.
		d.mu.Lock()
		detach := d.detachObserver
		d.detachObserver = nil
		d.mu.Unlock()
		if detach == nil {
			return false
		}
		// Off this goroutine: a verdict is reached inside the room reader's observer call, which holds its lock.
		go detach()
		return true
	}
	cleared := d.l.ClearAMDTapIf(d.tap)
	if cleared {
		if c, ok := d.tap.(io.Closer); ok {
			// Off this goroutine: a verdict is reached inside the tap's own Write, which holds its lock.
			go func() { _ = c.Close() }()
		}
	}
	return cleared
}

// ownsTap reports whether this driver still owns the leg's tap without clearing
// it, so a machine verdict can gate its publish on ownership yet keep the tap
// installed for the beep window. It takes the leg's own lock, so it is never
// called while holding d.mu.
func (d *amdDriver) ownsTap() bool {
	if d.tap == nil {
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.detachObserver != nil
	}
	return d.l.OwnsAMDTap(d.tap)
}

// prepareAMD creates an AMD analyzer and returns a function that, when called,
// installs the tap and starts the deadline goroutine. The returned function is
// safe to call multiple times (only the first call has effect).
func (s *Server) prepareAMD(l *leg.SIPLeg, req *AMDParams) (func(), error) {
	params := amd.MergeMillis(
		amd.DefaultParams(),
		req.InitialSilenceTimeout,
		req.GreetingDuration,
		req.AfterGreetingSilence,
		req.TotalAnalysisTime,
		req.MinimumWordLength,
		req.BeepTimeout,
	)
	if err := params.Validate(); err != nil {
		return nil, fmt.Errorf("invalid AMD params: %w", err)
	}

	d := &amdDriver{s: s, l: l, analyzer: amd.New(params)}

	var once sync.Once
	start := func() {
		once.Do(func() {
			// The leg decodes at its native rate; the AMD FSM expects 16 kHz.
			// Record the writer before installing it, so the driver can prove
			// ownership of the tap before clearing it or publishing a verdict.
			//
			// AMD starts during ringing, before the leg joins a room and so
			// before the room's chain exists — hence a push-mode chain of its
			// own. It runs only the leg's *corrective* filters: denoise helps
			// an energy FSM and a beep detector, while an effect like robotic
			// would wreck the signal they score.
			tap, detach := s.amdFeed(l, d)
			d.mu.Lock()
			d.detachObserver = detach
			d.mu.Unlock()
			if tap != nil {
				d.tap = tap
				l.SetAMDTap(tap)
			}
			// One timer covers both windows. FeedBeep's own timeout advances
			// only as frames arrive, so an RTP stall during the beep window
			// would otherwise leave the tap installed with no timer to remove
			// it — the same leak this driver exists to prevent.
			go d.watch(l.Context(), params.TotalAnalysisTime+params.BeepTimeout)
		})
	}
	return start, nil
}

// amdTapWriter builds the AMD feed. With no corrective filters in effect it is
// the plain resampling writer, exactly as before — AMD does not enable denoise
// on its own, it only follows what the leg is already configured for.
//
// It reads the *effective* chain, not the leg's own field: a leg that inherits
// AUDIO_FILTERS has nothing set on it, and reading the field alone would leave
// AMD on raw audio while the room denoised everything else.
func (s *Server) amdTapWriter(l leg.Leg, d io.Writer) io.Writer {
	specs := audiofilter.Resolve(audiofilter.Corrective(s.effectiveFilters(l)))
	if len(specs) == 0 {
		return mixer.NewResampleWriter(d, l.SampleRate(), mixer.DefaultSampleRate)
	}
	w, err := audiofilter.NewWriter(d, l.SampleRate(), mixer.DefaultSampleRate, specs)
	if err != nil {
		s.Log.Error("AMD filter chain failed to build; detecting on unfiltered audio",
			"leg_id", l.ID(), "error", err)
		return mixer.NewResampleWriter(d, l.SampleRate(), mixer.DefaultSampleRate)
	}
	return w
}

// amdFeed wires the AMD analyser to filtered audio. When the leg is in a room
// its chain is already denoising for everyone else, so AMD observes that
// rather than running a second pass over the same samples — which is what it
// did before, at the cost of a duplicate kernel state for the whole analysis.
//
// Returns a detach func; the private-chain path returns its own closer.
func (s *Server) amdFeed(l leg.Leg, d io.Writer) (io.Writer, func()) {
	if rm, ok := s.RoomMgr.Get(l.RoomID()); ok {
		// The chain emits at the room's rate; the AMD FSM wants 16 kHz.
		w := mixer.NewResampleWriter(d, rm.SampleRate, mixer.DefaultSampleRate)
		if rm.SetLegAudioObserver(l.ID(), observerAMD, w) {
			legID := l.ID()
			return nil, func() { rm.SetLegAudioObserver(legID, observerAMD, nil) }
		}
	}
	// No room, so no shared chain: AMD runs one of its own off the leg tap.
	w := s.amdTapWriter(l, d)
	return w, nil
}

func (s *Server) doStartAMDLeg(id string, req *AMDParams) error {
	l, ok := s.LegMgr.Get(id)
	if !ok {
		return newAPIError(http.StatusNotFound, "leg not found")
	}
	sipLeg, ok := l.(*leg.SIPLeg)
	if !ok {
		return newAPIError(http.StatusBadRequest, "AMD is only supported on SIP legs")
	}
	if l.State() != leg.StateConnected {
		return newAPIError(http.StatusConflict, "leg must be connected, current state: %s", l.State())
	}
	if req == nil {
		req = &AMDParams{}
	}
	start, err := s.prepareAMD(sipLeg, req)
	if err != nil {
		return newAPIError(http.StatusBadRequest, "%s", err.Error())
	}
	start()
	return nil
}

// startAMDLeg handles POST /v1/legs/{id}/amd — starts AMD on a connected leg.
func (s *Server) startAMDLeg(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req AMDParams
	if err := decodeJSON(r, &req); err != nil {
		req = AMDParams{}
	}
	if err := s.doStartAMDLeg(id, &req); err != nil {
		handleAPIError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "started"})
}

// toFilterSpecs converts and validates a request's filter chain. A nil result
// means the request did not choose one, so the server default applies; a
// non-nil empty result means the leg explicitly wants no processing.
func (s *Server) toFilterSpecs(in []FilterSpec) ([]audiofilter.Spec, error) {
	if in == nil {
		return nil, nil
	}
	out := make([]audiofilter.Spec, 0, len(in))
	for _, f := range in {
		out = append(out, audiofilter.Spec{Type: f.Type, Params: audiofilter.Params(f.Params)})
	}
	if err := audiofilter.Validate(out); err != nil {
		return nil, newAPIError(http.StatusBadRequest, "filters: %v", err)
	}
	// Resolve now so the leg records the chain that will actually run rather
	// than the one that was asked for. Resolve returns nil for an empty result,
	// but nil means "did not choose" downstream, so an explicit opt-out (and a
	// chain whose filters were all unavailable) must stay non-nil and empty.
	resolved := audiofilter.Resolve(out)
	if resolved == nil {
		resolved = []audiofilter.Spec{}
	}
	if len(resolved) < len(out) {
		kept := make(map[string]bool, len(resolved))
		for _, f := range resolved {
			kept[strings.ToLower(f.Type)] = true
		}
		for _, f := range out {
			if name := strings.ToLower(f.Type); !kept[name] {
				s.Metrics.FilterUnavailable(name)
			}
		}
	}
	return resolved, nil
}

// applyFilters stores a leg's chain. It must run before the leg joins a room,
// because the chain is built when the mixer participant is created.
func (s *Server) applyFilters(l leg.Leg, in []FilterSpec) error {
	specs, err := s.toFilterSpecs(in)
	if err != nil {
		return err
	}
	if specs != nil {
		l.SetFilters(specs)
	}
	return nil
}

// resolveSpeechDetection returns the effective speech-detection enable state
// for a leg, given an optional per-call override and the server-wide default.
func resolveSpeechDetection(override *bool, defaultEnabled bool) bool {
	if override != nil {
		return *override
	}
	return defaultEnabled
}

func (s *Server) setSpeechOverride(legID string, override *bool) {
	s.speechOverrideMu.Lock()
	s.speechOverride[legID] = override
	s.speechOverrideMu.Unlock()
}

func (s *Server) setStreamRoomsOverride(legID string, streams []AnswerLegStream) {
	if len(streams) == 0 {
		return
	}
	s.streamRoomsMu.Lock()
	s.streamRooms[legID] = streams
	s.streamRoomsMu.Unlock()
}

func (s *Server) takeStreamRoomsOverride(legID string) []AnswerLegStream {
	s.streamRoomsMu.Lock()
	defer s.streamRoomsMu.Unlock()
	streams, ok := s.streamRooms[legID]
	if ok {
		delete(s.streamRooms, legID)
	}
	return streams
}

func (s *Server) takeSpeechOverride(legID string) *bool {
	s.speechOverrideMu.Lock()
	defer s.speechOverrideMu.Unlock()
	ov, ok := s.speechOverride[legID]
	if ok {
		delete(s.speechOverride, legID)
	}
	return ov
}

// maybeStartSpeakingDetector attaches the speaking detector only if the
// effective enable state (per-call override or server default) is true.
func (s *Server) maybeStartSpeakingDetector(l leg.Leg, override *bool) {
	if !resolveSpeechDetection(override, s.Config.SpeechDetectionEnabled) {
		return
	}
	s.startSpeakingDetector(l)
}

// startSpeakingDetector creates and starts a speaking detector for a connected
// leg. The detector observes the leg's audio *after* its filter chain: RMS with
// hysteresis is exactly the kind of detector a raised noise floor defeats, so
// scoring the audio before denoise would have it fire on the noise the chain
// exists to remove. It also means every leg type is covered, including those
// whose SetSpeakingTap is a no-op.
//
// The chain lives on the leg's mixer participant, so a leg outside a room falls
// back to its own tap — there is no chain there to run after, and no filtering
// to miss.
func (s *Server) startSpeakingDetector(l leg.Leg) {
	rate, attached := s.attachRate(l)
	det := speaking.New(l.ID(), rate, l.IsMuted, func(e speaking.Event) {
		typ := events.SpeakingStarted
		if !e.Speaking {
			typ = events.SpeakingStopped
		}
		s.Bus.Publish(typ, &events.SpeakingData{
			LegRoomScope: events.LegRoomScope{LegID: e.LegID, RoomID: l.RoomID(), AppID: l.AppID()},
		})
	})
	// Register first: the chain-ready hook reads this map, and on the common
	// path the leg joins its room moments after this returns.
	s.speakMu.Lock()
	s.speakDets[l.ID()] = det
	s.speakMu.Unlock()

	if attached {
		// Already in a room: attach to the live chain now, since the hook has
		// already fired for it.
		if rm, ok := s.RoomMgr.Get(l.RoomID()); !ok || !rm.SetLegAudioObserver(l.ID(), observerVAD, det) {
			l.SetSpeakingTap(det)
		}
	} else {
		// Not in a room yet. The leg tap covers the gap until it joins, at
		// which point the hook moves detection onto the filtered audio.
		l.SetSpeakingTap(det)
	}
	det.Start()
}

// attachRate reports the rate the detector should run at, and whether the leg
// has a filter chain to observe. Post-chain audio is at the room's rate, not
// the leg's.
func (s *Server) attachRate(l leg.Leg) (rate int, postChain bool) {
	if roomID := l.RoomID(); roomID != "" {
		if rm, ok := s.RoomMgr.Get(roomID); ok {
			return rm.SampleRate, true
		}
	}
	return l.SampleRate(), false
}

// HasSpeakingDetector reports whether a speaking detector is currently
// attached to the given leg. Primarily for tests.
func (s *Server) HasSpeakingDetector(legID string) bool {
	s.speakMu.Lock()
	defer s.speakMu.Unlock()
	_, ok := s.speakDets[legID]
	return ok
}

// stopSpeakingDetector stops and removes a speaking detector for a leg.
func (s *Server) stopSpeakingDetector(legID string) {
	s.speakMu.Lock()
	det, ok := s.speakDets[legID]
	if ok {
		delete(s.speakDets, legID)
	}
	s.speakMu.Unlock()
	if !ok {
		return
	}
	// Detach first: the chain would otherwise keep writing into a detector
	// whose goroutine has gone, for the rest of the call.
	if l, found := s.LegMgr.Get(legID); found {
		if rm, rok := s.RoomMgr.Get(l.RoomID()); rok {
			rm.SetLegAudioObserver(legID, observerVAD, nil)
		}
		l.ClearSpeakingTap()
	}
	det.Stop()
}
