// Command openapi-gen generates openapi.yaml from Go source types and route metadata.
//
// Run via: go generate ./internal/api/
package main

import (
	"fmt"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/VoiceBlender/voiceblender/internal/api"
	"gopkg.in/yaml.v3"
)

// ── YAML ordered-map helpers ────────────────────────────────────────────

// omap is an ordered map backed by yaml.Node (kind MappingNode).
type omap struct{ node yaml.Node }

func newMap() *omap {
	return &omap{node: yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}}
}

// setQuotedKey is like set but forces the key to be single-quoted (e.g. '200').
func (m *omap) setQuotedKey(key string, val interface{}) *omap {
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Value: key, Tag: "!!str", Style: yaml.SingleQuotedStyle}
	m.setWithKeyNode(keyNode, val)
	return m
}

func (m *omap) set(key string, val interface{}) *omap {
	keyNode := &yaml.Node{Kind: yaml.ScalarNode, Value: key, Tag: "!!str"}
	m.setWithKeyNode(keyNode, val)
	return m
}

func (m *omap) setWithKeyNode(keyNode *yaml.Node, val interface{}) {
	var valNode *yaml.Node
	switch v := val.(type) {
	case *omap:
		valNode = &v.node
	case *seq:
		valNode = &v.node
	case *yaml.Node:
		valNode = v
	case string:
		valNode = &yaml.Node{Kind: yaml.ScalarNode, Value: v, Tag: "!!str"}
	case int:
		valNode = &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprintf("%d", v), Tag: "!!int"}
	case bool:
		valNode = &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprintf("%t", v), Tag: "!!bool"}
	case float64:
		valNode = &yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprintf("%g", v), Tag: "!!float"}
	default:
		// Marshal through yaml then decode to node.
		b, _ := yaml.Marshal(v)
		valNode = &yaml.Node{}
		_ = yaml.Unmarshal(b, valNode)
		// yaml.Unmarshal wraps in a document node; unwrap.
		if valNode.Kind == yaml.DocumentNode && len(valNode.Content) > 0 {
			valNode = valNode.Content[0]
		}
	}
	m.node.Content = append(m.node.Content, keyNode, valNode)
}

type seq struct{ node yaml.Node }

func newSeq() *seq {
	return &seq{node: yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}}
}

func (s *seq) add(val interface{}) *seq {
	switch v := val.(type) {
	case *omap:
		s.node.Content = append(s.node.Content, &v.node)
	case *seq:
		s.node.Content = append(s.node.Content, &v.node)
	case string:
		s.node.Content = append(s.node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: v, Tag: "!!str"})
	default:
		b, _ := yaml.Marshal(v)
		n := &yaml.Node{}
		_ = yaml.Unmarshal(b, n)
		if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
			n = n.Content[0]
		}
		s.node.Content = append(s.node.Content, n)
	}
	return s
}

// ── Schema generation ───────────────────────────────────────────────────

// Package-level enrichment data loaded from the api package.
var (
	schemaEnrichments       map[string]api.FieldEnrichment
	webhookFieldDescs       map[string]string
	webhookNestedFieldDescs map[string]string
)

// schemaRegistry collects named schemas and deduplicates.
var schemaRegistry = map[string]*omap{}

func schemaRef(name string) *omap {
	return newMap().set("$ref", "#/components/schemas/"+schemaDisplayName(name))
}

func typeName(t reflect.Type) string {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t.Name()
}

func goTypeToSchema(t reflect.Type) *omap {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	// events.CustomData is slice-kind but carries arbitrary JSON, so it must
	// not be rendered as an array of bytes. An empty schema means "any value";
	// the per-field description comes from the enrichment tables, and setting
	// one here would emit a duplicate key.
	if isCustomData(t) {
		return newMap()
	}
	switch t.Kind() {
	case reflect.String:
		return newMap().set("type", "string")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return newMap().set("type", "integer")
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return newMap().set("type", "integer")
	case reflect.Float32, reflect.Float64:
		return newMap().set("type", "number")
	case reflect.Bool:
		return newMap().set("type", "boolean")
	case reflect.Slice:
		elem := t.Elem()
		if elem.Kind() == reflect.Struct && elem.Name() != "" {
			registerSchema(elem)
			return newMap().set("type", "array").set("items", schemaRef(elem.Name()))
		}
		return newMap().set("type", "array").set("items", goTypeToSchema(elem))
	case reflect.Map:
		if t.Key().Kind() == reflect.String {
			return newMap().set("type", "object").set("additionalProperties", goTypeToSchema(t.Elem()))
		}
		return newMap().set("type", "object")
	case reflect.Struct:
		if t.Name() != "" {
			registerSchema(t)
			return schemaRef(t.Name())
		}
		return structToSchema(t)
	case reflect.Interface:
		return newMap()
	}
	return newMap().set("type", "string")
}

func isCustomData(t reflect.Type) bool {
	return t.Name() == "CustomData" && strings.HasSuffix(t.PkgPath(), "internal/events")
}

// responseSchemaTypes tracks types that represent API responses (not requests).
// These get instance_id prepended.
var responseSchemaTypes = map[string]bool{
	"LegView":        true,
	"RoomView":       true,
	"InstanceStatus": true,
}

func structToSchema(t reflect.Type) *omap {
	parentName := t.Name()
	props := newMap()
	required := newSeq()
	hasRequired := false

	// Add instance_id as the first property for response types.
	if responseSchemaTypes[parentName] {
		props.set("instance_id", newMap().set("type", "string").set("description", "Instance identifier"))
	}

	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		// Handle embedded structs by flattening their fields.
		if f.Anonymous {
			embT := f.Type
			if embT.Kind() == reflect.Ptr {
				embT = embT.Elem()
			}
			for j := 0; j < embT.NumField(); j++ {
				ef := embT.Field(j)
				if !ef.IsExported() {
					continue
				}
				jsonName, omit := parseJSONTag(ef)
				if jsonName == "-" {
					continue
				}
				props.set(jsonName, enrichedFieldSchema(parentName, jsonName, ef))
				if !omit {
					required.add(jsonName)
					hasRequired = true
				}
			}
			continue
		}
		jsonName, omit := parseJSONTag(f)
		if jsonName == "-" {
			continue
		}
		props.set(jsonName, enrichedFieldSchema(parentName, jsonName, f))
		if !omit {
			required.add(jsonName)
			hasRequired = true
		}
	}

	schema := newMap().set("type", "object").set("properties", props)
	if hasRequired {
		schema.set("required", required)
	}

	// Add oneOf constraint for PlaybackRequest.
	if parentName == "PlaybackRequest" {
		oneOf := newSeq()
		oneOf.add(newMap().set("required", newSeq().add("url").add("mime_type")))
		oneOf.add(newMap().set("required", newSeq().add("tone")))
		schema.set("oneOf", oneOf)
	}

	return schema
}

// enrichedFieldSchema generates the schema for a struct field, then applies
// any enrichment metadata (description, enum, format, constraints).
func enrichedFieldSchema(parentType, jsonName string, f reflect.StructField) *omap {
	schema := fieldSchema(f)

	// Look up enrichment.
	key := parentType + "." + jsonName
	enrich, ok := schemaEnrichments[key]
	if !ok {
		return schema
	}

	// If the schema is a $ref, wrap with description via allOf.
	if isRef(schema) {
		wrapper := newMap()
		if enrich.Description != "" {
			wrapper.set("description", enrich.Description)
		}
		wrapper.set("allOf", newSeq().add(schema))
		return wrapper
	}

	// A pointer-to-struct is anyOf [$ref, null]; put the description on the wrapper.
	if hasKey(schema, "anyOf") {
		if enrich.Description != "" {
			// Insert description before the allOf node.
			insertDescription(schema, enrich.Description)
		}
		return schema
	}

	if enrich.Description != "" {
		schema.set("description", enrich.Description)
	}
	if len(enrich.Enum) > 0 {
		schema.set("enum", enumValues(key, schemaType(schema), enrich.Enum))
	}
	if enrich.Format != "" {
		schema.set("format", enrich.Format)
	}
	if enrich.Default != nil {
		schema.set("default", enrich.Default)
	}
	if enrich.Minimum != nil {
		schema.set("minimum", *enrich.Minimum)
	}
	if enrich.Maximum != nil {
		schema.set("maximum", *enrich.Maximum)
	}

	// Special case: codecs items enum.
	if parentType == "CreateLegRequest" && jsonName == "codecs" {
		addCodecsItemEnum(schema, api.CodecsItemEnum)
	}

	return schema
}

// isRef checks if a schema node is a $ref.
func isRef(m *omap) bool {
	for i := 0; i < len(m.node.Content)-1; i += 2 {
		if m.node.Content[i].Value == "$ref" {
			return true
		}
	}
	return false
}

// hasKey checks if a mapping node has the given key.
func hasKey(m *omap, key string) bool {
	for i := 0; i < len(m.node.Content)-1; i += 2 {
		if m.node.Content[i].Value == key {
			return true
		}
	}
	return false
}

// schemaType returns a schema's scalar `type`, or "" if it has none.
func schemaType(m *omap) string {
	for i := 0; i < len(m.node.Content)-1; i += 2 {
		if m.node.Content[i].Value == "type" && m.node.Content[i+1].Kind == yaml.ScalarNode {
			return m.node.Content[i+1].Value
		}
	}
	return ""
}

// enumValues emits enum members typed to match the schema, so an integer
// field's enum holds integers rather than strings.
func enumValues(field, typ string, values []string) *seq {
	out := newSeq()
	for _, v := range values {
		switch typ {
		case "integer":
			if _, err := strconv.ParseInt(v, 10, 64); err != nil {
				fmt.Fprintf(os.Stderr, "openapi-gen: %s: enum value %q is not an integer\n", field, v)
				os.Exit(1)
			}
			out.node.Content = append(out.node.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: v, Tag: "!!int"})
		default:
			out.add(v)
		}
	}
	return out
}

// nullType is the OpenAPI 3.1 schema matching only JSON null.
func nullType() *omap {
	return newMap().set("type", "null")
}

// insertDescription adds a description node right after any existing first node pairs.
func insertDescription(m *omap, desc string) {
	// Prepend description as the first key-value pair.
	descKey := &yaml.Node{Kind: yaml.ScalarNode, Value: "description", Tag: "!!str"}
	descVal := &yaml.Node{Kind: yaml.ScalarNode, Value: desc, Tag: "!!str"}
	m.node.Content = append([]*yaml.Node{descKey, descVal}, m.node.Content...)
}

// addCodecsItemEnum finds the "items" child of an array schema and adds an enum.
func addCodecsItemEnum(schema *omap, enumValues []string) {
	for i := 0; i < len(schema.node.Content)-1; i += 2 {
		if schema.node.Content[i].Value == "items" {
			items := schema.node.Content[i+1]
			enumSeq := newSeq()
			for _, v := range enumValues {
				enumSeq.add(v)
			}
			items.Content = append(items.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Value: "enum", Tag: "!!str"},
				&enumSeq.node)
			return
		}
	}
}

func fieldSchema(f reflect.StructField) *omap {
	ft := f.Type
	isPtr := ft.Kind() == reflect.Ptr
	if isPtr {
		ft = ft.Elem()
	}
	if ft.Kind() == reflect.Struct && ft.Name() != "" {
		registerSchema(ft)
		s := schemaRef(ft.Name())
		if isPtr {
			return newMap().set("anyOf", newSeq().add(s).add(nullType()))
		}
		return s
	}
	return goTypeToSchema(ft)
}

func registerSchema(t reflect.Type) {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	name := t.Name()
	if name == "" || schemaRegistry[name] != nil {
		return
	}
	// Placeholder to prevent infinite recursion.
	schemaRegistry[name] = newMap()
	schema := structToSchema(t)
	schemaRegistry[name] = schema
}

func parseJSONTag(f reflect.StructField) (name string, omitempty bool) {
	tag := f.Tag.Get("json")
	if tag == "" || tag == "-" {
		return f.Name, false
	}
	parts := strings.Split(tag, ",")
	name = parts[0]
	if name == "" {
		name = f.Name
	}
	for _, p := range parts[1:] {
		if p == "omitempty" {
			omitempty = true
		}
	}
	return name, omitempty
}

// ── Config vars ─────────────────────────────────────────────────────────

// configGroups orders the sections of the configuration reference; every
// config var names one.
var configGroups = []string{
	"Server",
	"SIP",
	"SIP TLS",
	"SIP registrations",
	"WebRTC",
	"Media & codecs",
	"Webhooks",
	"Speech & AI providers",
	"Recording & storage",
	"SIPREC",
	"MoQ",
	"LiveKit",
}

type configVar struct {
	Name        string `yaml:"name"`
	Group       string `yaml:"group"`
	Default     string `yaml:"default"`
	Description string `yaml:"description"`
}

func configVars() *seq {
	vars := []configVar{
		{Name: "INSTANCE_ID", Group: "Server", Default: "(auto-generated UUID)", Description: "Instance identifier included in all API responses and webhook events"},
		{Name: "HTTP_ADDR", Group: "Server", Default: ":8080", Description: "REST API listen address"},
		{Name: "ALLOWED_IPS", Group: "Server", Default: "(empty = allow all)", Description: "Comma-separated allowlist of IPs and CIDR ranges (IPv4 and IPv6) gating every HTTP endpoint, including /v1/vsi, /v1/legs/websocket, /v1/legs/moq, /metrics, and pprof. Bare addresses become /32 (v4) or /128 (v6); malformed entries fail server startup. Only X-Forwarded-For is consulted as a proxy header (see TRUST_PROXY_HEADERS)."},
		{Name: "SHUTDOWN_TIMEOUT_SECONDS", Group: "Server", Default: "8", Description: "Upper bound, in seconds, on the ordered shutdown run on SIGTERM/SIGINT, at the end of an exit drain, or when a drain times out: legs are hung up with reason `server_shutdown`, recordings finished, BYEs and trunk unregisters sent, and queued webhooks and VSI events flushed. Past the limit the process exits anyway. Keep it below the orchestrator's kill timeout (docker stop: 10 s). Minimum 1."},
		{Name: "DRAIN_TIMEOUT_SECONDS", Group: "Server", Default: "0", Description: "Default time limit for a drain (SIGUSR1, or POST /v1/drain without timeout_seconds). When it passes before the instance is drained, the ordered shutdown runs and the process exits. 0 means no limit."},
		{Name: "DRAIN_EMPTY_GRACE_SECONDS", Group: "Server", Default: "5", Description: "How long a draining instance must have no legs before it counts as drained, so a call flow that hangs up one leg and dials the next is not cut off. 0 marks it drained as soon as the last leg ends."},
		{Name: "DRAIN_RETRY_AFTER_SECONDS", Group: "Server", Default: "60", Description: "Retry-After value, in seconds, on the 503 replies to new INVITEs, out-of-dialog OPTIONS, refused API creates and /health/ready while draining or shutting down. 0 omits the header."},
		{Name: "TRUST_PROXY_HEADERS", Group: "Server", Default: "false", Description: "When true, the client IP used for the ALLOWED_IPS check is taken from the leftmost X-Forwarded-For entry (falling back to the socket peer if absent). Enable only behind a trusted reverse proxy that overwrites the header — otherwise it is client-spoofable."},
		{Name: "SIP_BIND_IP", Group: "SIP", Default: "127.0.0.1", Description: "IPv4 address advertised in SDP, Contact, and Via headers (and used as the listen address when SIP_LISTEN_IP is empty)"},
		{Name: "SIP_LISTEN_IP", Group: "SIP", Default: "(same as SIP_BIND_IP)", Description: "UDP socket bind IP. Accepts 127.0.0.1, 0.0.0.0, ::, or any literal v4/v6 address"},
		{Name: "SIP_BIND_IPV6", Group: "SIP", Default: "(empty = v4-only)", Description: "IPv6 address advertised in SDP/Contact/Via for IPv6 calls. Set this for IPv6-only or dual-stack deployments"},
		{Name: "SIP_LISTEN_IPV6", Group: "SIP", Default: "(same as SIP_BIND_IPV6)", Description: "Optional separate IPv6 socket bind address (used when running with both 0.0.0.0 and a specific v6 literal)"},
		{Name: "SIP_EXTERNAL_IP", Group: "SIP", Default: "", Description: "Public IPv4 address for NAT/Docker deployments. When set, used in SIP Contact headers and SDP media (c=) lines instead of the bind IP. IPv6 has no equivalent — set SIP_BIND_IPV6 to the address you want advertised."},
		{Name: "SIP_LOCAL_NETS", Group: "SIP", Default: "", Description: "Comma-separated IPv4 CIDR ranges or addresses of the networks that reach VoiceBlender directly rather than through NAT. A SIP peer inside one of them is advertised SIP_BIND_IP (or the auto-detected address) in Contact and SDP c=, where every other peer gets SIP_EXTERNAL_IP and SIP_DOMAIN. Empty = every peer is advertised the same address."},
		{Name: "SIP_ALLOWED_IPS", Group: "SIP", Default: "(empty = accept all)", Description: "Comma-separated allowlist of IPs and CIDR ranges (IPv4 and IPv6) that SIP requests are accepted from, on UDP, TCP and TLS. Empty or any /0 entry accepts every source. A request from any other address is dropped without a SIP response and counted in voiceblender_sip_requests_rejected_total. Covers in-dialog requests too, so peers that are only dialed out to must be listed; responses are not filtered. Bare addresses become /32 (v4) or /128 (v6); malformed entries fail server startup."},
		{Name: "SIP_PORT", Group: "SIP", Default: "5060", Description: "SIP listen port"},
		{Name: "SIP_TLS_PORT", Group: "SIP TLS", Default: "(disabled)", Description: "SIP-over-TLS listen port (typically 5061). When set, SIP_TLS_CERT and SIP_TLS_KEY must also be provided. Required for WhatsApp Business Calling integration."},
		{Name: "SIP_TLS_CERT", Group: "SIP TLS", Default: "", Description: "Path to PEM-encoded TLS certificate (e.g. fullchain.pem). Meta rejects self-signed certs — use a CA-signed cert matching a public FQDN."},
		{Name: "SIP_TLS_KEY", Group: "SIP TLS", Default: "", Description: "Path to PEM-encoded TLS private key (e.g. privkey.pem)."},
		{Name: "SIP_TLS_CA_FILE", Group: "SIP TLS", Default: "", Description: "Path to a PEM bundle of extra CA certificates trusted when dialing a remote peer over TLS (registrar, outbound proxy, SBC), in addition to the system trust store. A peer's own self-signed certificate can be pinned by pointing at it. Affects outbound dials only — it is not a client certificate."},
		{Name: "SIP_TLS_INSECURE_SKIP_VERIFY", Group: "SIP TLS", Default: "false", Description: "When true, any certificate a remote peer presents on an outbound TLS dial is accepted, unverified. Server-wide escape hatch — prefer SIP_TLS_CA_FILE, or the per-trunk tls_insecure_skip_verify (sip_register or ip_ip), which scopes the exemption to one peer. Does not affect the inbound TLS listener."},
		{Name: "SIP_DEBUG", Group: "SIP", Default: "false", Description: "When true, log the full RFC 3261 wire form of every inbound and outbound SIP request and response. Very verbose — use only for troubleshooting."},
		{Name: "SIP_DOMAIN", Group: "SIP", Default: "(falls back to advertised IP)", Description: "FQDN advertised in From, Contact and Via on all outbound SIP signalling (classic trunks and WhatsApp). Should match the SAN on SIP_TLS_CERT and any allowlist your carrier or Meta keeps."},
		{Name: "SIP_HOST", Group: "SIP", Default: "voiceblender", Description: "SIP User-Agent name"},
		{Name: "SIP_CODECS", Group: "SIP", Default: "PCMU,PCMA", Description: "Comma-separated, preference-ordered list of codecs the SIP engine offers on outbound INVITEs and accepts on inbound INVITEs. Recognized names (case-insensitive): PCMU, PCMA, G722, opus, AMR-WB, AMR-NB (bare token AMR resolves to AMR-NB per RFC 4867 §8.1). Unknown names and duplicates are dropped silently."},
		{Name: "SIP_AUTO_RINGING", Group: "SIP", Default: "false", Description: "When true, the server sends 180 Ringing automatically after 100 Trying. Default sends only 100 Trying; the API caller drives ringing via /ring, /early-media, or /answer."},
		{Name: "SIP_INBOUND_RING_TIMEOUT_SECONDS", Group: "SIP", Default: "180", Description: "How long an inbound SIP, SIPREC or WhatsApp leg may stay unanswered (state ringing or early_media) before it is released. On expiry the INVITE is dropped without any final SIP response and leg.disconnected fires with reason ring_timeout. The limit is server-side only; the INVITE's Expires header is ignored. 0 = unbounded: a caller that never sends CANCEL then holds its leg until it is answered or deleted."},
		{Name: "SIP_USE_SOURCE_SOCKET", Group: "SIP", Default: "false", Description: "When true, route SIP responses and in-dialog requests (BYE, re-INVITE, UPDATE, INFO, NOTIFY, REFER) back to the request's source UDP socket instead of the peer's Contact / Via sent-by. Enable when peers advertise unroutable addresses (e.g. private IPs in Contact from behind NAT)."},
		{Name: "SIP_OUTBOUND_PROXY", Group: "SIP", Default: "", Description: "Default next-hop SIP proxy for outbound REGISTERs and INVITEs, attached as a loose Route header (`Route: <sip:proxy;lr>`) with the Request-URI left unchanged. Overridden per-trunk by `sip_register.outbound_proxy` / `ip_ip.outbound_proxy` on POST /v1/sip/trunks and per-call by `outbound_proxy` on POST /v1/legs. Not applied when the dialed URI resolves to an AOR registered to this server, nor to SIPREC SRC or WhatsApp legs. Digest authentication still targets the registrar, not the proxy. A malformed value fails startup. Note that when several trunks share one proxy, the `trunk_id` tag on inbound legs becomes ambiguous — it is informational only."},
		{Name: "SIP_REGISTRATION_DEFAULT_EXPIRES_SECONDS", Group: "SIP registrations", Default: "3600", Description: "Expiry used when an inbound REGISTER carries no Expires value."},
		{Name: "SIP_REGISTRATION_MAX_EXPIRES_SECONDS", Group: "SIP registrations", Default: "7200", Description: "Upper clamp on the granted REGISTER expiry. Requests above this value are honored at this maximum."},
		{Name: "SIP_REGISTRATION_SWEEP_INTERVAL_MS", Group: "SIP registrations", Default: "1000", Description: "Sweeper period (ms) for evicting expired AOR bindings."},
		{Name: "SIP_REGISTRATION_ALLOW_MULTIPLE_CONTACTS", Group: "SIP registrations", Default: "true", Description: "When true, the same AOR may be bound from multiple Contacts simultaneously (and POST /v1/legs parallel-forks to every bound contact). When false, each REGISTER replaces any prior Contacts for the AOR."},
		{Name: "ICE_SERVERS", Group: "WebRTC", Default: "stun:stun.l.google.com:19302", Description: "STUN/TURN URLs for WebRTC ICE, comma-separated"},
		{Name: "WEBRTC_EXTERNAL_IPS", Group: "WebRTC", Default: "(empty)", Description: "Comma-separated public IPs advertised as host ICE candidates (pion SetNAT1To1IPs). Required when VB runs behind NAT/Docker so peers behind firewalls can reach it; supports IPv4 and IPv6 literals. The literal value \"auto\" triggers STUN-based public-IP discovery at startup using the configured ICE_SERVERS; failure is non-fatal."},
		{Name: "WEBRTC_ICE_DISCONNECTED_TIMEOUT", Group: "WebRTC", Default: "5s", Description: "How long a WebRTC leg may receive nothing before it is reported as leg.ice_interrupted (Go duration). The leg stays up and the peer may restart ICE."},
		{Name: "WEBRTC_ICE_FAILED_TIMEOUT", Group: "WebRTC", Default: "25s", Description: "How long after leg.ice_interrupted a WebRTC leg waits for connectivity to return before it is torn down with reason ice_failure (Go duration)."},
		{Name: "WEBRTC_OPUS_BITRATE", Group: "WebRTC", Default: "24000", Description: "Target bitrate (bps) of the Opus encoder on WebRTC and WhatsApp legs. Must be in 6000..510000; out-of-range values clamp. It is lowered to the maxaveragebitrate in the peer's SDP when that is smaller, and the coded audio bandwidth is capped to its maxplaybackrate (RFC 7587)."},
		{Name: "RTP_PORT_MIN", Group: "Media & codecs", Default: "10000", Description: "Minimum UDP port for RTP/RTCP media"},
		{Name: "RTP_PORT_MAX", Group: "Media & codecs", Default: "20000", Description: "Maximum UDP port for RTP/RTCP media"},
		{Name: "DEFAULT_SAMPLE_RATE", Group: "Media & codecs", Default: "16000", Description: "Default mixer sample rate (Hz) for new rooms when sample_rate is not specified. Allowed: 8000, 16000, 48000."},
		{Name: "SPEECH_DETECTION_ENABLED", Group: "Media & codecs", Default: "false", Description: "Emit speaking.started / speaking.stopped events for every connected leg by default. Per-call speech_detection on POST /v1/legs or POST /v1/legs/{id}/answer overrides this."},
		{Name: "VSI_EVENT_BUFFER_SIZE", Group: "Server", Default: "256", Description: "Per-client buffer (in events) on the /v1/vsi WebSocket. When the client falls behind, new events are dropped and the next delivered event carries an events_dropped notification. Clamped to [16, 1000000]. Memory: ~1 KB × buffer per connection at the default."},
		{Name: "AMRWB_MODE", Group: "Media & codecs", Default: "2", Description: "AMR-WB (G.722.2) encoder speech-mode ceiling 0..8: 0=6.60, 1=8.85, 2=12.65, 3=14.25, 4=15.85, 5=18.25, 6=19.85, 7=23.05, 8=23.85 kbit/s. The actual transmit mode is this ceiling clamped to the peer's negotiated mode-set; the peer's codec mode requests (CMR) can lower it during the call, never above the ceiling. Default 2 matches GSMA IR.92 / VoLTE."},
		{Name: "AMRWB_OCTET_ALIGNED", Group: "Media & codecs", Default: "true", Description: "Offer octet-aligned AMR-WB framing (RFC 4867) in outbound SDP. When false, offers bandwidth-efficient framing. On answers, VoiceBlender always echoes the framing the peer negotiated."},
		{Name: "AMRNB_MODE", Group: "Media & codecs", Default: "7", Description: "AMR-NB (RFC 4867) encoder speech-mode ceiling 0..7: 0=4.75, 1=5.15, 2=5.90, 3=6.70, 4=7.40, 5=7.95, 6=10.2, 7=12.2 kbit/s. The actual transmit mode is this ceiling clamped to the peer's negotiated mode-set; the peer's codec mode requests (CMR) can lower it during the call, never above the ceiling. Default 7 is GSM-EFR-equivalent 12.2 kbit/s."},
		{Name: "AMRNB_OCTET_ALIGNED", Group: "Media & codecs", Default: "true", Description: "Offer octet-aligned AMR-NB framing (RFC 4867) in outbound SDP. When false, offers bandwidth-efficient framing. On answers, VoiceBlender always echoes the framing the peer negotiated."},
		{Name: "SIP_OPUS_BITRATE", Group: "Media & codecs", Default: "24000", Description: "Target bitrate (bps) of the Opus encoder on SIP legs. Must be in 6000..510000; out-of-range values clamp. Per call it is lowered to the peer's maxaveragebitrate when that is smaller, and the coded audio bandwidth is capped to the peer's maxplaybackrate (RFC 7587)."},
		{Name: "RECORDING_DIR", Group: "Recording & storage", Default: "/tmp/recordings", Description: "Local directory for recording output files"},
		{Name: "LOG_LEVEL", Group: "Server", Default: "info", Description: "Log verbosity: debug, info, warn, error. Transcript text, DTMF digits and event payloads are logged only at debug."},
		{Name: "WEBHOOK_URL", Group: "Webhooks", Default: "", Description: "Global webhook URL for event delivery (fallback when no per-leg or per-room webhook is set)"},
		{Name: "WEBHOOK_SECRET", Group: "Webhooks", Default: "", Description: "HMAC-SHA256 signing secret for the global webhook"},
		{Name: "ELEVENLABS_API_KEY", Group: "Speech & AI providers", Default: "", Description: "API key for ElevenLabs TTS, STT, and Agent provider"},
		{Name: "ELEVENLABS_BASE_URL", Group: "Speech & AI providers", Default: "https://api.elevenlabs.io", Description: "ElevenLabs API origin for TTS, STT and Agent; set a data-residency host such as https://api.eu.residency.elevenlabs.io"},
		{Name: "ELEVENLABS_ENABLE_LOGGING", Group: "Speech & AI providers", Default: "true", Description: "false sends enable_logging=false (zero retention mode) on ElevenLabs TTS and STT requests"},
		{Name: "VAPI_API_KEY", Group: "Speech & AI providers", Default: "", Description: "API key for VAPI Agent provider"},
		{Name: "VAPI_BASE_URL", Group: "Speech & AI providers", Default: "https://api.vapi.ai", Description: "VAPI API origin; calls are created at <origin>/call. The audio WebSocket is the listenUrl VAPI returns per call."},
		{Name: "DEEPGRAM_API_KEY", Group: "Speech & AI providers", Default: "", Description: "API key for Deepgram STT, TTS and Voice Agent"},
		{Name: "DEEPGRAM_BASE_URL", Group: "Speech & AI providers", Default: "https://api.deepgram.com", Description: "Deepgram API origin for STT, TTS and Voice Agent; set https://api.eu.deepgram.com for the EU endpoint"},
		{Name: "DEEPGRAM_MIP_OPT_OUT", Group: "Speech & AI providers", Default: "false", Description: "true opts every Deepgram STT, TTS and Voice Agent request out of the Model Improvement Program"},
		{Name: "AZURE_SPEECH_KEY", Group: "Speech & AI providers", Default: "", Description: "Subscription key for Azure Cognitive Speech Services (TTS and STT)"},
		{Name: "AZURE_SPEECH_REGION", Group: "Speech & AI providers", Default: "eastus", Description: "Azure region for Speech Services (e.g. eastus, westeurope)"},
		{Name: "SPEECHMATICS_API_KEY", Group: "Speech & AI providers", Default: "", Description: "API key for Speechmatics STT"},
		{Name: "SPEECHMATICS_URL", Group: "Speech & AI providers", Default: "wss://eu2.rt.speechmatics.com/v2", Description: "Speechmatics realtime WebSocket endpoint; change it for another region (eu, us, global) or a self-hosted realtime container"},
		{Name: "S3_BUCKET", Group: "Recording & storage", Default: "", Description: "S3 bucket name for recording uploads"},
		{Name: "S3_REGION", Group: "Recording & storage", Default: "us-east-1", Description: "AWS region for S3"},
		{Name: "S3_ENDPOINT", Group: "Recording & storage", Default: "", Description: "Custom S3-compatible endpoint (e.g. MinIO)"},
		{Name: "S3_PREFIX", Group: "Recording & storage", Default: "", Description: "Key prefix applied to all S3 objects"},
		{Name: "S3_ALLOW_INSECURE_ENDPOINT", Group: "Recording & storage", Default: "false", Description: "Allow a plaintext http:// S3_ENDPOINT on a non-local host, rather than refusing to ship recording audio in cleartext (startup: exit 1; per request: 400). Loopback, private and link-local addresses, single-label hostnames and .internal/.local names are exempt and need no opt-in."},
		{Name: "S3_PREFLIGHT_TIMEOUT", Group: "Recording & storage", Default: "10s", Description: "Budget for the HeadBucket probe run at startup. A bucket the store reports absent exits 1; any other probe failure (403 without s3:ListBucket, 5xx, unreachable) is warned about and startup continues. 0 disables the probe."},
		{Name: "S3_REQUEST_PREFLIGHT_TIMEOUT", Group: "Recording & storage", Default: "2s", Description: "Budget for the HeadBucket probe run when a request supplies s3_bucket. A bucket the store reports absent returns 400; any other probe failure is warned about and the recording proceeds. Kept short because it runs inside record-start, which on VSI occupies the connection's command loop. 0 disables the probe."},
		{Name: "GCS_BUCKET", Group: "Recording & storage", Default: "", Description: "Google Cloud Storage bucket for recording uploads via the native GCS API (storage=gcs). Uses Application Default Credentials / Workload Identity — preferred over S3_ENDPOINT=https://storage.googleapis.com on GKE."},
		{Name: "GCS_OBJECT_NAME_PREFIX", Group: "Recording & storage", Default: "", Description: "Object name prefix applied to all GCS uploads (e.g. recordings or a bare workspace id). A trailing slash is added automatically when missing."},
		{Name: "AWS_ACCESS_KEY_ID", Group: "Recording & storage", Default: "", Description: "[SDK-resolved, not read by VoiceBlender] AWS access key for S3 uploads and AWS Polly TTS. Consumed by the AWS SDK default credential chain alongside AWS_SECRET_ACCESS_KEY and the optional AWS_SESSION_TOKEN."},
		{Name: "AWS_SECRET_ACCESS_KEY", Group: "Recording & storage", Default: "", Description: "[SDK-resolved, not read by VoiceBlender] AWS secret key paired with AWS_ACCESS_KEY_ID."},
		{Name: "AWS_SESSION_TOKEN", Group: "Recording & storage", Default: "", Description: "[SDK-resolved, not read by VoiceBlender] Optional temporary-credential session token (STS / SSO) used together with AWS_ACCESS_KEY_ID/SECRET."},
		{Name: "AWS_PROFILE", Group: "Recording & storage", Default: "", Description: "[SDK-resolved, not read by VoiceBlender] Profile name in ~/.aws/credentials to use instead of static AWS_* env vars."},
		{Name: "AWS_REGION", Group: "Recording & storage", Default: "", Description: "[SDK-resolved, not read by VoiceBlender] AWS region used by S3 and Polly when S3_REGION is empty."},
		{Name: "GOOGLE_APPLICATION_CREDENTIALS", Group: "Recording & storage", Default: "", Description: "[SDK-resolved, not read by VoiceBlender] Path to a Google Cloud service-account JSON file used by Google Cloud TTS and by GCS recording uploads when no other credential source is available. Consumed by Google's Application Default Credentials chain (env var → gcloud ADC → GCE/GKE metadata / Workload Identity)."},
		{Name: "TTS_CACHE_ENABLED", Group: "Speech & AI providers", Default: "false", Description: "Enable disk-backed TTS audio cache; cached audio persists across restarts"},
		{Name: "TTS_CACHE_DIR", Group: "Speech & AI providers", Default: "/tmp/tts_cache", Description: "Directory for cached TTS audio files (used when TTS_CACHE_ENABLED=true)"},
		{Name: "TTS_CACHE_INCLUDE_API_KEY", Group: "Speech & AI providers", Default: "false", Description: "Include API key in TTS cache key; set true if different keys map to different voice clones"},
		{Name: "SIP_JITTER_BUFFER_MS", Group: "Media & codecs", Default: "0", Description: "SIP ingress jitter buffer target delay in ms (0 = disabled passthrough). Applies to every SIP leg."},
		{Name: "SIP_JITTER_BUFFER_MAX_MS", Group: "Media & codecs", Default: "300", Description: "Maximum depth of the SIP ingress jitter buffer in ms. Frames beyond this are dropped oldest-first to catch up after a stall."},
		{Name: "WS_JITTER_BUFFER_MS", Group: "Media & codecs", Default: "0", Description: "WebSocket ingress playout lead in ms (0 = disabled passthrough). Applies to every websocket leg and room WS participant. Non-zero also enables clock-drift compensation, which absorbs the producer/mixer rate difference during pauses instead of punching a 20ms hole in the mix. Size it to the transport's worst-case stall, not to the drift: 40-80 suits a healthy link, and every millisecond is added one-way latency."},
		{Name: "VOXLOCK_MODEL", Group: "Media & codecs", Default: "", Description: "Path to the VoxLock weights (voxlock.bin) for the voxlock filter. Empty, or a build without -tags voxlock or -tags cuda, leaves the filter off: legs that request it run unfiltered."},
		{Name: "VOXLOCK_INT8", Group: "Media & codecs", Default: "true", Description: "Run the voxlock filter's CPU calls with int8 weights, on CPUs with AVX2. Others use fp32."},
		{Name: "VOXLOCK_FRAME_MS", Group: "Media & codecs", Default: "16", Description: "Audio per voxlock pass, a multiple of 8 from 8 to 80. Longer frames cost less per call and add their length to the leg's latency. Any other value leaves the filter off."},
		{Name: "VOXLOCK_GPU", Group: "Media & codecs", Default: "auto", Description: "auto runs voxlock calls on an NVIDIA GPU when the binary was built with -tags cuda and the host has one; off keeps them on the CPU."},
		{Name: "VOXLOCK_GPU_DEVICE", Group: "Media & codecs", Default: "0", Description: "Ordinal of the GPU voxlock uses."},
		{Name: "VOXLOCK_GPU_MAX_CALLS", Group: "Media & codecs", Default: "64", Description: "Calls the GPU takes at once; calls beyond it run on the CPU."},
		{Name: "VOXLOCK_PLAYOUT_MS", Group: "Media & codecs", Default: "80", Description: "How far behind the mixer plays a leg running voxlock, 0 to 500 ms. A pass held up by a busy GPU for less than this costs no audio and no lasting latency; the leg reads through what piled up and the lead refills. 0 plays the leg as soon as it is processed, so a late pass leaves a gap. The delay is constant: this plus VOXLOCK_FRAME_MS plus 24 ms. Any other value leaves the filter off."},
		{Name: "COMFORT_NOISE_ENABLED", Group: "Media & codecs", Default: "true", Description: "Inject low-level comfort noise (~-75 dBFS) into otherwise silent mixer frames."},
		{Name: "SIP_SDP_STRICT_MLINE_ANSWER", Group: "SIP", Default: "false", Description: "Emit a port-0 placeholder for every offered m= section we do not accept, so answers carry the same m-line count and order as the offer (RFC 3264 §6). Gated separately from multi-stream because it changes the SDP single-stream calls emit whenever a peer offers a section we don't handle, such as video."},
		{Name: "SIP_SRTP", Group: "SIP", Default: "optional", Description: "SDES-SRTP (RFC 4568) policy for classic SIP legs. optional: an offer on RTP/SAVP with a supported a=crypto suite is answered with SRTP and a plain offer with plain RTP; outbound calls offer SRTP only when the leg sets srtp. required: every audio stream must be SRTP; plain-RTP offers are rejected with 488 and every outbound call offers SRTP. disabled: plain RTP only; SRTP offers are rejected with 488. Answers accept AES_CM_128_HMAC_SHA1_80/_32, AES_256_CM_HMAC_SHA1_80/_32 and AEAD_AES_128/256_GCM; offers carry AES_CM_128_HMAC_SHA1_80 and _32. The keys travel in the SDP, so pair SRTP with SIP over TLS. DTLS-SRTP is not accepted on classic SIP legs. The policy applies to a real-time text section the same way, with keys of its own; an outbound SRTP call with rtt offers text on RTP/SAVP too. A trunk created with its own srtp replaces this setting, stricter or looser, for calls through that trunk in both directions."},
		{Name: "SIP_RTCP", Group: "SIP", Default: "true", Description: "Send RTCP (RFC 3550) on SIP audio streams: a sender or receiver report with SDES CNAME every 5 s (randomised ±50%), and a BYE when the stream closes. Reports go only where offer/answer settled on a=rtcp-mux (RFC 5761), so a peer that does not multiplex RTCP onto the RTP port gets none. On an SRTP call they are sent as SRTCP. The peer's reports on our stream fill quality.outbound on leg.disconnected. Incoming RTCP is read whatever this is set to."},
		{Name: "SIP_REFER_AUTO_DIAL", Group: "SIP", Default: "false", Description: "When true, accept incoming SIP REFER requests and automatically originate the transferred call. Default-deny: stays off unless the SIP edge is locked down (IP allow-lists, digest auth) because auto-dialing arbitrary Refer-To URIs is a classic toll-fraud vector. Outbound transfers initiated via the REST API are unaffected by this flag."},
		{Name: "SIP_TCP_ENABLED", Group: "SIP", Default: "false", Description: "Listen for SIP over TCP on SIP_PORT alongside the UDP listener. Recommended with SIPREC: a recording session's INVITE carries the metadata document alongside the SDP and is larger than RFC 3261 section 18.1.1 allows over UDP."},
		{Name: "SIPREC_ENABLED", Group: "SIPREC", Default: "false", Description: "Accept inbound SIPREC recording sessions (RFC 7866), where an SBC or PBX forks a call's media to this server. Off by default: when off, an INVITE carrying Require: siprec is rejected with 420 Bad Extension and one that only hints at SIPREC with 488."},
		{Name: "SIPREC_AUTO_ANSWER", Group: "SIPREC", Default: "true", Description: "Answer an inbound recording session immediately instead of parking it until POST /v1/legs/{id}/answer. A session recording client does not wait for an application decision, so leaving this on is usually correct; turn it off to gate sessions from a controller."},
		{Name: "SIPREC_MAX_STREAMS", Group: "SIPREC", Default: "8", Description: "Maximum number of m=audio sections accepted on one recording session. A session offering more is rejected with 486, bounding the RTP ports and goroutines a single peer can claim."},
		{Name: "SIPREC_METADATA_MAX_BYTES", Group: "SIPREC", Default: "65536", Description: "Maximum size of the rs-metadata XML document in a SIPREC INVITE. A larger document is rejected with 413 rather than parsed."},
		{Name: "SIPREC_SRC_ENABLED", Group: "SIPREC", Default: "false", Description: "Allow POST /v1/rooms/{id}/siprec to originate outbound recording sessions, forking a room's participants to an external session recording server. Off by default: it lets an API caller stream a room's audio to an arbitrary SIP destination."},
		{Name: "SIPREC_AUTO_RECORD", Group: "SIPREC", Default: "false", Description: "Start multi-channel recording automatically when a SIPREC session is accepted, one channel per recorded participant. When false, recording is driven through the usual /v1/legs/{id}/record endpoint."},
		{Name: "SIPREC_ROOM_MODE", Group: "SIPREC", Default: "none", Description: "Where a recording session's audio streams are mixed. \"none\" attaches nothing and leaves placement to the stream API; \"per_session\" creates a room named siprec-<legID> and attaches every stream, which is what makes live STT and agents apply to a recorded call; \"fixed\" attaches every session's streams into SIPREC_ROOM_ID."},
		{Name: "SIPREC_ROOM_ID", Group: "SIPREC", Default: "", Description: "Room every recording session's streams join when SIPREC_ROOM_MODE=fixed. Ignored in the other modes."},
		{Name: "MOQ_ENABLED", Group: "MoQ", Default: "false", Description: "Enable the experimental MoQ (Media over QUIC) inbound leg endpoint at CONNECT /v1/legs/moq over WebTransport/HTTP/3. PoC quality, speaks IETF moq-transport draft-22 (WebTransport protocol moqt-22). When enabled, both MOQ_TLS_CERT_FILE and MOQ_TLS_KEY_FILE must be set."},
		{Name: "MOQ_LISTEN_ADDR", Group: "MoQ", Default: ":8443", Description: "UDP address for the HTTP/3 listener that backs the MoQ leg. Independent of HTTP_ADDR — TCP/:8080 and UDP/:8443 can run side-by-side."},
		{Name: "MOQ_TLS_CERT_FILE", Group: "MoQ", Default: "", Description: "Path to the TLS certificate used by the HTTP/3 listener. Required when MOQ_ENABLED=true."},
		{Name: "MOQ_TLS_KEY_FILE", Group: "MoQ", Default: "", Description: "Path to the TLS private key used by the HTTP/3 listener. Required when MOQ_ENABLED=true."},
		{Name: "MOQ_OPUS_BITRATE", Group: "MoQ", Default: "24000", Description: "Target bitrate (bps) for the Opus encoder feeding the MoQ leg's mix track. Must be in 6000..510000."},
		{Name: "LIVEKIT_ENABLED", Group: "LiveKit", Default: "false", Description: "Enable the livekit_room leg type at POST /v1/legs (type=livekit_room). Lets VoiceBlender join a LiveKit room as a participant and bridge audio between SIP and LiveKit. Speaks the LiveKit signaling protocol directly via livekit/protocol protobufs over the existing pion stack — no LiveKit SDK is used."},
		{Name: "LIVEKIT_URL", Group: "LiveKit", Default: "", Description: "Default LiveKit server endpoint (wss://...). Required when LIVEKIT_ENABLED=true unless every request supplies livekit.url. Overridable per-request."},
		{Name: "LIVEKIT_OPUS_BITRATE", Group: "LiveKit", Default: "24000", Description: "Target bitrate (bps) for the Opus encoder publishing audio into LiveKit. Must be in 6000..510000. Overridable per-request via livekit.opus_bitrate."},
		{Name: "LIVEKIT_TOKEN_SIGNING_ENABLED", Group: "LiveKit", Default: "false", Description: "Opt-in: when true, callers may omit livekit.token and instead pass {room,identity,permissions}; VoiceBlender mints the JWT itself. Security caveat: enabling this stores the LiveKit API secret (a high-privilege credential) in VoiceBlender. Keep off in multi-tenant deployments."},
		{Name: "LIVEKIT_API_KEY", Group: "LiveKit", Default: "", Description: "LiveKit API key used to sign minted JWTs. Required only when LIVEKIT_TOKEN_SIGNING_ENABLED=true."},
		{Name: "LIVEKIT_API_SECRET", Group: "LiveKit", Default: "", Description: "LiveKit API secret used to sign minted JWTs. Required only when LIVEKIT_TOKEN_SIGNING_ENABLED=true. Treat as a high-value secret; redact in logs."},
		{Name: "LIVEKIT_DEFAULT_TOKEN_TTL", Group: "LiveKit", Default: "6h", Description: "Default TTL applied to minted JWTs when the request omits livekit.token_ttl. Go duration string. LiveKit recommends ≤ 6 hours."},
	}
	order := map[string]int{}
	for i, g := range configGroups {
		order[g] = i
	}
	for _, v := range vars {
		if _, ok := order[v.Group]; !ok {
			fmt.Fprintf(os.Stderr, "config var %s: group %q is not in configGroups\n", v.Name, v.Group)
			os.Exit(1)
		}
	}
	sort.SliceStable(vars, func(i, j int) bool { return order[vars[i].Group] < order[vars[j].Group] })
	s := newSeq()
	for _, v := range vars {
		s.add(newMap().set("name", v.Name).set("group", v.Group).set("default", v.Default).set("description", v.Description))
	}
	return s
}

// ── Path generation ─────────────────────────────────────────────────────

func buildPaths(routes []api.RouteMeta) *omap {
	paths := newMap()

	// Group routes by path to support multiple methods on the same path.
	type pathEntry struct {
		path    string
		methods []*api.RouteMeta
	}
	pathOrder := []string{}
	pathMap := map[string]*[]*api.RouteMeta{}
	for i := range routes {
		r := &routes[i]
		if pathMap[r.Path] == nil {
			pathOrder = append(pathOrder, r.Path)
			methods := []*api.RouteMeta{}
			pathMap[r.Path] = &methods
		}
		*pathMap[r.Path] = append(*pathMap[r.Path], r)
	}

	for _, path := range pathOrder {
		methods := *pathMap[path]
		pathItem := newMap()

		// Add shared path-level parameters.
		params := extractPathParams(path)
		if len(params) > 0 {
			paramSeq := newSeq()
			for _, p := range params {
				paramSeq.add(paramRefForPath(p, path))
			}
			pathItem.set("parameters", paramSeq)
		}

		for _, r := range methods {
			op := buildOperation(r)
			key, actual := openapiMethodKey(r.Method)
			if actual != "" {
				op.set("x-actual-method", actual)
			}
			pathItem.set(key, op)
		}

		paths.set(path, pathItem)
	}

	return paths
}

func paramRefForPath(name, path string) *omap {
	switch name {
	case "id":
		if strings.HasPrefix(path, "/rooms") {
			return newMap().set("$ref", "#/components/parameters/RoomId")
		}
		return newMap().set("$ref", "#/components/parameters/LegId")
	case "playbackID":
		return newMap().set("$ref", "#/components/parameters/PlaybackId")
	case "legID":
		return newMap().set("name", "legID").set("in", "path").set("required", true).
			set("schema", newMap().set("type", "string")).set("description", "Leg ID")
	}
	return newMap().set("name", name).set("in", "path").set("required", true).
		set("schema", newMap().set("type", "string"))
}

func extractPathParams(path string) []string {
	var params []string
	for _, seg := range strings.Split(path, "/") {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			params = append(params, seg[1:len(seg)-1])
		}
	}
	return params
}

// openapiMethodKey maps a chi HTTP method to the path-item key emitted in
// openapi.yaml. OpenAPI 3.1 only defines get/put/post/delete/options/head/
// patch/trace. Non-standard methods (notably CONNECT, used by the MoQ
// WebTransport endpoint) are emitted under "post" with an x-actual-method
// extension so downstream tooling (the website docs generator,
// Swagger UI, Redoc) still picks them up. Returns (key, actualMethod) —
// actualMethod is non-empty only when a translation occurred.
func openapiMethodKey(method string) (string, string) {
	lower := strings.ToLower(method)
	switch lower {
	case "get", "put", "post", "delete", "options", "head", "patch", "trace":
		return lower, ""
	default:
		return "post", strings.ToUpper(method)
	}
}

func buildOperation(r *api.RouteMeta) *omap {
	op := newMap()
	op.set("operationId", r.OperationID)
	op.set("summary", r.Summary)
	if r.Description != "" {
		op.set("description", foldDescription(r.Description))
	}
	if len(r.Tags) > 0 {
		tags := newSeq()
		for _, t := range r.Tags {
			tags.add(t)
		}
		op.set("tags", tags)
	}
	if r.Section != "" {
		op.set("x-section", r.Section)
	}

	// Request body.
	if r.RequestType != nil {
		rt := reflect.TypeOf(r.RequestType)
		if rt.Kind() == reflect.Ptr {
			rt = rt.Elem()
		}
		registerSchema(rt)
		reqBody := newMap()
		if !r.OptionalBody {
			reqBody.set("required", true)
		}
		reqBody.set("content", newMap().set("application/json",
			newMap().set("schema", schemaRef(rt.Name()))))
		op.set("requestBody", reqBody)
	}

	// Responses.
	responses := newMap()
	codes := sortedCodes(r.Responses)
	for _, code := range codes {
		resp := r.Responses[code]
		respObj := newMap().set("description", resp.Description)
		if resp.Type != nil {
			rt := reflect.TypeOf(resp.Type)
			var schemaNode *omap
			if rt.Kind() == reflect.Slice {
				elem := rt.Elem()
				if elem.Kind() == reflect.Struct && elem.Name() != "" {
					registerSchema(elem)
					schemaNode = newMap().set("type", "array").set("items", schemaRef(elem.Name()))
				}
			} else if rt.Kind() == reflect.Struct {
				registerSchema(rt)
				schemaNode = schemaRef(rt.Name())
			}
			if schemaNode != nil {
				respObj.set("content", newMap().set("application/json",
					newMap().set("schema", schemaNode)))
			}
		} else if resp.NoBody {
			// Caller explicitly opted out of a body (e.g. protocol upgrade).
		} else if code >= 400 {
			// Error responses.
			respObj.set("content", newMap().set("application/json",
				newMap().set("schema", schemaRef("Error"))))
		} else if code == 200 || code == 201 {
			// Status responses for endpoints without a typed response.
			respObj.set("content", newMap().set("application/json",
				newMap().set("schema", schemaRef("StatusResponse"))))
		}
		responses.setQuotedKey(fmt.Sprintf("%d", code), respObj)
	}
	op.set("responses", responses)

	return op
}

func foldDescription(s string) *yaml.Node {
	return &yaml.Node{
		Kind:  yaml.ScalarNode,
		Value: s,
		Tag:   "!!str",
		Style: yaml.FlowStyle,
	}
}

func sortedCodes(m map[int]api.ResponseMeta) []int {
	codes := make([]int, 0, len(m))
	for c := range m {
		codes = append(codes, c)
	}
	sort.Ints(codes)
	return codes
}

// ── Webhook generation ──────────────────────────────────────────────────

// allWebhookEvents is a thin alias for api.EventsMetadata() so the rest of
// this generator can keep its local types. The single source of truth for
// the event list lives in internal/api/vsi_meta.go and is shared with
// cmd/asyncapi-gen.
func allWebhookEvents() []api.EventMeta {
	return api.EventsMetadata()
}

func buildWebhookEventType() *omap {
	s := newMap().set("type", "string")
	enumSeq := newSeq()
	for _, wh := range allWebhookEvents() {
		enumSeq.add(string(wh.Type))
	}
	s.set("enum", enumSeq)
	return s
}

func buildWebhooks() *omap {
	webhooks := newMap()
	for _, wh := range allWebhookEvents() {
		evtType := string(wh.Type)
		// Build inline properties from the data struct (flattened, including embedded).
		inlineProps := newMap()
		flattenDataFields(wh.DataType, inlineProps, evtType)

		allOfSeq := newSeq()
		allOfSeq.add(schemaRef("WebhookEvent"))
		if len(inlineProps.node.Content) > 0 {
			allOfSeq.add(newMap().set("properties", inlineProps))
		}

		webhooks.set(evtType, newMap().set("post",
			newMap().set("summary", wh.Summary).
				set("requestBody", newMap().set("content",
					newMap().set("application/json",
						newMap().set("schema", newMap().set("allOf", allOfSeq)))))))
	}
	return webhooks
}

// flattenDataFields extracts all JSON-tagged fields from a struct type,
// recursing into embedded structs, and adds them to the omap as simple
// type definitions (for the inline webhook schema). evtType is the event
// type string (e.g. "leg.ringing") used to look up field descriptions.
func flattenDataFields(t reflect.Type, props *omap, evtType string) {
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		if f.Anonymous {
			flattenDataFields(f.Type, props, evtType)
			continue
		}
		jsonName, _ := parseJSONTag(f)
		if jsonName == "-" {
			continue
		}
		ft := f.Type
		if ft.Kind() == reflect.Ptr {
			ft = ft.Elem()
		}
		switch ft.Kind() {
		case reflect.Struct:
			// For nested structs in webhook data (like cdr, quality),
			// generate inline schema.
			schema := webhookNestedSchema(ft, f.Type.Kind() == reflect.Ptr, jsonName)
			// Add top-level description for special fields.
			if jsonName == "quality" {
				insertDescription(schema, api.QualityDescription)
			}
			props.set(jsonName, schema)
		default:
			schema := goTypeToSchema(ft)
			// Apply webhook field description if available.
			descKey := evtType + "." + jsonName
			if desc, ok := webhookFieldDescs[descKey]; ok {
				schema.set("description", desc)
			}
			props.set(jsonName, schema)
		}
	}
}

// webhookNestedSchema builds an inline object schema for nested structs
// in webhook event data (e.g. cdr, quality).
// parentFieldName is the JSON name of the parent field (e.g. "cdr").
func webhookNestedSchema(t reflect.Type, nullable bool, parentFieldName string) *omap {
	schema := newMap()
	if nullable {
		schema.set("type", newSeq().add("object").add("null"))
	} else {
		schema.set("type", "object")
	}
	requiredSeq := newSeq()
	hasRequired := false
	props := newMap()
	typeName := t.Name()
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		jsonName, omit := parseJSONTag(f)
		if jsonName == "-" {
			continue
		}
		var fieldSchema *omap
		if ft := f.Type; ft.Kind() == reflect.Ptr && ft.Elem().Kind() == reflect.Struct {
			fieldSchema = webhookNestedSchema(ft.Elem(), true, jsonName)
		} else {
			fieldSchema = goTypeToSchema(f.Type)
		}
		// Apply nested field description if available.
		descKey := typeName + "." + jsonName
		if desc, ok := webhookNestedFieldDescs[descKey]; ok {
			fieldSchema.set("description", desc)
		}
		props.set(jsonName, fieldSchema)
		if !omit {
			requiredSeq.add(jsonName)
			hasRequired = true
		}
	}
	schema.set("properties", props)
	if hasRequired {
		schema.set("required", requiredSeq)
	}
	return schema
}

// ── Main ────────────────────────────────────────────────────────────────

func main() {
	// Load enrichment data from api package.
	schemaEnrichments = api.SchemaEnrichments()
	webhookFieldDescs = api.WebhookFieldDescriptions()
	webhookNestedFieldDescs = api.WebhookNestedFieldDescriptions()

	routes := api.RoutesMetadata()
	if problems := append(api.SectionProblems(), api.TagGroupProblems()...); len(problems) > 0 {
		fmt.Fprintln(os.Stderr, strings.Join(problems, "\n"))
		os.Exit(1)
	}

	// Pre-register core schemas that aren't derived from route types.
	schemaRegistry["Error"] = newMap().set("type", "object").
		set("properties", newMap().
			set("instance_id", newMap().set("type", "string").set("description", "Instance identifier")).
			set("error", newMap().set("type", "string").set("description", "Error message"))).
		set("required", newSeq().add("error"))

	schemaRegistry["StatusResponse"] = newMap().set("type", "object").
		set("properties", newMap().
			set("instance_id", newMap().set("type", "string").set("description", "Instance identifier")).
			set("status", newMap().set("type", "string"))).
		set("required", newSeq().add("status"))

	schemaRegistry["WebhookEvent"] = newMap().set("type", "object").
		set("description", "Event envelope delivered via HTTP POST to registered webhook URLs. "+
			"Event-specific fields are flattened into the top-level object (no \"data\" wrapper). "+
			"Includes X-Signature-256 header when a secret is configured, and an X-Event-Id header "+
			"equal to the event_id field.").
		set("properties", newMap().
			set("type", schemaRef("WebhookEventType")).
			set("timestamp", newMap().set("type", "string").set("format", "date-time")).
			set("event_id", newMap().set("type", "string").set("format", "uuid").
				set("description", "Stable per-event idempotency key; identical across delivery retries and across all subscribers of the event.")).
			set("instance_id", newMap().set("type", "string").set("description", "Instance identifier")).
			set("custom_data", newMap().set("description",
				"Opaque application JSON attached to the event's leg via custom_data at leg creation, "+
					"answer, ring or early-media. Any JSON value. Absent when the leg has none."))).
		set("required", newSeq().add("type").add("timestamp"))

	schemaRegistry["WebhookEventType"] = buildWebhookEventType()

	schemaRegistry["ICECandidateInit"] = newMap().set("type", "object").
		set("properties", newMap().
			set("candidate", newMap().set("type", "string").set("description", "ICE candidate string")).
			set("sdpMid", newMap().set("type", "string").set("description", "Media stream identification tag")).
			set("sdpMLineIndex", newMap().set("type", "integer").set("description", "Index of the media description"))).
		set("required", newSeq().add("candidate"))

	// Build paths — this triggers schema registration for request/response types.
	pathsNode := buildPaths(routes)

	// Add observability paths (static, not driven by route metadata).
	addObservabilityPaths(pathsNode)

	// Build the top-level document.
	doc := newMap()
	doc.set("openapi", "3.1.0")

	// Info.
	info := newMap()
	info.set("title", "VoiceBlender API")
	info.set("description", "VoiceBlender bridges SIP and WebRTC voice calls with multi-party audio "+
		"mixing, real-time speech-to-text, text-to-speech, AI agent integration, "+
		"recording, and webhook-based event delivery.\n")
	info.set("x-config-vars", configVars())
	info.set("version", "1.0.0")
	info.set("license", newMap().set("name", "MIT").set("identifier", "MIT"))
	doc.set("info", info)

	// Servers.
	servers := newSeq().add(newMap().
		set("url", "{scheme}://{host}/v1").
		set("description", "VoiceBlender instance (HTTP_ADDR)").
		set("variables", newMap().
			set("scheme", newMap().set("default", "http").set("enum", newSeq().add("http").add("https"))).
			set("host", newMap().set("default", "localhost:8080").set("description", "Host and port of the REST API"))))
	doc.set("servers", servers)

	// Tags.
	doc.set("tags", buildTags(pathsNode))
	doc.set("x-tagGroups", buildTagGroups(collectOperationTags(pathsNode)))

	// Paths.
	doc.set("paths", pathsNode)

	// Webhooks are built before the components block: a webhook payload that
	// carries a named struct (OfferedCodec, SIPRECStream, STTWord,
	// ParticipantInfo, …) emits a $ref and registers that type in
	// schemaRegistry, and buildSchemas snapshots the registry. Building them
	// the other way round leaves those refs pointing at schemas that were
	// registered too late to be emitted. The document key order is unchanged.
	webhooks := buildWebhooks()

	// Components.
	components := newMap()
	components.set("parameters", buildParameters())
	components.set("responses", buildResponses())
	components.set("schemas", buildSchemas())
	doc.set("components", components)

	// Webhooks.
	doc.set("webhooks", webhooks)

	// Write output.
	out, err := yaml.Marshal(&doc.node)
	if err != nil {
		fmt.Fprintf(os.Stderr, "yaml marshal: %v\n", err)
		os.Exit(1)
	}

	outPath := "openapi.yaml"
	// When run via go generate from internal/api/, write to repo root.
	if _, err := os.Stat("../../openapi.yaml"); err == nil {
		outPath = "../../openapi.yaml"
	} else if _, err := os.Stat("openapi.yaml"); err != nil {
		// Try repo root relative to where we are.
		outPath = "../../openapi.yaml"
	}

	if err := os.WriteFile(outPath, out, 0644); err != nil {
		fmt.Fprintf(os.Stderr, "write %s: %v\n", outPath, err)
		os.Exit(1)
	}
	fmt.Printf("Generated %s (%d bytes)\n", outPath, len(out))
}

// buildTags derives the root-level tags list from the tags the operations
// actually carry, in first-appearance order, so it can never drift from the
// paths block the way a hand-maintained list does.
func buildTags(paths *omap) *seq {
	descs := api.TagDescriptions()

	tags := newSeq()
	seen := map[string]bool{}
	var missing []string
	for _, name := range collectOperationTags(paths) {
		if seen[name] {
			continue
		}
		seen[name] = true
		desc, ok := descs[name]
		if !ok {
			missing = append(missing, name)
			continue
		}
		tag := newMap().set("name", name).set("description", desc)
		if secs := api.TagSections()[name]; len(secs) > 0 {
			list := newSeq()
			for _, sec := range secs {
				list.add(newMap().set("name", sec.Name).set("description", sec.Description))
			}
			tag.set("x-sections", list)
		}
		tags.add(tag)
	}

	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "tag %q used by an operation but has no entry in api.TagDescriptions()\n",
			strings.Join(missing, `", "`))
		os.Exit(1)
	}

	return tags
}

// buildTagGroups emits api.TagGroups() as x-tagGroups, keeping only the tags
// this spec declares.
func buildTagGroups(declared []string) *seq {
	has := map[string]bool{}
	for _, name := range declared {
		has[name] = true
	}
	groups := newSeq()
	for _, g := range api.TagGroups() {
		members := newSeq()
		for _, tag := range g.Tags {
			if has[tag] {
				members.add(tag)
			}
		}
		if len(members.node.Content) > 0 {
			groups.add(newMap().set("name", g.Name).set("tags", members))
		}
	}
	return groups
}

// collectOperationTags walks the built paths node and returns every tag named
// by an operation, in document order (duplicates included).
func collectOperationTags(paths *omap) []string {
	var out []string
	for i := 0; i+1 < len(paths.node.Content); i += 2 {
		pathItem := paths.node.Content[i+1]
		for j := 0; j+1 < len(pathItem.Content); j += 2 {
			if !isMethodKey(pathItem.Content[j].Value) {
				continue
			}
			op := pathItem.Content[j+1]
			for k := 0; k+1 < len(op.Content); k += 2 {
				if op.Content[k].Value != "tags" {
					continue
				}
				for _, t := range op.Content[k+1].Content {
					out = append(out, t.Value)
				}
			}
		}
	}
	return out
}

func isMethodKey(key string) bool {
	switch key {
	case "get", "put", "post", "delete", "options", "head", "patch", "trace":
		return true
	}
	return false
}

func buildParameters() *omap {
	return newMap().
		set("LegId", newMap().set("name", "id").set("in", "path").set("required", true).
			set("schema", newMap().set("type", "string")).set("description", "Leg ID")).
		set("RoomId", newMap().set("name", "id").set("in", "path").set("required", true).
			set("schema", newMap().set("type", "string")).set("description", "Room ID")).
		set("PlaybackId", newMap().set("name", "playbackID").set("in", "path").set("required", true).
			set("schema", newMap().set("type", "string")).set("description", "Playback ID"))
}

func buildResponses() *omap {
	return newMap().
		set("LegNotFound", newMap().set("description", "Leg not found").
			set("content", newMap().set("application/json",
				newMap().set("schema", schemaRef("Error"))))).
		set("RoomNotFound", newMap().set("description", "Room not found").
			set("content", newMap().set("application/json",
				newMap().set("schema", schemaRef("Error")))))
}

func buildSchemas() *omap {
	schemas := newMap()

	// Emit schemas in a deterministic order.
	// Core resources first, then requests, then responses, then webhook types.
	order := []string{
		"LegView", "RoomView", "Error", "StatusResponse",
	}

	// Collect request types.
	requestTypes := []string{}
	responseTypes := []string{}
	webhookTypes := []string{"WebhookEvent", "WebhookEventType", "ICECandidateInit"}

	for name := range schemaRegistry {
		found := false
		for _, o := range order {
			if name == o {
				found = true
				break
			}
		}
		for _, o := range webhookTypes {
			if name == o {
				found = true
				break
			}
		}
		if found {
			continue
		}
		if strings.HasSuffix(name, "Request") {
			requestTypes = append(requestTypes, name)
		} else {
			responseTypes = append(responseTypes, name)
		}
	}
	sort.Strings(requestTypes)
	sort.Strings(responseTypes)

	order = append(order, requestTypes...)
	order = append(order, responseTypes...)
	order = append(order, webhookTypes...)

	for _, name := range order {
		schema, ok := schemaRegistry[name]
		if !ok {
			continue
		}

		// Rename schema names to match existing OpenAPI spec naming conventions.
		displayName := schemaDisplayName(name)
		schemas.set(displayName, schema)
	}

	return schemas
}

// schemaDisplayName maps Go type names to OpenAPI schema names matching
// the existing spec naming conventions.
func schemaDisplayName(goName string) string {
	nameMap := map[string]string{
		"LegView":                "Leg",
		"RoomView":               "Room",
		"CreateLegRequest":       "CreateLegRequest",
		"SIPAuth":                "SIPAuth",
		"CreateRoomRequest":      "RoomCreateRequest",
		"AddLegRequest":          "AddLegRequest",
		"PlaybackRequest":        "PlaybackRequest",
		"VolumeRequest":          "VolumeRequest",
		"DTMFRequest":            "DTMFRequest",
		"TTSRequest":             "TTSRequest",
		"STTRequest":             "STTRequest",
		"RecordRequest":          "RecordingRequest",
		"ElevenLabsAgentRequest": "ElevenLabsAgentRequest",
		"VAPIAgentRequest":       "VAPIAgentRequest",
		"PipecatAgentRequest":    "PipecatAgentRequest",
		"DeepgramAgentRequest":   "DeepgramAgentRequest",
		"AgentMessageRequest":    "AgentMessageRequest",
		"WebRTCOfferRequest":     "WebRTCOfferRequest",
	}
	if display, ok := nameMap[goName]; ok {
		return display
	}
	return goName
}

func addObservabilityPaths(paths *omap) {
	// /metrics (outside /v1 prefix)
	paths.set("/metrics", newMap().set("get",
		newMap().set("operationId", "getMetrics").
			set("summary", "Prometheus metrics").
			set("description", "Returns Prometheus-format metrics (text/plain exposition format). "+
				"Includes VoiceBlender-specific metrics and standard Go runtime metrics.\n").
			set("tags", newSeq().add("Observability")).
			set("responses", newMap().setQuotedKey("200",
				newMap().set("description", "Prometheus text exposition format").
					set("content", newMap().set("text/plain",
						newMap().set("schema", newMap().set("type", "string"))))))))

	// /health/* (outside /v1 prefix). Both return InstanceStatus, which the
	// /drain routes already put in components.
	statusBody := func(desc string) *omap {
		return newMap().set("description", desc).
			set("content", newMap().set("application/json",
				newMap().set("schema", schemaRef("InstanceStatus"))))
	}
	paths.set("/health/live", newMap().set("get",
		newMap().set("operationId", "getHealthLive").
			set("summary", "Liveness probe").
			set("description", "Returns 200 while the process is serving, draining included, and 503 once the ordered "+
				"shutdown has started. Use it as a Kubernetes livenessProbe: it must not fail during a drain, or the pod "+
				"is restarted with calls still up. The body reports the current status.\n").
			set("tags", newSeq().add("Observability")).
			set("responses", newMap().
				setQuotedKey("200", statusBody("Process is serving (status starting, ready, draining or drained)")).
				setQuotedKey("503", statusBody("Ordered shutdown in progress (status stopping)")))))
	paths.set("/health/ready", newMap().set("get",
		newMap().set("operationId", "getHealthReady").
			set("summary", "Readiness probe").
			set("description", "Returns 200 only while the instance takes new calls (status `ready`) and 503 otherwise, "+
				"with `Retry-After` while draining or stopping. Use it as a readinessProbe or load-balancer health check "+
				"to take a draining instance out of rotation. The body reports the current status.\n").
			set("tags", newSeq().add("Observability")).
			set("responses", newMap().
				setQuotedKey("200", statusBody("Accepting new calls")).
				setQuotedKey("503", statusBody("Not accepting new calls (starting, draining, drained or stopping)")))))

	// /debug/pprof/ endpoints
	paths.set("/debug/pprof/", newMap().set("get",
		newMap().set("operationId", "pprofIndex").
			set("summary", "pprof index").
			set("description", "Index of available Go runtime profiles. Only available when built with `-tags pprof` (e.g. `go build -tags pprof ./...`).\n").
			set("tags", newSeq().add("Observability")).
			set("responses", newMap().setQuotedKey("200",
				newMap().set("description", "HTML index page listing available profiles").
					set("content", newMap().set("text/html",
						newMap().set("schema", newMap().set("type", "string"))))))))

	paths.set("/debug/pprof/profile", newMap().set("get",
		newMap().set("operationId", "pprofCPU").
			set("summary", "CPU profile").
			set("description", "30-second CPU profile (duration configurable via ?seconds= query param). Only available when built with `-tags pprof`.\n").
			set("tags", newSeq().add("Observability")).
			set("parameters", newSeq().add(
				newMap().set("name", "seconds").set("in", "query").
					set("schema", newMap().set("type", "integer").set("default", 30)).
					set("description", "Profile duration in seconds"))).
			set("responses", newMap().setQuotedKey("200",
				newMap().set("description", "pprof binary profile").
					set("content", newMap().set("application/octet-stream",
						newMap().set("schema", newMap().set("type", "string").set("format", "binary"))))))))

	paths.set("/debug/pprof/heap", newMap().set("get",
		newMap().set("operationId", "pprofHeap").
			set("summary", "Heap memory profile").
			set("description", "Heap memory snapshot. Only available when built with `-tags pprof`.\n").
			set("tags", newSeq().add("Observability")).
			set("responses", newMap().setQuotedKey("200",
				newMap().set("description", "pprof binary profile").
					set("content", newMap().set("application/octet-stream",
						newMap().set("schema", newMap().set("type", "string").set("format", "binary"))))))))

	paths.set("/debug/pprof/goroutine", newMap().set("get",
		newMap().set("operationId", "pprofGoroutine").
			set("summary", "Goroutine stack traces").
			set("description", "All goroutine stack traces. Only available when built with `-tags pprof`.\n").
			set("tags", newSeq().add("Observability")).
			set("responses", newMap().setQuotedKey("200",
				newMap().set("description", "pprof binary profile").
					set("content", newMap().set("application/octet-stream",
						newMap().set("schema", newMap().set("type", "string").set("format", "binary"))))))))
}
