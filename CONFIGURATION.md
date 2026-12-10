# Configuration

All VoiceBlender configuration is via environment variables. See
[voiceblender.env.example](voiceblender.env.example) for a ready-to-edit file with every
variable and its default.

Full documentation, guides and API reference: <https://voiceblender.org/docs/>

| Variable | Default | Description |
|----------|---------|-------------|
| `INSTANCE_ID` | *(auto-generated UUID)* | Instance identifier, included in API responses and webhooks |
| `HTTP_ADDR` | `:8080` | REST API listen address |
| `ALLOWED_IPS` | _(empty = allow all)_ | Comma-separated allowlist of IPs and CIDR ranges (IPv4 and IPv6, in any mix) gating **every** HTTP endpoint, including the `/v1/vsi` event WebSocket, `/v1/legs/websocket`, the `/v1/legs/moq` WebTransport endpoint, `/metrics`, and pprof. Empty or unset disables the check. Whitespace around entries is trimmed; bare addresses are treated as host routes (`/32` for v4, `/128` for v6); malformed entries fail server startup. Only `X-Forwarded-For` is consulted as a proxy header (see `TRUST_PROXY_HEADERS`); `X-Real-IP` and RFC 7239 `Forwarded` are ignored. Examples: `127.0.0.1`, `10.0.0.0/8,192.168.0.0/16`, `2001:db8::/32,::1`. |
| `TRUST_PROXY_HEADERS` | `false` | When `true`, the client IP used for the `ALLOWED_IPS` check is taken from the leftmost entry in `X-Forwarded-For` (falling back to the socket peer when the header is absent). When `false` (default), `X-Forwarded-For` is ignored and only the socket peer (`r.RemoteAddr`) is consulted. Enable only when VoiceBlender sits behind a trusted reverse proxy that unconditionally overwrites `X-Forwarded-For` — otherwise the header is client-spoofable. |
| `SHUTDOWN_TIMEOUT_SECONDS` | `8` | Upper bound on the ordered shutdown run on SIGTERM/SIGINT, at the end of a SIGUSR1 drain, or when a drain times out. Legs are hung up with reason `server_shutdown`, recordings finished and uploaded, BYEs and trunk unregisters sent, and queued webhooks and VSI events flushed; past the limit the process exits anyway. Keep it below the orchestrator's kill timeout (`docker stop` waits 10 s). Minimum `1`. See [Graceful shutdown and drain](#graceful-shutdown-and-drain). |
| `DRAIN_TIMEOUT_SECONDS` | `0` | Default time limit for a drain (SIGUSR1, or `POST /v1/drain` without `timeout_seconds`). If it passes before the instance is drained, the ordered shutdown runs and the process exits. `0` means no limit. |
| `DRAIN_EMPTY_GRACE_SECONDS` | `5` | How long a draining instance must have no legs before it counts as `drained`, so a call flow that hangs up one leg and dials the next is not cut off. `0` marks it drained as soon as the last leg ends. |
| `DRAIN_RETRY_AFTER_SECONDS` | `60` | `Retry-After` value on the `503` replies to new INVITEs, out-of-dialog OPTIONS, refused API creates and `/health/ready` while draining or shutting down. `0` omits the header. |
| `SIP_BIND_IP` | `127.0.0.1` | IPv4 address advertised in SDP/Contact/Via headers (and used as the listen address when `SIP_LISTEN_IP` is empty). Set to `0.0.0.0` for v4 wildcard, `::` for dual-stack on Linux when `bindv6only=0`. |
| `SIP_LISTEN_IP` | *(same as SIP_BIND_IP)* | UDP socket bind IP. Accepts `127.0.0.1`, `0.0.0.0`, `::`, or any literal v4/v6 address. |
| `SIP_BIND_IPV6` | *(empty = v4-only)* | IPv6 address advertised in SDP/Contact/Via for IPv6 calls. Set this for IPv6-only or dual-stack deployments. |
| `SIP_LISTEN_IPV6` | *(same as SIP_BIND_IPV6)* | Optional separate IPv6 socket bind address (e.g. when running with both `0.0.0.0` and a specific v6 literal). |
| `SIP_PORT` | `5060` | SIP listen port (UDP) |
| `SIP_TLS_PORT` | *(disabled)* | SIP-over-TLS listen port (typically `5061`). When set, `SIP_TLS_CERT` and `SIP_TLS_KEY` must also be provided. Required for WhatsApp Business Calling integration. Outbound calls over TLS advertise this port in their `Contact`, so the peer's in-dialog requests (ACK, BYE, re-INVITE) come back over TLS; without it a TLS call advertises the UDP port, and the peer's requests arrive over UDP. |
| `SIP_TLS_CERT` | | Path to PEM-encoded TLS certificate (e.g. `fullchain.pem`). Meta rejects self-signed certs — use a CA-signed cert matching a public FQDN. |
| `SIP_TLS_KEY` | | Path to PEM-encoded TLS private key (e.g. `privkey.pem`). |
| `SIP_TLS_CA_FILE` | *(system trust store only)* | Path to a PEM bundle of extra CA certificates trusted when **dialing** a remote peer over TLS (registrar, outbound proxy, carrier SBC). Added to the system roots, not a replacement. To trust a peer that presents a self-signed certificate, point this at that certificate. The name in the certificate is still checked, so a peer whose certificate has no SAN needs the per-trunk `tls_insecure_skip_verify` instead. Not a client certificate — VoiceBlender never presents one. |
| `SIP_TLS_INSECURE_SKIP_VERIFY` | `false` | When `true`, any certificate a remote peer presents on an outbound TLS dial is accepted without verification — every peer, server-wide. Prefer `SIP_TLS_CA_FILE`, or the per-trunk `tls_insecure_skip_verify` (`sip_register` or `ip_ip`), which scopes the exemption to one peer. Never affects the inbound TLS listener. |
| `SIP_DEBUG` | `false` | When `true`, log the full RFC 3261 wire form of every inbound and outbound SIP request and response. Very verbose — use only for troubleshooting. |
| `SIP_DOMAIN` | *(falls back to advertised IP)* | FQDN advertised in From, Contact and Via on outbound SIP signalling (classic trunks and WhatsApp). Two exceptions apply to the From host only: a call placed through a SIP trunk uses that trunk's AOR realm (when it has one), and a `from` given as a full SIP URI uses the host in that URI. Should match the SAN on `SIP_TLS_CERT` and any allowlist your carrier or Meta keeps. |
| `SIP_HOST` | `voiceblender` | SIP User-Agent name |
| `ICE_SERVERS` | `stun:stun.l.google.com:19302` | STUN/TURN URLs (comma-separated) |
| `WEBRTC_EXTERNAL_IPS` | *(empty)* | Comma-separated public IPs advertised as host ICE candidates (pion `SetNAT1To1IPs`). Set this when VoiceBlender runs behind NAT/Docker and the gathered host interface IPs aren't routable from the remote peer — otherwise WebRTC peers behind firewalls won't be able to reach VB. Supports IPv4 and IPv6 literals. The literal value `auto` performs STUN-based public-IP discovery at startup against the first reachable `ICE_SERVERS` entry; discovery failure is non-fatal and logs a warning. |
| `WEBRTC_ICE_DISCONNECTED_TIMEOUT` | `5s` | How long a WebRTC leg may receive nothing before it emits `leg.ice_interrupted` (Go duration). The leg stays up and the peer may restart ICE. |
| `WEBRTC_ICE_FAILED_TIMEOUT` | `25s` | How long after `leg.ice_interrupted` a WebRTC leg waits for connectivity to return, or for an ICE restart to complete, before it is torn down with reason `ice_failure` (Go duration). Lower it to release legs of vanished peers sooner. |
| `WEBRTC_OPUS_BITRATE` | `24000` | Target bitrate (bps) of the Opus encoder on WebRTC and WhatsApp legs. Must be in `6000..510000`; out-of-range values clamp. It is lowered to the `maxaveragebitrate` in the peer's SDP when that is smaller, and the coded audio bandwidth is capped to its `maxplaybackrate` (RFC 7587). |
| `RECORDING_DIR` | `/tmp/recordings` | Local recording output directory |
| `LOG_LEVEL` | `info` | Log level (`debug`, `info`, `warn`, `error`). Verbatim transcript text, DTMF digits and full event payloads are logged only at `debug`. |
| `WEBHOOK_URL` | | Default webhook URL for inbound calls |
| `WEBHOOK_SECRET` | | HMAC-SHA256 signing secret for the global webhook. Applied to events delivered to `WEBHOOK_URL`; per-leg/per-room webhooks set via the API can supply their own secret. |
| `CUSTOM_DATA_MAX_BYTES` | `1024` | Maximum size in bytes of a leg's `custom_data` JSON. The value is repeated on every event for that leg, so this caps webhook payload growth. `0` = unlimited. |
| `ELEVENLABS_API_KEY` | | API key for ElevenLabs TTS, STT, and Agent |
| `ELEVENLABS_BASE_URL` | `https://api.elevenlabs.io` | ElevenLabs API origin, used for TTS, STT and Agent (WebSocket URLs are derived from it). Set `https://api.eu.residency.elevenlabs.io` (or another data-residency host) for an isolated-region account, whose API key differs from the global one. |
| `ELEVENLABS_ENABLE_LOGGING` | `true` | `false` sends `enable_logging=false` (zero retention mode) on ElevenLabs TTS and STT requests. Zero retention is an ElevenLabs enterprise feature. The Agent API has no per-request equivalent; configure retention on the ElevenLabs agent itself. |
| `VAPI_API_KEY` | | API key for VAPI Agent provider |
| `VAPI_BASE_URL` | `https://api.vapi.ai` | VAPI API origin; calls are created at `<origin>/call`. The audio WebSocket is the `listenUrl` VAPI returns for each call, so it does not follow this setting. Point it at a proxy or a mock VAPI for testing. |
| `DEEPGRAM_API_KEY` | | API key for Deepgram STT, TTS and Voice Agent |
| `DEEPGRAM_BASE_URL` | `https://api.deepgram.com` | Deepgram API origin, used for STT (`deepgram`, `deepgram_flux`), TTS and the Voice Agent (WebSocket URLs are derived from it). Set `https://api.eu.deepgram.com` for the EU endpoint. With the default origin the Voice Agent uses `wss://agent.deepgram.com`; with any other origin it uses `<origin>/v1/agent/converse`. |
| `DEEPGRAM_MIP_OPT_OUT` | `false` | `true` opts every Deepgram request out of the Model Improvement Program: `mip_opt_out=true` on STT and TTS, and `"mip_opt_out": true` in the Voice Agent `Settings` message (overriding any value in the request's `settings`). |
| `AZURE_SPEECH_KEY` | | Subscription key for Azure Cognitive Speech Services (TTS and STT) |
| `AZURE_SPEECH_REGION` | `eastus` | Azure region for Speech Services (e.g. `eastus`, `westeurope`) |
| `SPEECHMATICS_API_KEY` | | API key for Speechmatics STT |
| `SPEECHMATICS_URL` | `wss://eu2.rt.speechmatics.com/v2` | Speechmatics realtime endpoint. Change it for another region (`eu`, `us`, `global`) or a self-hosted realtime container. |
| `S3_BUCKET` | | S3 bucket for recording uploads. See [S3 bucket preflight](#s3-bucket-preflight). |
| `S3_REGION` | `us-east-1` | AWS region |
| `S3_ENDPOINT` | | Custom S3 endpoint (MinIO, etc.). Must include an `http://` or `https://` scheme. |
| `S3_PREFIX` | | Key prefix for S3 objects |
| `S3_ALLOW_INSECURE_ENDPOINT` | `false` | Allow a plaintext `http://` `S3_ENDPOINT` on a **non-local** host. Loopback and private addresses never need this. See [S3 bucket preflight](#s3-bucket-preflight). |
| `S3_PREFLIGHT_TIMEOUT` | `10s` | Budget for the startup bucket probe. `0` disables it. |
| `S3_REQUEST_PREFLIGHT_TIMEOUT` | `2s` | Budget for the bucket probe on a per-request S3 backend. `0` disables it. |
| `GCS_BUCKET` | | Google Cloud Storage bucket for recording uploads via the native GCS API. Prefer this over `S3_ENDPOINT=https://storage.googleapis.com` on GKE — Workload Identity / ADC works directly, with no HMAC interop keys. |
| `GCS_OBJECT_NAME_PREFIX` | | Object name prefix for GCS uploads (e.g. `recordings` or a bare workspace id like `dev`). A trailing slash is added automatically when missing. |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`, `AWS_SESSION_TOKEN`, `AWS_PROFILE` | | AWS credentials for S3 uploads and AWS Polly TTS. Resolved by the AWS SDK's default credential chain (env vars → `~/.aws/credentials` → EC2/ECS/EKS instance role), not by VoiceBlender directly. `AWS_REGION` is honored only when `S3_REGION` is empty. |
| `GOOGLE_APPLICATION_CREDENTIALS` | | Path to a Google Cloud service-account JSON file used by Google Cloud TTS and by GCS recording uploads when no other credential source is available. Resolved by Google's Application Default Credentials chain (env var → `~/.config/gcloud/application_default_credentials.json` → GCE/Cloud Run/GKE metadata / Workload Identity), not by VoiceBlender directly. |
| `TTS_CACHE_ENABLED` | `false` | Enable disk-backed TTS audio cache. Cached audio persists across restarts. |
| `TTS_CACHE_DIR` | `/tmp/tts_cache` | Directory for cached TTS audio files (used when `TTS_CACHE_ENABLED=true`) |
| `TTS_CACHE_INCLUDE_API_KEY` | `false` | Include API key in TTS cache key (set `true` if different keys map to different voice clones) |
| `TTS_PREFLIGHT_TTL` | `30s` | How long a staged (preflight) TTS utterance is held before being discarded |
| `TTS_PREFLIGHT_MAX_PER_LEG` | `3` | Maximum staged TTS utterances per leg; staging past the cap returns 409 |
| `TTS_PREFLIGHT_MAX_BYTES` | `4194304` | Maximum buffered audio per staged TTS utterance, in bytes |
| `RTP_PORT_MIN` | `10000` | Minimum UDP port for RTP/RTCP media |
| `RTP_PORT_MAX` | `20000` | Maximum UDP port for RTP/RTCP media |
| `SIP_JITTER_BUFFER_MS` | `0` | SIP ingress jitter buffer target delay in ms (0 = disabled passthrough). Applies to every SIP leg. |
| `SIP_JITTER_BUFFER_MAX_MS` | `300` | Max depth of the SIP ingress jitter buffer (ms); frames beyond this are dropped oldest-first. |
| `WS_JITTER_BUFFER_MS` | `0` | WebSocket ingress playout lead in ms (0 = disabled passthrough). Applies to every websocket leg and room WS participant. Non-zero also enables clock-drift compensation, which absorbs the producer/mixer rate difference during pauses instead of punching a 20 ms hole in the mix. Size it to the transport's worst-case stall, not to the drift — `40`–`80` suits a healthy link, and every millisecond is added one-way latency. |
| `COMFORT_NOISE_ENABLED` | `true` | Inject low-level comfort noise (~−75 dBFS) into otherwise silent mixer frames. Rooms can override it with `comfort_noise` on `POST /v1/rooms`. |
| `AUDIO_FILTERS` | *(empty)* | Default ingress audio processing chain for new legs, applied to audio arriving from a leg before it reaches the room mixer. Ordered, comma-separated, with optional `:name=value` parameters — e.g. `denoise` or `bandpass:low_hz=300:high_hz=3400,denoise`. Available filters: `denoise` (background noise suppression, RNNoise), `denoise_gtcrn` (alternative GTCRN noise suppression, lower CPU; runs at 8/12/16 kHz, so in a 48 kHz room it band-limits the leg to 8 kHz; cannot be combined with `denoise`), `bandpass` (`low_hz` default 300, `high_hz` default 3400), `gain` (`volume` −8 to 8, ~3 dB per step), `pitch` (shift the voice by semitones; `semitones`, `mix`), `robotic` (metallic voice effect; `pitch_hz`, `depth`, `mix`), `vocoder` (fully synthetic robot voice, harder to understand; `carrier_hz`, `bands`, `mix`), `voxlock` (keeps the leg's own talker and removes other voices behind them; needs `VOXLOCK_MODEL`; runs at 8/16 kHz). Empty means no processing. A per-leg `filters` field on `POST /v1/legs` or `POST /v1/legs/{id}/answer` overrides this; send `[]` there for no processing. An unparseable value is logged and ignored rather than failing startup. |
| `VOXLOCK_MODEL` | *(empty)* | Path to the VoxLock weights (`voxlock.bin`, 94 MB) for the `voxlock` filter; `make weights` in voxlock-go downloads them. Empty, or a build without `-tags voxlock` or `-tags cuda` (`make build TAGS=voxlock`), leaves the filter off: legs that request it run unfiltered. |
| `VOXLOCK_INT8` | `true` | Run the filter's CPU calls with int8 weights, about three times faster with the same quality, on CPUs with AVX2. Others use fp32. |
| `VOXLOCK_FRAME_MS` | `16` | Audio per `voxlock` pass, a multiple of 8 from 8 to 80. Longer frames cost less per call, on the CPU and most of all on a GPU, and add their length to the leg's latency (the model adds 24 ms on top). Any other value leaves the filter off. |
| `VOXLOCK_GPU` | `auto` | `auto` runs `voxlock` calls on an NVIDIA GPU when the binary was built with `-tags cuda` (`make build-cuda`, `Dockerfile.cuda`) and the host has a GPU with driver R570 or newer; otherwise, or with `off`, everything runs on the CPU. The startup log line `audio voxlock ready` names the backend in use and why a GPU was not. |
| `VOXLOCK_GPU_DEVICE` | `0` | Ordinal of the GPU `voxlock` uses. |
| `VOXLOCK_GPU_MAX_CALLS` | `64` | Calls the GPU takes at once; calls beyond it run on the CPU. A pass must finish within its frame for every call on the GPU to keep up, so this is the GPU's real-time capacity. An RTX 4060 carries about 96 at 16 ms frames and 128 at 40 ms. |
| `VOXLOCK_PLAYOUT_MS` | `80` | How far behind the mixer plays a leg running `voxlock`, 0 to 500 ms. A pass held up by a busy GPU for less than this costs no audio and no lasting latency: the leg reads through what piled up meanwhile and the lead refills. Longer holds lose the excess, trimmed in the next pause where possible. `0` plays the leg as soon as it is processed, so a late pass leaves a gap. The leg's delay is constant: this plus `VOXLOCK_FRAME_MS` plus 24 ms. Any other value leaves the filter off. |
| `SIP_SDP_STRICT_MLINE_ANSWER` | `false` | Emit a port-0 placeholder for every offered `m=` section we do not accept, so answers carry the same m-line count and order as the offer (RFC 3264 §6). Gated separately from multi-stream because it changes the SDP **single-stream** calls emit whenever a peer offers a section we don't handle, such as video. |
| `SIP_RTCP` | `true` | Send RTCP (RFC 3550) on SIP audio streams: a sender or receiver report with SDES CNAME every 5 s (randomised ±50%) and a BYE when the stream closes, as SRTCP on an SRTP call. Reports are only sent where offer/answer settled on `a=rtcp-mux` (RFC 5761); a peer that does not multiplex RTCP onto the RTP port gets none. The peer's reports on our stream fill `quality.outbound` on `leg.disconnected`. Incoming RTCP is read either way. |
| `SIP_SRTP` | `optional` | SDES-SRTP (RFC 4568) policy for classic SIP legs. `optional`: an offer on `RTP/SAVP` with a supported `a=crypto` suite is answered with SRTP and a plain offer with plain RTP; outbound calls offer SRTP only when the leg sets `"srtp": true`. `required`: every audio stream must be SRTP — plain-RTP offers are rejected with `488` and every outbound call offers SRTP. `disabled`: plain RTP only — SRTP offers are rejected with `488`. Any other value fails startup. The keys travel in the SDP, so pair SRTP with SIP over TLS (`SIP_TLS_PORT`). The policy also covers the real-time text section, which is keyed on its own. A trunk created with its own `srtp` replaces this setting, stricter or looser, for calls through that trunk in both directions. See [SDES-SRTP](API.md#sdes-srtp-encrypted-sip-media). |
| `SIP_EXTERNAL_IP` | *(empty)* | Public IPv4 address for NAT/Docker deployments. When set, used in SIP Contact headers and SDP media (c=) lines instead of the auto-detected or bind IP. IPv6 has no equivalent: set `SIP_BIND_IPV6` directly to the address you want advertised. |
| `SIP_LOCAL_NETS` | *(empty)* | Comma-separated IPv4 CIDR ranges or addresses of the networks that reach VoiceBlender directly rather than through NAT, e.g. `10.0.0.0/8,172.16.0.0/12,192.168.0.0/16`. A SIP peer inside one of them is advertised `SIP_BIND_IP` (or the auto-detected address) in Contact and in SDP `c=`, where every other peer gets `SIP_EXTERNAL_IP` and `SIP_DOMAIN`. This is what lets one instance serve a carrier that needs the public address and LAN phones that cannot reach it. Matched against the address a call is actually sent to or received from. Empty = every peer is advertised the same address. See [Docker and NAT](#docker-and-nat). |
| `SIP_ALLOWED_IPS` | *(empty = accept all)* | Comma-separated allowlist of IPs and CIDR ranges (IPv4 and IPv6, in any mix) that SIP requests are accepted from, on every SIP transport (UDP, TCP, TLS), e.g. `203.0.113.0/24,198.51.100.7,2001:db8::/32`. Empty, unset, or any `/0` entry (`0.0.0.0/0`, `::/0`) accepts every source. Otherwise a request from any other address is dropped **without a SIP response** — the sender only sees a timeout — and counted in `voiceblender_sip_requests_rejected_total`. Matched against the address the packet or connection actually came from, never the `Via` header. The list covers **every** request, in-dialog ones included (BYE, re-INVITE, UPDATE, REFER, NOTIFY), so list everything that sends you SIP: carriers and trunk peers, registrars you register to, registering phones, and peers you only dial out to — a call to an unlisted peer still connects, because responses are not filtered, but that peer's BYE is ignored. Bare addresses are host routes (`/32` for v4, `/128` for v6); whitespace around entries is ignored; malformed entries fail server startup. Over UDP an unlisted source gets no reply to anything it sends. Over TCP and TLS the connection is still accepted, so the listener is visible, and a request too malformed to start a transaction (no `Via` or `CSeq`) is still answered `400`. The HTTP API has its own list, `ALLOWED_IPS`. |
| `DEFAULT_SAMPLE_RATE` | `16000` | Default mixer sample rate (Hz) for new rooms when `sample_rate` is not specified. Allowed: `8000`, `16000`, `48000`. |
| `SIP_CODECS` | `PCMU,PCMA` | Comma-separated, preference-ordered list of codecs the SIP engine offers on outbound INVITEs **and** accepts on inbound INVITEs (a codec absent from this list cannot be negotiated in either direction). Recognized names (case-insensitive): `PCMU`, `PCMA`, `G722`, `opus`, `AMR-WB`, `AMR-NB` (the bare token `AMR` also resolves to AMR-NB per RFC 4867 §8.1). Unknown names and duplicates are dropped silently; if the parsed list ends up empty the default is used. Example: `SIP_CODECS=opus,G722,PCMU,PCMA,AMR-WB,AMR-NB` enables every supported codec, ranked Opus-first. |
| `SIP_REFER_AUTO_DIAL` | `false` | When `true`, the server accepts an incoming SIP REFER (202) and **dials the target itself**. When `false` (default), the REFER is parked and surfaced as `leg.transfer_requested` for the app to drive via the transfer commands (`accept`/`progress`/`complete`/`decline`); an undecided REFER auto-declines (603, **default-deny** — toll-fraud risk). Outbound transfers via the REST API are unaffected. |
| `SIP_REFER_CONSULT_TIMEOUT_MS` | `2000` | How long an inbound REFER is parked awaiting an app accept/decline decision before it auto-declines with `603` (fail-closed). Only used when `SIP_REFER_AUTO_DIAL=false`. |
| `SIP_AUTO_RINGING` | `false` | **Behavior change vs prior releases**: previously the server always sent `180 Ringing` after `100 Trying`. The new default sends only `100 Trying`; the API caller drives ringing explicitly via `POST /v1/legs/{id}/ring`, `/early-media`, or `/answer`. Set to `true` to restore the legacy auto-180 behavior. |
| `SIP_INBOUND_RING_TIMEOUT_SECONDS` | `180` | How long an inbound SIP, SIPREC or WhatsApp leg may stay unanswered (state `ringing` or `early_media`) before it is released. On expiry the INVITE is dropped **without any final SIP response** — nothing tells the caller, so a scanner learns nothing from it — and `leg.disconnected` fires with reason `ring_timeout`. The limit is server-side only: the INVITE's `Expires` header is ignored, since the caller controls it. `0` = unbounded: a caller that never sends `CANCEL` then holds its leg until it is answered or deleted, so only use it behind a trusted SBC or trunk. |
| `SIP_TCP_ENABLED` | `false` | Listen for SIP over TCP on `SIP_PORT` alongside the UDP listener. Recommended with SIPREC: a recording session's INVITE carries the metadata document alongside the SDP and is larger than RFC 3261 §18.1.1 allows over UDP. |
| `SIP_USE_SOURCE_SOCKET` | `false` | When `true`, route SIP responses **and** in-dialog requests (BYE, re-INVITE, UPDATE, INFO, NOTIFY, REFER) back to the request's source UDP socket instead of the peer's `Contact` URI / Via sent-by. Enable when peers advertise unroutable addresses (e.g. private IPs in `Contact` from behind NAT, or Via sent-by hosts that don't resolve). Equivalent to sipgo's `DialogUA.RewriteContact` plus per-response `SetDestination(req.Source())`. |
| `SIP_REGISTRATION_DEFAULT_EXPIRES_SECONDS` | `3600` | Expiry used when an inbound `REGISTER` carries no `Expires` value. |
| `SIP_REGISTRATION_MAX_EXPIRES_SECONDS` | `7200` | Upper clamp on the granted expiry. Requests above this value are honored at this maximum. |
| `SIP_REGISTRATION_SWEEP_INTERVAL_MS` | `1000` | Sweeper period for evicting expired AOR bindings. |
| `SIP_REGISTRATION_ALLOW_MULTIPLE_CONTACTS` | `true` | When `true`, the same AOR may be bound from multiple Contacts simultaneously (and `POST /v1/legs` parallel-forks to every bound contact). When `false`, each `REGISTER` replaces any prior Contacts for the AOR. |
| `SIP_INBOUND_AUTH_CONSULT_TIMEOUT_MS` | `2000` | How long an inbound `REGISTER` is parked awaiting a challenge/accept/reject decision (surfaced via the `sip.registration_attempt` event) before the fallback (`SIP_INBOUND_REGISTER_DEFAULT`) applies. Every REGISTER is surfaced for a decision — symmetric with inbound INVITE, which always surfaces `leg.ringing` and waits for the client. |
| `SIP_INBOUND_REGISTER_DEFAULT` | `reject` | Fallback for an inbound `REGISTER` that no client decides within the consult window: `reject` (reply `403`, **fail-closed default**) or `accept` (bind and reply `200 OK` — the legacy fail-open behaviour). |
| `SIP_INBOUND_AUTH_NONCE_TTL_SECONDS` | `60` | Lifetime of an issued inbound-auth digest challenge nonce. A credentialed retry arriving after this elapses must be re-challenged. |
| `SIP_OUTBOUND_REGISTRATION_DEFAULT_EXPIRES_SECONDS` | `3600` | Default `Expires` value sent on outbound REGISTER (sip_register trunks) when the create-trunk request does not specify one. |
| `SIP_OUTBOUND_REGISTRATION_MIN_EXPIRES_SECONDS` | `60` | Lower clamp on the requested outbound REGISTER expiry. |
| `SIP_OUTBOUND_REGISTRATION_MAX_EXPIRES_SECONDS` | `7200` | Upper clamp on the requested outbound REGISTER expiry. |
| `SIP_OUTBOUND_REGISTRATION_REFRESH_RATIO` | `0.5` | Fraction of the **granted** expiry at which the trunk refreshes (e.g. `0.5` of a 600 s grant → refresh every 300 s). Must be `(0, 1)`; out-of-range values fall back to `0.5`. |
| `SIP_OUTBOUND_REGISTRATION_FAILURE_BACKOFF_MAX_MS` | `300000` | Upper cap on the exponential backoff between failed outbound REGISTER attempts. Failures emit `sip.outbound_registration_failed`; the trunk stays in the manager and keeps retrying. |
| `SIP_OUTBOUND_PROXY` | _(empty = route at the registrar / dialed URI)_ | Default next hop for outbound REGISTERs and INVITEs, with the Request-URI left unchanged. INVITEs carry it as a loose `Route: <sip:proxy;lr>` header; REGISTERs are sent straight to the hop with no Route, since a proxy that does not recognise the Route URI as its own forwards the REGISTER back at itself. Overridden per-trunk by `sip_register.outbound_proxy` / `ip_ip.outbound_proxy` on `POST /v1/sip/trunks` and per-call by `outbound_proxy` on `POST /v1/legs`; a `to` that resolves to an AOR registered here outranks all three. Digest auth still targets the registrar, not the proxy. Not applied to SIPREC SRC or WhatsApp legs. A malformed value fails startup. **Caveat:** inbound legs are tagged with `trunk_id` by the peer socket they arrive on, so when several `sip_register` trunks share one proxy that tag becomes ambiguous — it is informational, never an authorization gate. An `ip_ip` trunk adopts the proxy for its INVITEs and OPTIONS pings but is matched inbound only by its `inbound_sources`. |
| `SPEECH_DETECTION_ENABLED` | `false` | Emit `speaking.started` / `speaking.stopped` events for every connected leg by default. Per-call `speech_detection` on `POST /v1/legs` or `POST /v1/legs/{id}/answer` overrides this. |
| `AMRWB_MODE` | `2` | AMR-WB (G.722.2) encoder speech-mode **ceiling** `0..8`: `0`=6.60, `1`=8.85, `2`=12.65, `3`=14.25, `4`=15.85, `5`=18.25, `6`=19.85, `7`=23.05, `8`=23.85 kbit/s. The actual transmit mode is this ceiling clamped to the peer's negotiated `mode-set` (so e.g. `8` yields HD 23.85 only when the peer allows it, falling back automatically); during the call the peer's codec mode requests (CMR) can lower it, never above the ceiling. Default `2` (12.65) matches the GSMA IR.92 / VoLTE common rate. Out-of-range values clamp to `0..8`. |
| `AMRWB_OCTET_ALIGNED` | `true` | Offer octet-aligned AMR-WB framing (RFC 4867) in outbound SDP. When `false`, offers bandwidth-efficient framing. On answers, VoiceBlender always echoes the framing the peer negotiated. |
| `AMRNB_MODE` | `7` | AMR-NB (RFC 4867) encoder speech-mode **ceiling** `0..7`: `0`=4.75, `1`=5.15, `2`=5.90, `3`=6.70, `4`=7.40, `5`=7.95, `6`=10.2, `7`=12.2 kbit/s. The actual transmit mode is this ceiling clamped to the peer's negotiated `mode-set`; during the call the peer's codec mode requests (CMR) can lower it, never above the ceiling. Default `7` is the GSM-EFR-equivalent 12.2 kbit/s, the highest AMR-NB quality and the rate most enterprise PBXes and mobile networks default to. Out-of-range values clamp to `0..7`. |
| `AMRNB_OCTET_ALIGNED` | `true` | Offer octet-aligned AMR-NB framing (RFC 4867) in outbound SDP. When `false`, offers bandwidth-efficient framing. On answers, VoiceBlender always echoes the framing the peer negotiated. |
| `SIP_OPUS_BITRATE` | `24000` | Target bitrate (bps) of the Opus encoder on SIP legs. Must be in `6000..510000`; out-of-range values clamp. Per call it is lowered to the peer's `maxaveragebitrate` when that is smaller, and the coded audio bandwidth is capped to the peer's `maxplaybackrate` (RFC 7587). |
| `VSI_EVENT_BUFFER_SIZE` | `256` | Per-client buffer (in events) on the `/v1/vsi` WebSocket. When the client consumes events slower than they're produced, the buffer fills and new events are dropped (with a warn log on the leading edge of each drop burst and at every 10× threshold; the next delivered event also includes an `events_dropped` notification to the client). Clamped to `[16, 1_000_000]`. **Tuning:** larger values absorb longer back-pressure spikes at the cost of higher peak memory per client (roughly the average JSON event size × buffer size, e.g. ~1 KB × 256 ≈ 256 KB per connection at the default) and longer end-to-end latency for buffered events when the client recovers. Increase only if you observe drops on legitimate slow-consumer scenarios you can't fix at the client. |
| `SIPREC_ENABLED` | `false` | Accept inbound SIPREC recording sessions (RFC 7866), where an SBC or PBX forks a call's media to VoiceBlender. When off, an INVITE carrying `Require: siprec` is rejected with `420 Bad Extension` and one that only hints at SIPREC with `488`. Requires `SIP_TCP_ENABLED=true`. |
| `SIPREC_AUTO_ANSWER` | `true` | Answer an inbound recording session immediately instead of parking it until `POST /v1/legs/{id}/answer`. A session recording client does not wait for an application decision, so leaving this on is usually correct; turn it off to gate sessions from a controller. |
| `SIPREC_MAX_STREAMS` | `8` | Maximum number of `m=audio` sections accepted on one recording session. A session offering more is rejected with `486`, bounding the RTP ports and goroutines a single peer can claim. |
| `SIPREC_METADATA_MAX_BYTES` | `65536` | Maximum size of the `rs-metadata` XML document in a SIPREC INVITE. A larger document is rejected with `413` rather than parsed. |
| `SIPREC_SRC_ENABLED` | `false` | Allow `POST /v1/rooms/{id}/siprec` to originate outbound recording sessions, forking a room's participants to an external session recording server. Off by default: it lets an API caller stream a room's audio to an arbitrary SIP destination. |
| `SIPREC_AUTO_RECORD` | `false` | Start multi-channel recording automatically when a SIPREC session is accepted, one channel per recorded participant. When false, recording is driven through the usual `/v1/legs/{id}/record` endpoint. |
| `SIPREC_ROOM_MODE` | `none` | Where a recording session's audio streams are mixed. `none` attaches nothing and leaves placement to the stream API; `per_session` creates a room named `siprec-<legID>` and attaches every stream, which is what makes live STT and agents apply to a recorded call; `fixed` attaches every session's streams into `SIPREC_ROOM_ID`. |
| `SIPREC_ROOM_ID` | _(empty)_ | Room every recording session's streams join when `SIPREC_ROOM_MODE=fixed`. Ignored in the other modes. |
| `MOQ_ENABLED` | `false` | Enable the experimental MoQ (Media over QUIC) inbound leg endpoint at `CONNECT /v1/legs/moq` over WebTransport/HTTP/3. PoC quality: speaks IETF moq-transport draft-22 (WebTransport protocol `moqt-22`) via `MoQ-it/moqt`, single MoQ session per leg, Opus framed one frame per MoQ Object (LOC-style). When enabled, both `MOQ_TLS_CERT_FILE` and `MOQ_TLS_KEY_FILE` must be set. |
| `MOQ_LISTEN_ADDR` | `:8443` | UDP address for the HTTP/3 listener that backs the MoQ leg. Independent of `HTTP_ADDR` — TCP/`:8080` and UDP/`:8443` can run side-by-side. |
| `MOQ_TLS_CERT_FILE` | _(none)_ | Path to the TLS certificate used by the HTTP/3 listener. Required when `MOQ_ENABLED=true`. |
| `MOQ_TLS_KEY_FILE` | _(none)_ | Path to the TLS private key used by the HTTP/3 listener. Required when `MOQ_ENABLED=true`. |
| `MOQ_OPUS_BITRATE` | `24000` | Target bitrate (bps) for the Opus encoder feeding the MoQ leg's `mix` track. Must be in `6000..510000`. |
| `LIVEKIT_ENABLED` | `false` | Enable the `livekit_room` leg type at `POST /v1/legs` (`type=livekit_room`). Lets VoiceBlender join a LiveKit room as a participant and bridge audio between SIP and LiveKit. No LiveKit SDK is used — the signaling protocol is spoken directly via `github.com/livekit/protocol` protobufs over the existing pion stack. |
| `LIVEKIT_URL` | _(none)_ | Default LiveKit server endpoint (`wss://...`). Required when `LIVEKIT_ENABLED=true` unless every request supplies `livekit.url`. Overridable per-request. |
| `LIVEKIT_OPUS_BITRATE` | `24000` | Target bitrate (bps) for the Opus encoder publishing audio into LiveKit. Must be in `6000..510000`. Overridable per-request via `livekit.opus_bitrate`. |
| `LIVEKIT_TOKEN_SIGNING_ENABLED` | `false` | Opt-in: when `true`, callers may omit `livekit.token` and instead pass `{room,identity,permissions}`; VoiceBlender mints the JWT itself. **Security caveat:** enabling this stores the LiveKit API secret (a high-privilege credential that can mint tokens for any room/identity on the LiveKit deployment) in VoiceBlender. Keep off in multi-tenant deployments. |
| `LIVEKIT_API_KEY` | _(none)_ | LiveKit API key used to sign minted JWTs. Required only when `LIVEKIT_TOKEN_SIGNING_ENABLED=true`. |
| `LIVEKIT_API_SECRET` | _(none)_ | LiveKit API secret used to sign minted JWTs. Required only when `LIVEKIT_TOKEN_SIGNING_ENABLED=true`. Treat as a high-value secret; redact in logs. |
| `LIVEKIT_DEFAULT_TOKEN_TTL` | `6h` | Default TTL applied to minted JWTs when the request omits `livekit.token_ttl`. Go duration string. LiveKit recommends ≤ 6 hours. |

Verbatim transcript text, DTMF digits and full event payloads appear only at
`LOG_LEVEL=debug`. Debug output is therefore PII-bearing and should not be
shipped to a general-purpose log sink.

## Docker and NAT

A SIP peer sends its in-dialog requests (ACK, BYE, hold) to the address VoiceBlender
put in its `Contact` header, and its audio to the address in the SDP `c=` line.
If that address is one the peer cannot reach, the call still sets up, because
replies follow the path the request took, but the peer's hangup never arrives:
the leg stays `connected` and no `leg.disconnected` is published.

This is the default outcome in a Docker bridge network. With `SIP_BIND_IP=0.0.0.0`
the advertised address is auto-detected from inside the container, and that is
the container's own address (`172.x.x.x`), which nothing outside the Docker host
can route to. Run with `LOG_LEVEL=debug` to see the addresses chosen at startup
(`SIP advertised addresses`).

Pick one:

- **Host networking** (`network_mode: host`, Linux only). The auto-detected
  address is then the host's own, and no further setting is needed.
- **Bridge networking, one kind of peer.** Set `SIP_EXTERNAL_IP` to the address
  peers use to reach the host: its LAN address for phones on the LAN, its public
  address for a carrier.
- **Bridge networking, carrier and LAN phones together.** Advertise the public
  address by default and the LAN address to local networks:

  ```bash
  SIP_LISTEN_IP=0.0.0.0        # socket bind inside the container
  SIP_BIND_IP=10.100.1.26      # the host's LAN address, advertised to SIP_LOCAL_NETS
  SIP_EXTERNAL_IP=198.51.100.7 # the public address, advertised to everyone else
  SIP_LOCAL_NETS=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16
  ```

The same three settings apply outside Docker, on any host behind NAT that also
serves peers on its own network.

## Graceful shutdown and drain

**SIGTERM / SIGINT** run the ordered shutdown, bounded by
`SHUTDOWN_TIMEOUT_SECONDS`: every leg ends through the normal teardown (the far
end gets a BYE, `leg.disconnected` carries reason `server_shutdown`), recordings
are finished and uploaded, trunks unregister, and queued webhooks and VSI events
are flushed before the listeners close. A second signal exits at once.

**Drain** stops taking new calls while current calls end on their own:

- new INVITEs and out-of-dialog OPTIONS get `503` with `Retry-After`, so a SIP
  proxy that probes with OPTIONS takes the instance out of rotation;
- everything inside a dialog, and the whole API, keep working while any leg is up;
- once there have been no legs for `DRAIN_EMPTY_GRACE_SECONDS`, the status is
  `drained` and new legs and rooms get `503` too;
- `sip_register` trunks with `unregister_on_drain` (the default) unregister, and
  register again if the drain is cancelled.

A peer that follows RFC 3261 to the letter may treat `Retry-After` on a `503` as
"send nothing to this address for that long", including BYEs and re-INVITEs for
calls in progress, and each refused OPTIONS ping renews it. If your proxy or
carrier does that, set `DRAIN_RETRY_AFTER_SECONDS=0`.

Start one with `POST /v1/drain` (the process stays up; `DELETE /v1/drain`
cancels it) or with **SIGUSR1** (the process runs the ordered shutdown once
drained). Either way `DRAIN_TIMEOUT_SECONDS` or the request's `timeout_seconds`
can cap it. SIGUSR1 is not available on Windows.

`/health/live` returns `200` until the ordered shutdown starts, draining
included; `/health/ready` returns `200` only while the instance takes new calls.
Both report the status (`starting`, `ready`, `draining`, `drained`, `stopping`)
and the leg and room counts. They sit behind `ALLOWED_IPS` like every other
route, so allow the probe source addresses.

**Kubernetes.** Kubernetes sends SIGTERM as soon as the `preStop` hook returns,
so the hook must start the drain and then wait for it to finish. Size
`terminationGracePeriodSeconds` to cover the longest drain you accept, and set
`DRAIN_TIMEOUT_SECONDS` below it minus `SHUTDOWN_TIMEOUT_SECONDS`. Otherwise a
call that outlasts the grace period gets SIGKILL and its recording is lost:

```yaml
spec:
  terminationGracePeriodSeconds: 3600
  containers:
    - name: voiceblender
      env:
        - { name: DRAIN_TIMEOUT_SECONDS, value: "3580" }
      livenessProbe:
        httpGet: { path: /health/live, port: 8080 }
      readinessProbe:
        httpGet: { path: /health/ready, port: 8080 }
      lifecycle:
        preStop:
          exec:
            command:
              - sh
              - -c
              - |
                kill -USR1 1
                while wget -q -O /dev/null http://127.0.0.1:8080/health/live; do
                  sleep 2
                done
```

The image's entrypoint is the server itself, so it is PID 1. `/health/live`
answers `200` until the drain is over; then the ordered shutdown starts, it
answers `503` (or stops answering once the process exits), and the loop ends.
The liveness probe sees that `503` too, so keep its failure window
(`failureThreshold` × `periodSeconds`, 30 s by default) longer than
`SHUTDOWN_TIMEOUT_SECONDS`.

`DELETE /v1/drain` also cancels a SIGUSR1 drain, so the process no longer exits
when drained and the hook waits until the grace period ends. Don't cancel a
drain from the API while a `preStop` hook is waiting on it.

## S3 bucket preflight

Recordings upload after the call ends, so a misconfigured bucket used to surface
only in a log line once the audio had already been captured. VoiceBlender now
probes the bucket with a `HeadBucket` call when it builds an S3 backend — at
startup, and again per request when a request supplies `s3_bucket`.

Only a bucket the store reports as **absent** is treated as fatal: startup exits
`1`, and a per-request backend returns `400`. Anything that leaves the answer
open — a `403` because the credentials have `s3:PutObject` but not
`s3:ListBucket`, a `5xx`, an unreachable endpoint, an expired budget — is logged
as a warning and the recording proceeds, because the upload may still succeed and
a failed probe is not a reason to refuse to record. Least-privilege IAM policies
and a briefly unreachable store therefore keep working as before.

Both probes are bounded (`S3_PREFLIGHT_TIMEOUT`, `S3_REQUEST_PREFLIGHT_TIMEOUT`)
and are also cut short when the caller goes away. Set either to `0` to skip that
probe. The per-request budget is deliberately short: it runs inside record-start,
and over VSI that occupies the connection's command loop.

**Plaintext endpoints.** An `http://` `S3_ENDPOINT` pointing at a non-local host
is refused, rather than shipping recording audio in cleartext — set
`S3_ALLOW_INSECURE_ENDPOINT=true` to override. Loopback, RFC1918/link-local
addresses, single-label hostnames (`http://minio:9000`) and `.internal` / `.local`
names are exempt and need no flag, which covers the usual co-located MinIO. This
is an operator decision and governs per-request `s3_*` uploads too; there is no
per-request override.
