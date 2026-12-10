# Testing Guide

## Quick Reference

```bash
# Unit tests only (fast, no external dependencies)
go test ./internal/...

# Integration tests (requires no external services, uses loopback SIP)
go test -tags integration -timeout 60s ./tests/integration/

# Everything
go test ./internal/... && go test -tags integration -timeout 60s ./tests/integration/

# Lint the generated openapi.yaml with Redocly CLI (needs Docker; rules in redocly.yaml)
make lint-specs

# Build noisy AMD fixtures (mixes tests/data/greetings/human with tests/data/noise,
# whose recordings are from pixabay.com — see tests/data/noise/README.md)
make gen-noisy-greetings          # NOISE_DIR=... to point elsewhere; .wav or .mp3

# Interop tests against a real third-party SIP stack (FreeSWITCH in Docker)
make test-interop

# Benchmark (scaling + audio latency)
go test -tags integration -v -timeout 300s -run TestConcurrentRoomsScale ./tests/integration/

# Audio hot-path micro-benchmarks (mix tick, resampler, SIMD dot kernel)
go test -run xxx -bench 'MixTick|PCMResampler' -benchmem ./internal/mixer/
go test -run xxx -bench DotF64 ./internal/resampler/

# Resampler kernel: fuzz, portable fallback, and arm64 NEON (needs qemu-user binfmt)
go test -run xxx -fuzz FuzzDotF64 -fuzztime 30s ./internal/resampler/
go test -tags purego ./internal/resampler/
GOARCH=arm64 go test ./internal/resampler/ ./internal/mixer/

# Two-instance cluster (for manual end-to-end / peer-to-peer scenarios)
docker compose -f docker/docker-compose.cluster.yml up --build
```

---

## Unit Tests

Unit tests cover internal packages and run without any network services or external dependencies.

### Run all unit tests

```bash
go test ./internal/...
```

### Run a specific package

```bash
go test ./internal/mixer/
go test ./internal/codec/
go test ./internal/playback/
go test ./internal/storage/
go test ./internal/comfortnoise/
go test ./internal/recording/
```

### Run with verbose output

```bash
go test -v ./internal/...
```

### Run a single test by name

```bash
go test -v -run TestMixer_TapRecording ./internal/mixer/
go test -v -run TestS3Backend_Upload ./internal/storage/
go test -v -run TestS3Backend_Preflight ./internal/storage/
go test -v -run TestGCSBackend ./internal/storage/
go test -v -run TestResolveStorage ./internal/api/
```

### Run with the race detector

```bash
go test -race ./internal/leg/
go test -race -tags integration -timeout 60s -run TestReInvite_HoldResumeWithAudioFlowing ./tests/integration/
```

`make test` does not pass `-race`. The tests that apply a re-INVITE to a leg with media flowing catch a regression only when run this way.

### voxlock filter tests

The `voxlock` tests need the 94 MB VoxLock weights, which are not in this repository; without
`VOXLOCK_MODEL`, or without `-tags voxlock` or `-tags cuda`, they skip. Get `voxlock.bin` with `make weights` in the voxlock-go repository. The
GPU tests also need `-tags cuda` and an NVIDIA GPU with driver R570 or newer.

```bash
VOXLOCK_MODEL=/path/to/voxlock.bin go test -tags voxlock -v ./internal/audiofilter/voxlock/
VOXLOCK_MODEL=/path/to/voxlock.bin go test -tags cuda -v ./internal/audiofilter/voxlock/
VOXLOCK_MODEL=/path/to/voxlock.bin go test -tags voxlock -run XXX -bench . ./internal/audiofilter/voxlock/
VOXLOCK_MODEL=/path/to/voxlock.bin go test -tags integration,cuda -v -run TestAudioFilters_Voxlock ./tests/integration/
```

The soak test for 20 ms skips and gaps between the filter and the mixer, and for each call's
delay over time, runs in real time and only on request. `VOXLOCK_GLITCH_SRC=resync` with
`VOXLOCK_GLITCH_PLAYOUT_MS=0` reproduces the ingress pacing and mixer queue from before the playout
lead, where every GPU hold-up stayed on as latency:

```bash
VOXLOCK_GLITCH=1 VOXLOCK_GLITCH_CALLS=64 VOXLOCK_GLITCH_FRAME_MS=16 VOXLOCK_GLITCH_SECONDS=30 \
  VOXLOCK_MODEL=/path/to/voxlock.bin go test -tags cuda -v -run TestMixerGlitchesOnGPU ./internal/audiofilter/voxlock/
```

### What each package tests

| Package | Tests | Description |
|---------|-------|-------------|
| `internal/amd` | 31 | AMD state machine (human/machine/no\_speech/not\_sure), beep detection (Goertzel), parameter validation; push-mode `Feed`/`OnDeadline`/`FeedBeep` (chunk-boundary independence, accumulator draining), and verdict-reachability guards pinned against the real FSM (per-verdict sub-frame edges, rejection only when no verdict is reachable) |
| `internal/mixer` | 51 | `ResampleBytesInto` byte-identical to `ResampleBytes` and allocation-free; `resampleWriter` output unchanged with its reused output buffer, and `DiscardBuffered` drops its pending partial sample and reaches the wrapped writer. Audio mixing, configurable sample rate (8/16/48 kHz), anti-aliasing polyphase resampler (stopband attenuation, passband flatness, group-delay budget, seam continuity, full-scale clamp, `Close` propagation through the wrapper), playback sources, tap recording, per-listener routing whitelist (full mesh / supervisor-whisper / isolated / mute+deaf interaction), and panic containment: an IO-loop panic removes only its own participant instance (a stale loop cannot evict its successor), the owner hook fires exactly once, the writer is closed to wake a ws/agent owner but spared when the owner closes its own egress, and a `mixTick` panic skips one tick with rate-limited logging while the room keeps running; and `ResampleInto`, the allocation-free counterpart of `ResampleSamples` used by the audio filter chain's hot path — bit-identical output across rate pairs over repeated frames, destination buffer reused without reallocation, and nil-receiver passthrough; a `BlockSource` participant's ingress queue sized to hold a whole block on top of the usual margin, one more for a block that straddles frames (`queueDepth`), two 40 ms blocks landing together kept whole where a plain live source loses a frame, and the extra depth shed when the block length drops back to 20 ms; a `PlayoutSource`'s lead (`queueLimit`): nothing played, and nothing counted starved, until the lead is queued, the lead built again after the queue runs dry and when it is turned on mid-call, played straight through when it is turned off, and a queue that held more than its lead for a whole window shedding the surplus from quiet frames only (counted as trimmed, not dropped) while speech is kept up to the queue's limit, past which the oldest is dropped |
| `internal/resampler` | 12 | Vendored Speex/Opus polyphase resampler (MIT); upstream tests: same-rate, direct and interpolated up/down-sampling for float32 and float64; the FIR dot-product kernel (AVX2+FMA on amd64, NEON on arm64, unrolled Go elsewhere or under `-tags purego`) matches a naive scalar sum within 1e-12 relative for every length 0-300 at unaligned offsets and for every filter length the quality table produces, plus `FuzzDotF64` |
| `internal/audiofilter` | 55 | Per-leg filter chain: rate-limited filters (`Descriptor.Rates`) moving the chain to the closest supported rate — 48 kHz and 24 kHz to 16 kHz, 11025 up to 12 kHz — with a 48 kHz chain building its stage at 16 kHz, feeding it whole 16 ms frames and returning 48 kHz audio of the right length, and a live swap onto such a filter dropping the working rate while audio keeps flowing; `Group` exclusivity and chains with no common rate rejected by `Validate`; framing independence (identical output across source chunk sizes 1-65536 and read sizes 1-4096, including odd sizes that split a sample and straddle a block), zero steady-state allocation on the `Read` path, working-rate resolution from filter requirements, block size as the LCM of stage frame lengths with sub-slice dispatch, empty-chain passthrough, `Close` propagation to stages and source, rate conversion while filtering; registry parse/validate (unknown name, malformed parameter, chain-length cap, single-use filters, duplicate registration); `bandpass` in-band retention vs out-of-band attenuation with state carried across frames, invalid bands rejected and above-Nyquist clamped; `gain` pinned to the playback volume curve (~3 dB per step over -8..8), clamping and range enforcement; `pitch` verified to shift by the requested interval to within ±15 cents across the full -12..+12 range while leaving the sample count untouched (a shifter that changed duration would drift the leg against the mixer clock), with an equal-power crossfade that does not clip a near-full-scale talker; `robotic` (a feedback comb, not a vocoder) verified to keep the original waveform — correlation with the input 0.66 against the vocoder's 0.06, the measurement that explains why one stays intelligible and the other does not — plus resonance at the configured pitch, stability at maximum depth over 10 s, `mix=0` passthrough and parameter rejection; `vocoder` verified as a real vocoder rather than a passthrough or ring modulator (an octave-safe autocorrelation check confirms two different input pitches both come out at the carrier's pitch), plus level tracking, no carrier bleed on silence, the limiter holding a near-full-scale talker below the clamp, analysis-bank passband ripple, and unvoiced input staying noise-like instead of being buzzed by a periodic carrier (periodicity 0.02 with the voiced/unvoiced crossfade, 0.85 without); and `Resolve` dropping a registered-but-unavailable filter so a chain naming it degrades to passthrough instead of failing call setup; the push-mode `Writer` discarding writes after `Close` (released stages are never run), a second `Close` being a no-op, and `Close` racing `Write` under `-race`; a 40 ms block released as soon as its second 20 ms frame arrives from a source that fills its whole buffer (the WebSocket ingress), never held back to release two at once, and `Reader.BlockMs` following a mid-call chain change; `Reader.PlayoutMs` reporting the largest lead a `PlayoutStage` asks for, across a mid-call chain change |
| `internal/audiofilter/denoise` | 19 | RNNoise, pure Go and no cgo: kernel Install/Available/Shutdown lifecycle and idempotent shutdown; degraded mode with no kernel (name still validates, `Resolve` drops it, chain builds as passthrough, explicit error if built anyway); steady-state suppression on band-limited noise (speech band and rumble) after the estimator converges; the ~1 s convergence ramp, which is operationally visible at the start of a call; full-band white noise held inside a measured window as a regression guard on the kernel and its wiring; frame-size rejection; state independence (two fresh states agree, recurrent history carries) and a recycled state reproducing a fresh one exactly, so one call's history cannot reach the next; concurrent drive across 16 states; the full chain at the 16 kHz room rate leaving the work rate alone; native operation at 8, 16 and 48 kHz (frame length following the rate, suppression measured at each, the stage reporting its own frame to the chain, a rate below the model's 8 kHz minimum rejected, and states pooled per rate so an 8 kHz state is never handed to a 16 kHz leg); and the case that motivates running voice activity detection after the chain rather than before — on noise-only input at three times the VAD threshold, 250 of 250 frames read as speech before denoising and 0 of 250 after — plus the chain observer delivering exactly the filtered output the reader produced; and the push-mode `Writer` that feeds answering-machine detection — which starts during ringing, before any room chain exists — denoising and resampling 8 kHz to AMD's 16 kHz, returning its kernel state on Close, and degrading to the plain resampling writer when the leg has no corrective filters |
| `internal/audiofilter/voxlock` | 15 | VoxLock (`voxlock`), with `VOXLOCK_MODEL`: Install/Available/Shutdown lifecycle and the backend it reports; degraded mode with no kernel (no model needed), and without the build tag Install refusing with the tag named, single use, and chaining with `denoise`; Install refusing no model, a missing file and frames off the 8 ms grid or above 80 ms; a GPU the build or host lacks leaving the kernel on the CPU with the reason in its backend; frames following `FrameMs` at 8 and 16 kHz; 12, 24 and 48 kHz rejected at stage build; exact pass-through, 24 ms late, before any speech; a real talker alone for 5 s and then under bystanders 3 dB down, who end about 20 dB down once it has locked on; a recycled state forgetting the last call's voice; concurrent drive across mixed rates; the chain at 8 and 16 kHz natively and a 48 kHz room at 16 kHz. With `-tags cuda` and a GPU: calls up to `GPUMaxCalls` on the GPU and the rest on the CPU, the GPU isolating as the CPU does, a freed GPU place reused; and a call on the GPU carrying on on the CPU after Shutdown. `BenchmarkProcessFrame` reports a locked stream's µs per 10 ms of audio per rate. `TestMixerGlitchesOnGPU`, a real-time soak run only with `VOXLOCK_GLITCH=1`, drives `VOXLOCK_GLITCH_CALLS` calls (default 32, the first `VOXLOCK_GLITCH_GPU_CALLS` of them on the GPU, default 64, the rest on the CPU) of real speech through the chain at `VOXLOCK_GLITCH_FRAME_MS` (default 40) into a mixer each, all started together, from a source that paces reads as the WebSocket ingress buffer does, with a `VOXLOCK_GLITCH_PLAYOUT_MS` lead (default 80); it logs each second the median and worst call's delay from arrival to the mix and the frames lost and quiet frames trimmed so far, and fails if any call has more than one frame dropped or missed by the mixer over `VOXLOCK_GLITCH_SECONDS` (default 15) or ends more than 300 ms past its lead. `VOXLOCK_GLITCH_SRC=resync` paces as the buffer once did. Install also refuses a playout lead outside 0-500 ms |
| `internal/audiofilter/denoisegtcrn` | 13 | GTCRN (`denoise_gtcrn`), pure Go: Install/Available/Shutdown lifecycle; degraded mode with no kernel; mutual exclusion with `denoise` and single use; 16 ms frames (128/192/256 samples at 8/12/16 kHz); unsupported rates (4k, 11025, 24k, 48k) rejected at stage build; steady-state suppression of at least 15 dB on speech-band, rumble and white noise at every native rate; frame-size rejection; state independence and a recycled state reproducing a fresh one exactly; pool keyed by rate; concurrent drive across mixed rates; the full chain at 8 and 16 kHz with no resampling; a 48 kHz room running the model at 16 kHz with noise suppressed and a 12 kHz tone removed (the documented 8 kHz band limit); 11025 Hz rounding up to 12 kHz. `BenchmarkProcessFrame` reports µs per 10 ms of audio per rate |
| `internal/bridge` | 9 | Duplex conduit: pair wiring, blocking Read, EOF/idempotent Close, drop-oldest backpressure, leftover handling, buffer-copy |
| `internal/room` (bridge) | 12 | Direction mapping/validation, `CreateBridge` matrix (self/missing/rate/duplicate), live direction flip, delete teardown, mixer keepalive with zero legs |
| `internal/room` (routing) | 6 | Role-based routing matrix: supervisor-whisper no-bleed at join, mid-call role change recomputes allow-sets, unroled legs default to full mesh, removing a leg prunes others' whitelists, `UpdateRoutingRow` with null clears row, matrix round-trip via `RoutingMatrix()` |
| `internal/room` (audio filters) | 4 | Per-leg chain selection: a leg that chose nothing takes the server default, a leg that chose one keeps it, and an explicitly empty chain is *not* given the default back (the opt-out would otherwise be silently undone); and a chain that cannot be built falls back to plain resampling so the leg keeps its audio; and a leg that joined with no filters still gets a (transparent) chain, so denoise can be turned on and off mid-call for it — without that the room registered nothing and the change failed for exactly the legs most likely to want it; and a leg moved between rooms rebuilds its chain in the new room, hands the old chain's denoise state back to the pool, and keeps its own audio source open — the mixer closes a participant's reader on teardown, so a chain that propagated Close would leave a pipe-backed leg (a LiveKit participant) silent after the move |
| `internal/room` (comfort noise) | 5 | Server default reaches rooms created directly and by `MoveLeg`; the per-room `CreateOptions.ComfortNoise` override wins in both directions, nil keeps the default, and an override does not change the default for later rooms |
| `internal/room` (rate changes) | 5 | Rebuilding a leg's mixer participant when a mid-call renegotiation moves its sample rate: the participant is replaced (its resamplers were sized for the old rate), the chain that is *actually running* is carried over rather than the leg's configured one, and its observers with it — a dropped observer is a detector that never fires again on that call; the rate-change watch is installed on join and cleared on leave, so a room never rebuilds for a leg it lost; and a change is routed to the stream that moved, with the primary falling through to the leg participant |
| `internal/room` (playout queue) | 2 | A leg that conceals loss is given a view of its mixer participant's queue when it joins a room, and loses it when it leaves. A leg whose codec is not concealed is given none, and any old one is cleared, as after a renegotiation away from a concealed codec |
| `internal/api` (spec sections) | 1 | `SectionProblems()` reports nothing: every route on a tag listed in `TagSections()` names one of its sections and no other route names one; every VSI command carries a REST route tag (and a section when that tag is sectioned); every event names a section from `EventSections()`; no section is declared twice or left unused |
| `internal/api` (spec tag groups) | 3 | `TagGroupProblems()` reports nothing for `TagGroups()`, and does report a tag in two groups or in none, an unknown member, an empty group and a repeated group name; every root tag of `openapi.yaml` is in exactly one `x-tagGroups` entry and every grouped tag is declared |
| `internal/api` (CORS) | 1 | The preflight `Access-Control-Allow-Methods` covers the method of every route in `RoutesMetadata()` (extended `CONNECT` excepted), so a browser client such as an interactive API reference can call every endpoint |
| `internal/api` (audio filters) | 4 | Request conversion preserving the omitted/empty/populated distinction the room depends on, validation rejecting unknown filters and over-long chains, the leg view reporting the chain that actually runs (and omitting the field when nothing runs), and `Parse`/`Format` round-tripping the `AUDIO_FILTERS` syntax |
| `internal/room` (panic teardown) | 8 | Mixer panic dispatch by participant class: a leg is removed and hung up with reason `mixer_panic`, a bridge endpoint tears down the whole bridge, a ws/agent source publishes nothing; teardown is elected on the participant instance so a leg that left and returned is spared, and a panicking `Hangup` inside the teardown does not crash the process |
| `internal/metrics` | 16 | Prometheus collector: `/metrics` exposition, active-leg and active-room gauges, disconnect-reason and duration series from bus events, `voiceblender_recovered_panics_total` and `voiceblender_sip_requests_rejected_total` (each registered on every collector and incremented from a package that has no collector), and the egress counters (`webhook_enqueued`/`webhook_dropped`/`webhook_deliveries{outcome}`/`vsi_events_dropped`) — registered at zero and incremented through the `events.MetricsObserver` methods); and the audio-filter signals — the `denoise` and `denoise_gtcrn` gauges reading their pools at scrape time (following an installed source, ignoring a nil one) and the `filter`-labelled drop counter, which carries no series until something is actually dropped; `voiceblender_instance_status{status}` and `voiceblender_draining` read the instance status at scrape time; and the `voxlock` gauges and GPU pass counters, zero at rest and following their source independently of the denoisers' |
| `internal/events` | 42 | Event bus (subscribe/publish/unsubscribe, timestamp stamping), flattened `MarshalJSON` envelope, per-leg `custom_data` (verbatim round-trip including large integers and key order, `null` marshalling, registry set/replace/clear + copy-on-store + concurrent access, stamped onto leg-scoped events at publish and absent from room-scoped ones, emitted as a top-level `custom_data` key and omitted when empty), DTMF/RTT per-leg sequence numbers, webhook registry (leg/room/global routing, HMAC signing, `Stop`); the stable `event_id` (unique per publish, identical across subscribers, omitted on unpublished events, constant across all 3 retry attempts and matching the `X-Event-Id` header); and the exactly-one-outcome invariant for `deliver` (`success`, `exhausted`, `marshal_error`, `request_error`) plus full-queue drop counting and nil-observer safety; `WebhookRegistry.Flush` waits for queued and in-flight deliveries (and work enqueued while it waits) and honours its ctx, and `Stop` cuts a retry backoff short |
| `internal/lifecycle` | 14 | Instance status machine (`starting` → `ready` ⇄ `draining` → `drained` → `stopping`): SIP and API admission per status, the empty-leg grace timer (fires, is cancelled by a new leg, zero grace drains at once, a leg after `drained` returns to `draining`), exit drains requesting shutdown once drained, drain deadlines (default, per-call override, `0` = none, update on a repeated start, kept by a SIGUSR1 during an API drain, cleared by cancel), `stopping` refusing further changes, drain hooks running one at a time in order, and one `instance.status_changed` per change carrying counts and the deadline |
| `internal/sip` (drain admission) | 2 | With the admission gate refusing: an out-of-dialog OPTIONS gets 503 with `Retry-After` and `Allow` while an in-dialog one still gets 200, and a new INVITE gets 503 as its first response (no 100 Trying) without reaching the application; `OnListening` fires once the listeners are bound |
| `internal/sip` (trunk drain) | 3 | Against a fake registrar: `PauseForDrain` unregisters only `unregister_on_drain` trunks (one Expires: 0, reason `drain`), a trunk created mid-drain stays unregistered, `ResumeAfterDrain` registers both again; `Stop` after `Pause` sends no second unregister and a later `Resume` is a no-op; `Pause` keeps the TLS exemption that `Stop` removes |
| `internal/api` (drain & health) | 5 | `/health/live` and `/health/ready` codes, `Retry-After` and body per status; `POST`/`DELETE /v1/drain` 202/200/400/409 and the status body; new rooms, legs, WebRTC offers and WebSocket legs allowed while draining with a live leg and refused with 503 + `Retry-After` once drained; `unregister_on_drain` defaults to true; the teardown counter waits for work started while it waits |
| `internal/leg` (manager count) | 1 | `Manager.Count` and `OnCountChange` fire on every add and successful remove, not on a repeated remove |
| `internal/config` (shutdown & drain) | 1 | `SHUTDOWN_TIMEOUT_SECONDS`, `DRAIN_TIMEOUT_SECONDS`, `DRAIN_EMPTY_GRACE_SECONDS`, `DRAIN_RETRY_AFTER_SECONDS` defaults (8/0/5/60), overrides, and clamping of zero/negative values |
| `internal/speaking` | 7 | Voice activity detection, debouncing, mute handling, 8kHz/16kHz sample rates. Note the detector is attached *after* the leg's filter chain (see `internal/audiofilter/denoise`): it is RMS with hysteresis, so a raised noise floor alone trips it |
| `internal/codec` | 48 | G.722 encode/decode, silence/tone round-trips, up/downsample, AMR-WB and AMR-NB type registration + factory + RFC 4867 round-trip (both payload formats), AMR-WB encode→decode close to unity gain in every mode; AMR sessions (both variants, both payload formats): stationary noise settles into DTX (SID updates, empty payloads in between) and `DecodeGap` fills the gaps with comfort noise, the first speech payload is a talkspurt, a peer's codec mode request lowers the paired encoder's mode but never above the configured ceiling and stays within the `mode-set`, a mode outside the `mode-set` is rejected, `EncodeInto`/`DecodeInto` allocation-free, RFC 4867 table-of-contents walk (octet-aligned and bandwidth-efficient, multi-frame, truncated); `EncodeInto`/`DecodeInto` for PCMU, PCMA and G.722 byte-identical to `Encode`/`Decode` across consecutive frames (so G.722's state is compared mid-stream) and allocation-free with a reused buffer. Loss concealment: the `Concealer` (8 kHz and 48 kHz) leaves a stream with no loss bit-identical, joins a gap of one to three frames with no step at either edge above 1.5 times the largest step in the signal, holds the level for 10 ms, lowers it in every 10 ms after that and is exactly silent from 60 ms, returns to the signal within 10 ms, continues a steady tone in phase, and leaves alone the frame after silence or after a gap longer than 60 ms; the PCMU and PCMA decoders from `NewDecoder` implement `DecodeGap` with it and with no loss match the plain decoders bit for bit; the Opus decoder's `DecodeGap` gives 20 ms with no step at either edge, a level that falls from frame to frame and a return to the signal within three frames, and `DecodeFEC` rebuilds a lost frame from the next packet's in-band redundancy (at least twice as close to the lost frame as concealment) and falls back to concealment when the packet carries none. `Concealer.Extend` runs the substitute on after a gap at the level it had reached, with no step and no move of the fade, and the cross-fade into the next frame starts from that level; outside a gap it is `Conceal`. Opus DTX: a TOC-only packet decodes to exactly the duration its TOC describes (2.5 ms CELT through 60 ms SILK, one or two empty frames), a single empty frame is digital silence even straight after speech, and speech after a DTX run decodes normally. Opus encoder shaping: a new encoder targets 24 kbps and uses fullband; `Apply` with a zero bitrate gives the default, a lower bitrate lowers what it sends, and a `maxplaybackrate` of 8 or 16 kHz keeps every packet within narrowband or wideband; the playback-rate to bandwidth table |
| `goamr-wb` (external module) | 98 | AMR-WB (G.722.2) pure-Go DSP: ITU fixed-point basic ops, LPC/ISF, pitch, algebraic codebook, gain quant, synthesis/HF band, RFC 4867 payload (de)pack (octet-aligned + bandwidth-efficient), MIME sort/unsort. Lives in its own published module (`github.com/VoiceBlender/goamr-wb`, pinned in `go.mod`); its tests run from a local clone of that repo. |
| `internal/playback` | 48 | WAV/MP3 parsing, format detection, streaming, anti-aliasing resampler with per-stream filter lifetime (seam continuity across frames, fresh filter per stream, no cross-playback bleed), repeat, cancellation |
| `internal/storage` | 15 | FileBackend (no-op), S3Backend upload (with httptest fake), error handling; the `HeadBucket` preflight taxonomy (absent bucket is fatal, while a 403 without `s3:ListBucket`, a 5xx, an unreachable endpoint or an expired budget stay inconclusive and leave the backend usable) and the plaintext-endpoint guard, including the loopback/private/single-label exemptions that let a co-located MinIO work without an opt-in. GCS uploads: the `gs://` location and object name (including the trailing slash supplied for a bare `GCS_OBJECT_NAME_PREFIX`), the `audio/wav` content type and payload checked on the wire through the real client against a fake endpoint, a failed upload leaving the local file in place, and client lifetime — a per-request backend releases its client after its one upload (success or failure) while a reusable one keeps it open |
| `internal/recording` | 59 | Recorder lifecycle (start/stop/double-start, WAV header, custom rate, pause/resume, context cancel); custom `filename` sanitization (dots preserved, only trailing `.wav` stripped) and exclusive path reservation so a reuse or in-flight collision fails instead of overwriting; atomic publish — capture goes to a `.rec-*.tmp` staging file and is fsync+chmod+link'd into place (no overwrite), so nothing exists at the advertised path until it completes, a capture that errors mid-write or never wrote a frame is discarded rather than published, and a publish that fails only at the closing directory sync still reports `Finalized`; and the stereo loop on its own 20 ms clock — both channels drained non-blocking into bounded drop-oldest accumulators, silence-fill for a stalled channel, no drift when one channel bursts or closes, a stalled *producer* still advancing the timeline (the hold/DTMF/deafened case), pause zeroing both channels, and the bound holding at 8/16/48 kHz; and the mono loop on the same clock — a producer that goes quiet is silence-filled instead of dropped from the timeline (the hold/lost-RTP case), a burst maps onto slots in order, pause zeroes without shortening, a closed producer still ends the capture, a capture that never saw a frame is not published, and a reader that cannot be drained without blocking falls back to its own cadence rather than being refused |
| `internal/comfortnoise` | 7 | Comfort noise generation, amplitude clamping, mix-in; the noise stays zero-mean and varied, and `GenerateInto` does not allocate |
| `internal/jitter` | 10 | Fixed-delay reorder buffer: warm-up, reorder, duplicate drop, late-arrival drop, underrun silence, uint16 wraparound, max-depth eviction, reset |
| `internal/sip` (SDES-SRTP) | 16 | `SIP_SRTP` parsing; `a=crypto` parsing (lifetime, MKI, unpadded base64, case-insensitive method and suite) and rejection of unknown suites, wrong key lengths, session parameters, multiple keys, bad MKIs and lifetimes; `AttrValue` round trip; fresh, distinct offer keys; `SelectAnswerCrypto` policy table (plain/SAVP/SAVPF/DTLS × disabled/optional/required); `AnswerCryptoFor` matching tag and suite. `RTPSession` SRTP: encrypt/decrypt round trip over loopback for all six suites with and without MKI via `WriteRTP` and `WriteRTPBuf` (whose returned buffer stays plaintext); wire packet carries the auth tag and no clear payload; a plain or forged packet is dropped as `ErrNotRTP` and does not latch the remote address; an unchanged key keeps its context (rollover counter) while a changed one is rebuilt, so the two ends still authenticate each other when either re-applies its keys after a sequence wrap; `SetSRTP(nil, nil)` returns to plain. SDP: offers go out `RTP/SAVP` with every `a=crypto` and parse back; answers echo `RTP/SAVPF`; a rejected SRTP section echoes its profile in answers and tombstones. `PlanAnswer` accepts SDES, rejects SAVP without crypto, plain under `required` and SRTP under `disabled`. `applyAnswerSRTP` keys the session from a matching answer and fails the call on a plain, keyless, unknown-tag, AVP or DTLS answer |
| `internal/sip` (SDES-SRTP text) | 2 | An `m=text` section with `TextCrypto` is offered on `RTP/SAVP` with its `a=crypto` lines and no `a=rtcp-mux`, and parses back to its profile and keys; an answer echoes the offered profile (`RTP/SAVPF`) and `a=rtcp-mux`; a rejected text section repeats the offered SRTP profile; `keyAnswerText` keys the text session from a matching answer and fails a plain answer, `RTP/SAVP` without a key or an unknown tag, leaving a plain offer alone |
| `internal/sip` (SRTP per trunk) | 2 | `offerCrypto` with a per-call policy: a trunk's `required` offers SRTP under an `optional` server, its `disabled` or `optional` drops it under a `required` one, its `optional` honours an opt-in under a `disabled` one; `EffectiveSRTPMode` falls back to the engine's policy; `ip_ip` and `sip_register` trunks keep their `srtp` and report it in the view, and a trunk without one reports none |
| `internal/sip` (RTCP) | 11 | Reception reports per RFC 3550 §A.1/§A.8: cumulative and per-interval loss across a sequence wrap, no block when nothing arrived since the last report, jitter that ignores RFC 4733 events repeating one timestamp; a new SSRC reports afresh (its own SSRC, loss and highest sequence, no jitter carried over) and an unconfirmed sequence jump stays out of the jitter; sender-report counters and round-trip time from an echoed LSR/DLSR, blocks on another SSRC ignored; RR with SDES CNAME and BYE while not sending; two loopback sessions measure each other's RTT in plain RTCP and in SRTCP, and plain RTCP on an SRTP session fails authentication; on the wire nothing goes to the RTP port without `a=rtcp-mux` or without `StartRTCP`, the SR carries the RTP SSRC and packet count, `Close` sends a BYE, and SRTCP decrypts under the advertised key with the CNAME not in the clear |
| `internal/sip` (receive stats) | 11 | `RecvStats` per RFC 3550 §A.1 without probation: loss counted in order and across three sequence wraps, a wrap on a lost packet, reordering across a wrap, a late packet not shrinking the expected count, duplicates clamping loss to zero; a new SSRC and a confirmed sequence jump start a new run while the call totals keep the earlier ones, a lone stray is ignored and reported uncounted, and per-interval counts (§A.3) restart with each run |
| `internal/leg` (RTP jitter) | 4 | The inbound jitter estimate starts afresh on a new SSRC and on a confirmed sequence restart under the same SSRC, leaves out an unconfirmed jump's packet, and `rtpArrival` converts wall-clock time to RTP clock units without overflowing int64 where `UnixNano()*rate` would |
| `internal/sip` (refer) | 11 | Refer-To parsing (blind / attended with Replaces / no angles), Replaces.String() formatting, sipfrag status-line parsing. `BuildReferTo` assembling the Refer-To URI (Replaces first, then headers sorted by name, values percent-encoded, headers already on the target kept) and round-tripping through `ParseReferTo`. `ValidateReferToHeaders` / `ValidateReferHeaders` deny lists (dialog and routing headers and their compact forms, `body`, `Replaces`, `Refer-To`), token names, control characters in values and case-insensitive duplicates. `referRequestHeaders` adding the default `Referred-By` unless the caller supplied one |
| `internal/sip` (whatsapp) | 22 | `IsWhatsAppInvite` requires Meta From host **and** DTLS fingerprint (exact/subdomain/lookalike/case-insensitive; plain RTP after a terminating proxy does not match; the attribute counts only at the start of an SDP line, and is found inside a multipart body), `IsMetaFromHost` matching the From host alone, `WhatsAppRecipientURI` E.164 normalisation, `InviteWhatsApp` precondition checks (TLS configured, required fields) |
| `internal/sip` (custom headers) | 4 | `CustomHeaders` keeps `X-`/`P-` headers in any case keyed as received (last value wins on repeats, `nil` when none), `isCustomHeaderName` prefix table, `LookupHeader` case-insensitive lookup with exact-case precedence |
| `internal/sip` (multipart) | 10 | `ParseMessageBody` / `BuildMultipartMixed`: single-part bodies pass through byte-identically whatever the declared type, multipart SIPREC bodies split into SDP + `rs-metadata` parts (registered and legacy content types), `Content-Disposition` parsing, missing-boundary and malformed-type errors, deterministic boundaries, and `setRequestBody` emitting either a plain `application/sdp` body or a multipart one |
| `internal/siprec` (verify) | 19 | `Verify` cross-checks a metadata document against the SDP it arrived with: labels agreeing with the offer, caller/callee inverted (`participant_mismatch` from `a=ssrc cname`), cname host differing from the AOR domain, absent and non-URI cnames, duplicate labels, a label the offer does not carry, a stream the document declares that nobody sends on, a section the document is silent about (not reported — that is what a departure leaves behind), a party that has left, an offer with no labels and no offer at all (nothing to compare, so nothing reported), hostless `tel:` URIs on both sides, a disassociated sender, two participants sending on one section and the same participant listed twice, nil recording, and `aorUser` parsing |
| `internal/siprec` (merged) | 6 | `State.Merged()` renders the accumulated session as one complete document, so a partial update is checked against the whole session and not against the delta it arrived in: a join is not reported as unclaimed labels, a stream two participants claim in one document keeps its ambiguity, and a later document reassigning a stream is not treated as one. Conflict lifetime: an unrelated partial update leaves an ambiguity standing, restating the stream with one sender resolves it, and a complete document clears it along with the rest of the session |
| `internal/api` (siprec sections) | 4 | `mediaSections` reduces an offer to the sections a metadata document can be checked against: labelled sections keep their cname, unlabelled ones are dropped rather than carried on the session, and a nil offer yields nothing |
| `internal/sip` (a=ssrc) | 2 | `ParseSDP` keeps the `a=ssrc … cname:` of each m= section alongside its `a=label` — the offer's own statement of who sends on it — and `ssrcCNAME` handles attributes with no cname, no value, no attribute part, and a tab or repeated spaces before the cname |
| `internal/sip` (siprec) | 10 | `DetectSIPREC` across all three RFC 7866 signals (`Require`/`Proxy-Require: siprec` with token splitting and case-insensitivity, `Contact` `+sip.src` feature tag, rs-metadata body part), negative cases (ordinary INVITE with `Supported: siprec`, empty call), `HasOptionTag`, `UnsupportedHeader` |
| `internal/sip` (direction) | 3 | `NarrowDirection` table, and `PlanAnswer` with `MaxDirection: recvonly` forcing every accepted section receive-only (`sendrecv`→`recvonly`, `sendonly`→`inactive`) while an unset cap leaves plain RFC 3264 §6.1 mirroring untouched |
| `internal/siprec` | 14 | RFC 7865 metadata: parsing with and without the declared namespace, BOM stripping, malformed/foreign-root errors, `Marshal` round-trip, and the `State` aggregate — `complete` replaces wholesale, `partial` upserts and never deletes on absence, `disassociate-time` removes a participant and its streams, `Apply` is idempotent, `ParticipantForLabel` resolves the label→participant join, deterministic `Snapshot` ordering, nil-safety |
| `internal/leg` (siprec) | 5 | A recording session's answer is `recvonly` on every section with labels echoed and no `writeLoop` started; a `sendrecv` offer is still narrowed to `recvonly`; `streamsIndependent` gives m-line 0 its own room and role while an ordinary leg keeps the primary privileged; a rejected re-offer section closes its stream and releases its RTP port |
| `internal/sip` (tls) | 4 | `EngineConfig` TLS validation, concurrent UDP+TLS listener startup, self-signed cert handshake loopback |
| `internal/sip` (outbound tls trust) | 10 | `buildClientTLSConfig` and the `peerTrust` registry, through real handshakes: the zero value verifies at TLS 1.2+ against the system store, a missing or certificate-free `SIP_TLS_CA_FILE` fails loudly, a pinned CA still has its name checked, a SAN-less (legacy Common Name) peer is rejected even when pinned, a `peerTrust` entry exempts that host only (case- and trailing-dot-insensitive) and verification returns when it is removed, exemptions are refcounted so one trunk cannot revoke another's, an IP-dialed peer sends no SNI (chain-verified, exemption never consulted), and `InsecureSkipVerify` accepts anything |
| `internal/sip` (trunk tls trust) | 6 | `tls_insecure_skip_verify` on a trunk exempts its next hop — the outbound proxy when set, never the registrar behind it — is reported in the snapshot, is refcounted across trunks sharing a carrier, is cleared idempotently on trunk teardown, and is ignored (nothing exempted) for a non-TLS or IP-literal next hop |
| `internal/config` (sip tls trust) | 1 | `SIP_TLS_CA_FILE` / `SIP_TLS_INSECURE_SKIP_VERIFY` default to full verification and round-trip when set |
| `internal/config` (sip allowed ips) | 1 | `SIP_ALLOWED_IPS` defaults to empty and round-trips when set |
| `internal/config` (sip rtcp) | 1 | `SIP_RTCP` defaults to on and `false` turns it off |
| `internal/config` (webrtc ice timeouts) | 1 | `WEBRTC_ICE_DISCONNECTED_TIMEOUT` / `WEBRTC_ICE_FAILED_TIMEOUT` defaults, overrides, and fallback to the default on unparseable or non-positive values |
| `internal/config` (voxlock) | 1 | The `VOXLOCK_*` defaults (no model, int8, 16 ms frames, GPU `auto`, device 0, 64 GPU calls, 80 ms playout lead) and their overrides, `VOXLOCK_GPU=off` in any case |
| `internal/config` (vendor data handling) | 1 | `DEEPGRAM_BASE_URL`, `DEEPGRAM_MIP_OPT_OUT`, `ELEVENLABS_BASE_URL`, `ELEVENLABS_ENABLE_LOGGING` and `VAPI_BASE_URL` default to the global origins with opt-outs off, and round-trip when set |
| `internal/sip` (inbound auth) | 12 | `recordChallenge` WWW-Authenticate shape + nonce uniqueness; `VerifyInboundAuth` valid digest (MD5/SHA-256, password and HA1), wrong password/username → invalid, no/unknown/expired challenge → none, single-use nonce consumption, the `max_expires` TTL cap and `app_id` round-trip through the pending challenge |
| `internal/api` (inbound auth) | 14 | `HandleRegisterAttempt` always publishes the `sip.registration_attempt` event, scopes it to the binding's owning `app_id` when one exists, applies the configured fallback when undecided (reject by default, accept when configured), propagates a challenge decision (incl. `max_expires` and `app_id`), accept decision carries `max_expires` and `app_id`; `sharedAppID` resolving a registered socket's owner (agreeing, disagreeing, partly unclaimed); `registerConsultFallback` mapping (unset/unknown → reject, `accept` case-insensitive); `ChallengeRequest` validation (realm + password/ha1 required, non-negative `max_expires`) |
| `internal/api` (custom data) | 15 | `custom_data` plumbing: the `CUSTOM_DATA_MAX_BYTES` check (under/over/`0`=unlimited), omit-vs-`null`-vs-replace semantics of `applyCustomData`, the `custom_data` query-param parser (empty, valid, malformed JSON, oversize), rejection before the leg-type dispatch on `POST /v1/legs` so every type is covered, any-JSON-value acceptance, `LegView` carrying and omitting the field, `custom_data` surviving on `leg.disconnected` and being cleared afterwards, requests that fail a precondition storing nothing, the optional `/ring` body, and the `PUT`/`DELETE /v1/legs/{id}/custom-data` endpoints (replace, `null`-clears, required-field and oversize rejection, idempotent delete, mid-call change visible on the next event) |
| `internal/api` (transfer headers) | 1 | `doTransferLeg` rejecting bad `refer_to_headers` / `headers` with 400 before the leg lookup (bad name, denied header, CRLF value, duplicate, header already on `target`, `Replaces` on `target` together with `replaces_leg_id`), and letting valid ones through |
| `internal/api` (inbound transfer) | 2 | `pendingReferStore` state machine (accept vs decline/timeout are mutually exclusive; progress/complete require a prior accept; unknown-leg misses); `sipReasonPhrase` default reason phrases |
| `internal/api` (from identity) | 14 | `splitFromIdentity` splitting a `from` into the user and host of the outbound From (full SIP URI, bare user, E.164, `tel:`, `sip:alice@` with no host; port and URI params discarded; host lowercased while the case-sensitive user-part survives verbatim). `referIdentity` choosing what a REFER-originated INVITE goes out as: the referrer's trunk AOR when the leg has a trunk, its own identity when it does not, and the same fallback when the trunk ID is stale |
| `internal/sip` (from identity) | 6 | `Engine.fromIdentity` building the From and matching P-Asserted-Identity (no headers at all without a caller ID, `publicHost` as the default host, `FromHost` override, PAI tracking the From URI, tag present); `OutboundRegistration.FromHost` returning the AOR realm and not the registrar host |
| `internal/sip` (next-hop transport) | 2 | `nextHopTransport` picking the transport from the hop actually contacted: the Route when one is present (in both directions — a `sips:` Route upgrades a plain Request-URI, a plain Route keeps a `sips:` Request-URI on the default), the Request-URI when there is none, and a Route `;transport=` beating its own scheme. Plus `TestRecipientTransportDerivation`, the routeless twin of `TestRouteTransportDerivation`: sipgo leaves a `sips:` Request-URI on UDP because its upgrade only fires from TCP — which is why `Invite` sets the transport itself |
| `internal/sip` (outbound proxy) | 8 | `ParseProxyURI` accepting sip/sips with port and `;transport=`, stripping the user-part, and rejecting a bare host, a non-SIP scheme, and an empty value; `TransportForURI` (param beats scheme, `sips:` → tls); `looseRouteHeader` adding exactly one `;lr` and cloning `UriParams` so it cannot write into a URI the caller still owns. Two pinning tests record the sipgo behaviour the design rests on: an untyped `Route` header drives `Destination()` while the Request-URI survives, and a `sips:` Route does **not** resolve to TLS on its own — which is why the proxy branch calls `SetTransport` |
| `internal/sip` (trunk contact drift) | 4 | The reported `contact_uri` equals the header the REGISTER actually carries, across TLS-proxy-without-listener, TLS-proxy-with-listener, plain proxy, and no proxy. Guards a real divergence: two hand-maintained copies of the Contact builder disagreed, so the snapshot advertised `sips:` while the wire sent `sip:` |
| `internal/sip` (trunk proxy TLS) | 2 | Both `sips:` and `;transport=tls` proxies put the REGISTER on TLS and resolve to the proxy socket; and the sharp edge — with no `SIP_TLS_PORT` the Contact can only advertise the plaintext UDP socket, while with one it goes out as `sips:...;transport=tls` |
| `internal/sip` (trunk proxy) | 10 | `PeerSocket` keying on the proxy when one is set (registrar and proxy hosts deliberately differ so a wrong reach is observable) and on the registrar when not; `nextHopURI` and `nextHopSocket` (explicit port, `sip:`/`sips:` defaults, empty when unconfigured); `buildRegister` steering the REGISTER at the proxy socket with **no** pre-loaded Route while the Request-URI stays the registrar — a proxy that does not recognise the Route URI as its own forwards the REGISTER back at itself and the registration dies in silence — proven end to end by a registrar name that resolves nowhere, so the request can only arrive if the proxy socket is the destination; `buildDigestResponse` computing against the registrar and never the proxy (RFC 3261 §22.4); `Snapshot` reporting the effective hop and omitting it when unset |
| `internal/sip` (trunk inbound match) | 10 | `LookupInbound` resolving the trunk behind an inbound INVITE: a lone trunk on the socket (exact and host-only) is unique; trunks sharing a socket are told apart by Request-URI user (Contact user), then To AOR, then To user; an exact port match beats a host-only one; an undecidable shared socket still returns a trunk but reports it as not unique, so the leg does not inherit that trunk's `app_id`; unknown and empty hosts return nil |
| `internal/sip` (trunk source match) | 3 | `LookupInbound` with `ip_ip` trunks: a prefix-only match is unique, the longest prefix wins, a peer literal matches on and off its port, a registered trunk's socket or host beats a shorter prefix, a v4-mapped source and an IPv6 prefix both match, equal prefixes are narrowed by To AOR then To user and are otherwise not unique, and a hostname source matches nothing. `IPIPTrunk.MatchInboundSource` (the proxy is never a source). `ParseSourcePrefixes` (masking, v4-mapped entries unmapped, duplicates dropped, empty and hostname entries rejected) |
| `internal/sip` (ip_ip trunk) | 7 | Identity (`PeerSocket` stays the peer behind a proxy, username defaults to the AOR user); `OutboundRoute` omitting the Route only when the recipient shares the peer's host, port and transport, and a `sip_register` trunk omitting its registrar Route under the same rule; snapshot without the password; per-trunk TLS trust on the peer or on the proxy in front of it; `uriSocket` / `sameSocket` |
| `internal/sip` (ip_ip health check) | 6 | `optionsReplyIsUp` (404/405/401/501/603 up; 408 and other 5xx down). Against a fake OPTIONS peer: up → 503 → 404 publishes exactly up, down, up with status and `last_error` following, and repeat pings publish nothing; a silent peer is `timeout` with no status code; `Stop` mid-ping returns at once and publishes nothing; interval 0 sends nothing; with a proxy the OPTIONS is delivered to the proxy socket with the peer as Request-URI, no Route, and the trunk AOR as From |
| `internal/sip` (registrar app ownership) | 3 | A refresh without `app_id` keeps the binding's owner and every `sip.registration_active` carries it; `AppIDFor` resolves by exact contact, falls back to the app shared by all of the AOR's bindings, and returns none when they disagree or the AOR is unknown; `LookupBySocket` returns every binding from a host:port and nothing for another port or an empty socket |
| `internal/sip` (client NAT) | 3 | Against a fake registrar: the REGISTER's Via carries `;rport` (RFC 3581) while its sent-by stays pinned to the advertised host:port — outbound requests leave from an ephemeral socket, so a registrar answering to sent-by rather than symmetrically black-holes the response and the trunk sits out Timer_B. Plus `registerOnce` reporting a digest-retry transport failure instead of dereferencing the nil response a timeout returns (a registrar that challenges then goes silent used to panic the process). Plus the `SIP_DEBUG` wire dump of an outbound REGISTER carrying the Via sipgo actually sent — the dump was taken before `client.Do`, which is where the Via is added, so every logged REGISTER was Via-less and `;rport` was invisible in the logs someone reads to diagnose a registration failure |
| `internal/api` (outbound proxy) | 11 | Precedence resolved through `applyFromIdentity`: trunk proxy beats `SIP_OUTBOUND_PROXY`, the global default fills in for an unmatched or absent `from`, and it never displaces a matched trunk's registrar `RouteURI` (the backwards-compat guarantee). A malformed `SIP_OUTBOUND_PROXY` degrades to no proxy rather than failing the call; a malformed per-leg or per-trunk `outbound_proxy` is a 400; an unconfigured trunk view omits the key |
| `internal/api` (ip_ip trunk) | 5 | `POST /v1/sip/trunks` for `ip_ip`: created against a real engine and read back (user part of `peer_uri` dropped, effective `inbound_sources`, no password); a validation table for every 400; the 64-entry cap; adoption of `SIP_OUTBOUND_PROXY` without the proxy becoming an inbound source |
| `internal/api` (trunk_id) | 2 | `applyFromIdentity` with an explicit trunk: it beats a `from` match, an empty `from` takes the trunk AOR (and stays empty without one), caller `auth` wins, no Route when the recipient is the peer, the global proxy does not displace a routeless trunk, the trunk proxy applies, and an `ip_ip` trunk is matched by its AOR; `POST /v1/legs` with an unknown `trunk_id` is 404 and creates neither leg nor room |
| `internal/api` (media path loss) | 5 | `pcDisconnectReason` passing `peer_closed`/`dtls_failed` through while ICE causes keep each leg type's existing reason; `whatsAppMediaLost` tearing a WhatsApp leg down after the BYE grace on a peer close, yielding to a hangup that lands inside the grace (one `leg.disconnected`, reason `remote_bye`), acting immediately on ICE failure, and ignoring a not-yet-assigned leg |
| `internal/api` (webrtc ice restart) | 3 | `doWebRTCICERestart` returning an answer with new ICE credentials for the same leg and a fresh candidate round; 404/400 for an unknown leg, a non-WebRTC leg, malformed or empty SDP and unchanged ICE credentials, leaving the leg registered; `leg.ice_interrupted` / `leg.ice_restored` present in `EventsMetadata` |
| `internal/api` (amd driver) | 14 | Push-mode `amdDriver`: frames classified inline on the leg's readLoop, the wall-clock `watch` goroutine exits on leg teardown without publishing, exactly one `amd.result` per call, the machine+beep `pending` handshake (deadline firing mid-verdict defers the publish rather than dropping it), and tap-ownership gating so a superseded analysis publishes nothing and cannot clear the live tap; a verdict reached inside a filter-chain tap's own `Write` (a roomless leg with corrective filters) publishes `amd.result` and clears the tap without deadlocking the leg's readLoop; a verdict reached inside a room ingress chain's observer call (a leg in a room) publishes `amd.result` and detaches the observer without deadlocking the room's read loop; a room observer cleared by a verdict and the leg's teardown at once is detached exactly once, with one caller owning the clear |
| `internal/api` (storage resolution) | 8 | `resolveStorage` for a per-request S3 backend: the operator's insecure-endpoint decision is inherited from server config and cannot be overridden per request, an absent bucket fails record-start while an inconclusive probe proceeds, the configured budget and the caller's own deadline each cut an unanswered probe short, and `S3_REQUEST_PREFLIGHT_TIMEOUT=0` skips the probe entirely. A VSI record-start against a black-holed endpoint returns on that budget rather than stalling the connection's recv loop. For GCS: `storage=gcs` resolves to the server-level backend, errors when configured nowhere, prefers a request-supplied `gcs_bucket` over the server-level one, and releases a per-recording backend once its uploads are done while leaving the shared server-level ones open |
| `internal/api` (stt turn events) | 12 | Provider selection (`deepgram_flux` resolves to the Flux transcriber and shares `DEEPGRAM_API_KEY` with `deepgram`; `speechmatics` resolves to the Speechmatics transcriber against `SPEECHMATICS_API_KEY`); `STTRequest`→`stt.Options` mapping including pointer semantics (`endpointing: 0` is not the same as absent) and the 400s for out-of-range thresholds; `attachSTTSinks` publishing `stt.text` with `speech_final` and `stt.turn` with seconds converted to milliseconds; the cross-wiring guard — a room shares one `Options` template across its legs, so the callbacks must bind to a per-leg copy or every leg's events would go to whichever started last; and `stream_id` carried on both events, empty for a leg participant and set for one of a leg's streams, without which a recording session's two parties arrive indistinguishable |
| `internal/api` (tts preflight) | 11 | Stage → `tts.staged` → commit → `tts.started`/`tts.finished`; commit before synthesis finishes returns 200 and plays when the audio lands; discard aborts the in-flight synthesis and publishes `tts.discarded{reason:"app"}`; TTL expiry and leg teardown publish `expired`/`leg_gone`; the per-leg cap refuses with 409 rather than evicting; double commit, commit-after-expiry and discard-after-commit error codes; a synthesis failure publishes `tts.error` with the synthesis category and no `tts.started`; oversize audio is `permanent_input`; a committed utterance is stoppable through `leg_play_stop` with the same `tts_id`; `pcmDurationMs` across rates and container formats |
| `internal/api` (room mix lifetime) | 1 | The room mix capture outlives the leg that was alone in the room when the recording started: cancelling that leg's context, as a hang-up does, leaves the recorder running while another leg is still in the room |
| `internal/api` (room-scoped cleanup) | 3 | Every path that empties a room finalizes its recording: removing the last leg, moving the last leg to another room, and deleting the room. Each starts a real recorder through `doStartRecordRoom` and asserts it is unregistered and `recording.finished` published, so leaving the recording running fails as loudly as leaking the map entry |
| `internal/api` (room recording stop races) | 2 | `stopAll` waits for a leg whose own stop has taken its recorder and is still finalising the file, so a hang-up followed at once by a room stop does not merge without that leg (the capture is held open by a gated reader to force the order); two stops of one room recording at the same time publish `recording.finished` once, with the multi-channel result, and the second reports nothing to stop |
| `internal/api` (vsi write deadline) | 7 | A VSI client that stops draining is disconnected instead of pinning the handler: an end-to-end stalled reader is hung up on and the disconnect logs `reason=write_timeout`, the recv loop's pong reply is deadline-bounded both standalone and interleaved into a fragmented message, and `vsiExitReason` lets only a write *timeout* override the read classification |
| `internal/api` (agent playout buffer) | 6 | `streamBuffer` serves two consumers with different clocking needs: `Read` keeps its frame-interval pacing for the room path, where the mixer's lossy incoming channel drops what arrives early, while `ReadUnpaced` — the leg-agent path, whose sink already blocks for backpressure — returns buffered frames as fast as they arrive, closes with `io.EOF` (partial frame first) and accepts an empty slice. `DiscardBuffered` drops pending speech, both on an open buffer (later writes still play) and on a closed one (the next read is `io.EOF`). The leg shape is asserted end to end: reading unpaced saturates the bounded sink that `sip_leg`'s writeLoop drains, giving a late reader a full cushion of frames to be late against, which a reader capped at the consumer's own rate can never build |
| `internal/api` (agent detach) | 2 | An explicit detach (`DELETE /agent`, leg teardown) with 5 s of speech still buffered drops it and returns only after the leg forwarder has exited, with no frame written afterwards, so audio started next cannot interleave with the agent; a natural session end still drains everything buffered |
| `internal/api` (leg recording app_id) | 4 | `recording.finished` carries the leg's `app_id` when the stop is given a leg that is no longer in the leg manager, as on `DELETE /v1/legs/{id}`, and when the API stop finds the leg by ID; both for a stereo leg recording and for a SIPREC session recording |
| `internal/mixer` (mixTick) | 3 | Comfort noise is generated once per tick and shared: every silent listener gets the same non-silent frame, and a listener with real audio gets none added. The per-listener mix is byte-identical to a naive reference sum over five ticks of clipping-level audio, covering full-mesh listeners (served as global sum minus self), a whitelist listener, a muted source, per-leg inject, and the room tap; and scratch reuse never overwrites an outgoing frame an earlier tick already handed off |
| `internal/mixer` (gap concealment) | 5 | `MarkConcealGaps`, tick by tick at 8, 16 and 48 kHz: a tick with nothing queued from a marked participant plays a substitute made from the audio before it, with no step at either edge above 1.5 times the largest step in the signal and a level between half and 1.2 times the frame before; the frame after the gap is cross-faded in its first half only and every other frame is untouched; the participant's own tap gets the same concealed and cross-faded frames; `starved` still counts the tick. Five empty ticks fade without the level rising, are silent from 60 ms, and the first frame after them is untouched. A stream with no empty tick is byte-identical. A participant that is not marked plays silence, as before. Through the real 8 to 16 kHz conversion, with the leg doing what a SIP leg does when it passes over a hole (its decoder conceals the lost frame unplayed and the gap filler cross-fades the next frame in from that substitute), at five loss positions covering every phase of a 440 Hz tone: with `ResampleOverlap(8000, 16000)` (128 samples) the substitute runs on over the stale start of the frame after the gap, with no step above the bound, no 5 ms window under 75% of the tone, and the frame untouched after the 8 ms cross-fade; with no allowance a 5 ms window falls under 70%, which proves the test |
| `internal/mixer` (framing) | 4 | The read loop assembles a whole mix frame from a source of any packetisation (10/20/30/40 ms, changing mid-stream, and sizes that divide into no whole number of frames), asserting the audio arrives complete and in order rather than merely in the right quantity; short reads are counted; the partial frame at end of stream is dropped rather than queued short; and a source returning `(0, nil)` forever does not wedge the loop |
| `internal/mixer` (restart safety) | — | The stop channel is captured per goroutine at spawn time under the mixer lock. A remove-then-re-add that stops and restarts the mixer used to have the new `AddParticipant` rewrite `stopCh` while a winding-down `readLoop` still selected on it — a data race the `-race` build catches via `TestRemoveStreamIfParticipant_PointerElection`. |
| `internal/room` (leg streams) | 14 | `StreamParticipantID`/`SplitStreamParticipantID` round-trip and leave every existing participant namespace (UUID, `__bridge:`, `ws-`, `agent-`, `tts-`) unmatched; `AddLegStream` uses the stream's own sample rate rather than the leg's, mutes a sendonly stream as a source and deafens a recvonly one, refuses the primary and inactive streams, and keeps the mixer alive for a stream-only room; `RemoveLegStream` clears the stream's room; `RemoveStreamIfParticipant` elects on the participant pointer so a stale teardown cannot evict a successor; removing a leg takes its streams in that room; **sibling suppression** — a leg never hears its own secondary streams even under full-mesh routing, while unrelated legs stay full mesh; streams carry their own role in the routing matrix; `Manager.SetLegStreamRole` recomputes the matrix in place without the stream leaving the room, errors on an unknown leg or stream, and still records a role for a stream not currently in a room |
| `internal/room` (stream participants) | 2 | `StreamParticipants()` enumerates a room whose only audio sources are a leg's attached streams and no leg participant at all — the shape of a recording session, and the one that used to read as an empty room — carrying each stream's leg, stream and role, ordered by participant ID so one transcriber per entry starts the same way every run |
| `internal/room` (leg.left_room app_id) | 2 | `Manager.RemoveLeg` takes the `app_id` on `leg.left_room` from the participant it removed, so the event is still tagged when the leg has already left the leg manager |
| `internal/leg` (media streams) | 8 | Per-stream direction gating (`sends`/`receives` so a recvonly stream runs no writeLoop), DTMF receive PTs default to 100/101 when the peer advertised none and follow the negotiated PTs when it did (incl. reset on renegotiation), primary stream always initialized and registered, `closeStream` removes a secondary stream, tombstones its m-line slot, releases its RTP port, and is a no-op for the primary |
| `internal/leg` (answer negotiation) | 6 | `negotiateInboundAnswer` answers a two-`m=audio` offer with two sections, both accepted (distinct ports, `a=recvonly` mirroring, `a=mid`/`a=content`/`a=lang` echoed); single-stream offers answer with no unsolicited `a=mid`; `a=rtcp-mux` is answered only when offered (RFC 5761 §5.1.1) and a later hold re-INVITE follows suit; an offer listing telephone-event at 48 kHz and 8 kHz is answered with the one at the selected codec's clock rate; no common codec fails; video is port-0 rejected under `SIP_SDP_STRICT_MLINE_ANSWER` |
| `internal/leg` (re-offer) | 7 | `ApplyRemoteOffer` re-applies the peer's media address on a re-INVITE (the regression guard for one-way audio after an SBC re-anchor), mirrors the offered direction into the answer, no-ops on a bodyless session-timer refresh, still answers a malformed offer; `applyAnswer` re-applies the address from a 200 OK to an offer we sent; `matchRemoteStream` prefers `a=mid` over m-line position; `adoptOutboundStreams` drops and tombstones a stream the peer answered with port 0 while the call continues on the primary |
| `internal/leg` (session timer) | 8 | Which side refreshes follows the leg's direction: `refresher=uas` on an inbound leg and `refresher=uac` on an outbound leg both mean VoiceBlender refreshes, and the other two pairings leave it to the peer. The refresh SDP repeats the direction the call already has: `sendrecv` when not held, `sendonly` after a local hold (also when the peer's answer carried no SDP), `recvonly` while the peer holds us. `ResetSessionTimer` follows the timer a re-INVITE or UPDATE from the peer agreed: the role moves either way on inbound and outbound legs (VoiceBlender is the UAS of that request on both), a new interval replaces the old one, a held leg follows too, a timer first agreed in mid call starts, and nothing changes before the answer or after hangup. A request from the far end with no `Session-Expires` turns the timer off. The 2xx to a re-INVITE we sent settles the timer the same way, with VoiceBlender as the UAC of that request: the role stays, moves to us or moves away on inbound and outbound legs, a new interval applies, and a 2xx without `Session-Expires` turns the timer off. After our refresh fails, the expiry replaces only the timer that fired the refresh: if a request from the far end armed a new one meanwhile (glare, then 491), that timer stands, and nothing is armed once the timer is off |
| `internal/leg` (opus) | 3 | `configureOpus` records the configured bitrate capped by the peer's `maxaveragebitrate`, and its `maxplaybackrate`, and leaves other codecs alone. A re-offer that only changes the peer's Opus limits rebuilds the encoder at the new bitrate without reporting a rate change; the same re-offer again leaves it be. `PCMedia` starts at `OpusBitrate` and follows the limits in a pion offer's Opus fmtp |
| `internal/leg` (hold) | 6 | An offer with no direction attribute is sendrecv and takes a held call off hold; the hold callbacks fire only on a change; an unhold requested while the hold re-INVITE awaits its answer is sent after it, and the last of many requests wins; a ringing leg cannot be held. A call we hold stays held through the peer's re-offers that are not holds themselves (`recvonly`, as a session refresh during our hold offers, `sendrecv`, none), and only our unhold ends it |
| `internal/sip` (opus) | 1 | `OpusSendParams`: the configured bitrate (0 gives the default, out-of-range clamps), lowered to the peer's `maxaveragebitrate` but never raised and never below 6000, `maxplaybackrate` passed through; parameter names are case-insensitive and malformed values ignored |
| `internal/sip` (session timer) | 8 | `ParseSessionExpires`, `ParseMinSE` and `FormatSessionExpires` tables, with `Refresher=UAS` read case-insensitively. `requestedSessionTimer` reads the timer a re-INVITE or UPDATE asks for: nil with no header or a bad interval, a named refresher kept as it is, and with none named `uac` (the sender) only when the request carries `Supported: timer`, otherwise `uas`. The interval is raised to 90 s, or to the request's `Min-SE` if that is higher, as on the initial INVITE. `SessionTimerHeaders` adds `Require: timer` when the 2xx names `refresher=uac`, and only then. `SessionRefreshHeaders` gives `Supported: timer` and `Session-Expires` for a request we send. `AnsweredSessionTimer` reads the 2xx to our INVITE: nil with no header or a zero interval, the refresher read case-insensitively, and `uac` (us) when none is named |
| `internal/leg` (codec renegotiation) | 8 | Mid-call re-INVITE onto a different codec: the encoder, decoder, framing and jitter-buffer geometry follow what the answer accepted (before, the leg answered "yes, G.722" and carried on decoding PCMU), and the room is told the rate moved; a re-offer of the running codec changes nothing and reports no rate change, which is what hold, unhold and SBC re-anchors send; an AMR-WB `mode-set` narrowing rebuilds the encoder without moving the rate, so nothing downstream is touched, as does an AMR-NB re-offer changing only `mode-change-period`/`mode-change-neighbor` (and an AMR stream runs the DTX session codec); queued old-rate PCM is dropped on a rate change; and the frame channels and RTP socket survive, because the room's reader is bound to the one and the peer already has the other in its SDP |
| `internal/leg` (re-INVITE during media) | 3 | A leg whose media loops run against a loopback RTP peer: hold, resume and telephone-event re-offers are applied while audio is being decoded and another goroutine polls `SampleRate`, `RTPStats` and `StreamMedia`. Run under `-race` this fails if the loops or the pollers read the fields an offer rewrites instead of the published codec state; and a re-offer that changes only the set of accepted telephone-event payload types reaches the running read loop, with the old default payload type no longer reported; and with a jitter buffer and no audio arriving, the silence the pop loop emits follows a rate change in both directions (320 bytes at 8 kHz, 640 at 16 kHz), again without reading what the offer rewrites |
| `internal/leg` (write loop errors) | 2 | A send that fails for a while (the remote moved to port 0, then back) costs those frames only: RTP resumes once sends work again. A closed RTP socket, which is how a removed stream is stopped, still ends the stream's `writeLoop` |
| `internal/leg` (amd tap) | 1 | `ClearAMDTapIf` only clears the writer it was given, so a superseded AMD analysis cannot rip out the tap a later start installed |
| `internal/leg` (AMR DTX) | 8 | `gapFiller`: built only for decoders with `DecodeGap`; a short hole is concealed when the next packet shows it, a late or duplicate packet is dropped, a long jump or a new SSRC resyncs without filling; in DTX, comfort-noise frames are due one per 20 ms behind a 20 ms slack, an on-time SID update fills the last interval on arrival, fills stop after `gapMaxFill` frames without a packet and as soon as speech resumes. Over real loopback RTP: a silent AMR-WB `writeLoop` sends SID updates only (timestamps skip whole frames, sequence numbers stay contiguous) and speech afterwards brings back ~50 packets/s with the marker bit on the talkspurt; a `readLoop` fed by a DTX peer delivers one frame per 20 ms with comfort noise |
| `internal/leg` (loss concealment) | 16 | Through the `gapFiller` with real decoders, as `readLoop` drives it: one lost packet and a burst of three on PCMU, PCMA and Opus come out as one frame per 20 ms with no step at either edge above 1.5 times the largest step in the signal and a level that never rises across the gap; with no loss every frame is what the plain decoder gives and none is added; a hole of four frames is not filled and the frame after it is untouched; an Opus frame is rebuilt from the next packet's in-band redundancy. Through a jitter buffer and the `playoutConcealer`, tick by tick: the same losses are concealed at 8 kHz and 48 kHz when their turn to play comes, a stream with no loss plays byte-identical, a stream that stops fades out within 60 ms then plays silence and its first frame after the pause is untouched, and the tick before the first packet and a lost G.722 frame stay silent. Over real loopback RTP: a `readLoop` without a jitter buffer delivers a frame for every interval of a PCMU and an Opus stream with four packets missing; with a jitter buffer it puts the Opus decoder's own concealment in each lost packet's slot, in sequence number order, and the frame after a loss stays within 25% of the signal (it is 59 to 74% off when the decoder is not told of the loss), while a lost PCMU packet leaves its slot empty for the playout concealer; a `popLoop` with a 40 ms buffer plays concealment, not silence, for every tenth packet lost. With the buffer off and a mixer attached, the `gapFiller` fills a hole only while a frame of the stream is waiting to be played; with none waiting it passes over the hole and still tells the decoder of every lost frame; with no mixer, or one that reports nothing, it fills as before. The frame after a passed-over hole has its first 4 ms cross-faded in from the substitute for the hole's first frame, once, and is untouched after that; the join is dropped once a later hole is filled. Delay across a loss, through the real read loop, for a consumer that takes one frame per tick from the leg's queue as the mixer does: no case of one, two or three lost PCMU packets with none, one or two frames in hand makes the audio after the loss later; one lost with two in hand plays the fill and keeps the delay; one lost with one in hand, and two lost with one or two in hand, pass over the hole and play the audio after it sooner; the tap hears what is queued; a hole of four frames is not filled |
| `internal/sip` (multi-stream SDP) | 26 | `ParseSDP` keeps every `m=audio` section and every `m=` line of any kind (`Audio[]`/`MLines[]`/`PrimaryAudio`), picks the first non-rejected section as primary, errors only when all audio is rejected, parses `a=mid`/`a=label`/`a=content`/`a=lang`/`a=rtcp-mux`, inherits session-level direction and lets media-level override it; legacy scalars stay in sync with the primary stream; `AudioByMID`, `MirrorDirection` (RFC 3264 §6.1 pairing), `HoldDirection`; `AudioTransportAcceptable` reports, per `SIP_SRTP` mode, whether any active audio section has an allowed transport (plain `RTP/AVP`, SDES `RTP/SAVP` with a supported suite; never `SAVP` without crypto or DTLS `UDP/TLS/RTP/SAVPF`), counting a port-0 section as inactive |
| `internal/sip` (SDP goldens) | 10 | Byte-identity of the single-stream offer/answer/re-INVITE SDP across the multi-stream refactor (PCMU/PCMA, Opus, AMR-WB, rejected `m=text`, RTT); multi-section rendering with `a=mid`/`a=label`/`a=content`/`a=lang`; port-0 rejection sections; round-tripping our own multi-stream offer back through `ParseSDP` |
| `internal/sip` (m-line table) | 9 | `MLineTable` append-only slots (count never shrinks, RFC 3264 §8), tombstones persist with port 0 and keep their mid, `ByMID`/`ByStreamID`/`Slot` lookups, `ActiveAudio`/`ActiveAudioCount` excluding tombstones, `MintMID` collision avoidance and `ReserveMID`, `LocalStreams` hold transform without mutating stored intent, `skipMedia` filtering |
| `internal/sip` (answer planning) | 9 | `PlanAnswer` emits one plan per offered `m=` section in order; accepts every offered audio section, echoes peer-disabled sections, rejects `no_common_codec` per section, omits vs. port-0-rejects video depending on `StrictMLines`, skips the RTT section, applies the preferred codec only to the first stream, mirrors offered directions |
| `internal/sip` (RTP I/O) | 5 | `ReadRTPInto` reuses one packet and buffer, latches the remote to the packet source and re-latches after a later `SetRemote`, and rejects RTCP muxed on the RTP port and STUN (version bits not 2) without latching to it; `ReadRTP` still returns packets that own their payload; `WriteRTPBuf` round-trips header and payload and is allocation-free with a reused buffer |
| `internal/sip` (dtmf) | 11 | RFC 4733 packet generation (7-packet sequence, marker bit, duration units at 8 kHz vs AMR-WB 16 kHz), `TelephoneEventClockRate` per codec (incl. G.722's 8 kHz RTP clock despite 16 kHz sampling), offer/answer/re-INVITE advertise telephone-event at the codec's clock rate (16 kHz for AMR-WB, 8 kHz for G.722), `ParseSDP`/`DTMFPTForRate` capture the remote telephone-event PT and rate; `DTMFEventForCodec` picks the telephone-event at the codec's RTP clock rate and falls back to the lowest PT; an Opus section never repeats a telephone-event payload type or the 48 kHz rate; `OmitRTCPMux` drops `a=rtcp-mux` per section, in answers and re-INVITEs |
| `internal/sip` (AMR SDP) | 16 | AMR-WB and AMR-NB rtpmap/fmtp rendering (`octet-align`, `mode-set` echoed in answers, none in offers), `mode-set` parsing and clamping of the configured mode ceiling, octet-align detection, `ParseSDP` capture of the AMR fmtp, and `mode-change-period`/`mode-change-neighbor` parsing (case- and space-tolerant; anything but `2` / `1` means the default) |
| `internal/sip` (inbound dialog Contact) | 2 | `inboundDialogContact` follows the transport the INVITE arrived on: UDP keeps the default Contact, TCP adds `;transport=tcp`, TLS names `SIP_TLS_PORT` with `;transport=tls` (or `sips:` for a `sips:` Request-URI) and falls back to the default with no TLS listener; a `SIP_LOCAL_NETS` peer still gets the local address; `appendDialogContact` keeps the transport on a later re-INVITE |
| `internal/sip` (source allowlist) | 7 | `SIP_ALLOWED_IPS`: `ParseAllowedSources` (literals, CIDRs, host-bit masking, IPv4-mapped entries, any `/0` entry or an empty list meaning accept-all, malformed entries rejected), source matching (IPv4-mapped and zoned sources, unparseable sources refused), and the UDP pre-parse filter (responses and stream transports pass). Against a real engine listening on UDP, TCP and TLS at once: an unlisted source's OPTIONS, INVITE, REGISTER, BYE and unregistered MESSAGE draw **no bytes** on any transport (no `100 Trying`, stream connection left open); a listed source, the empty list and `0.0.0.0/0` get `200` and a `405` with `Allow` on every transport; one dual-stack engine serves `::1` while dropping `127.0.0.1`; a UDP request with no `CSeq` from an unlisted source gets no stateless `400` |
| `internal/leg` (SDES-SRTP) | 10 | An `RTP/SAVP` offer is answered `RTP/SAVP` with our own key under the offered tag and keys the primary session; `RTP/SAVPF` is echoed and survives into the hold re-INVITE; `required` refuses a plain offer, `disabled` an SRTP one, `optional` keeps a plain one plain; a re-offer keeping the suite keeps our key, a new suite gets a new key, and a plain re-offer drops SRTP; the answer to our hold re-INVITE applies the peer's new key without touching ours; `offeredTextMLine` applies the SRTP policy to the text section (plain or keyed `RTP/SAVP` under `optional`, keyed only under `required`, plain only under `disabled`, never `RTP/SAVP` without a key); an `RTP/SAVP` text section is answered with its own key, separate from audio, echoes `a=rtcp-mux` when offered and keeps both through the hold re-INVITE; a text re-offer keeping the suite keeps our key, a re-offer without `a=rtcp-mux` turns text RTCP off, the answer to our re-offer re-keys the peer's side, and a plain re-offer drops text SRTP; under `optional` plain text beside SRTP audio is answered plain, under `required` it is not carried; `SetSRTPMode` replaces the policy and ignores an empty value; `Streams()` reports `SRTP` for a keyed stream and not for a plain one |
| `internal/leg` (RTCP) | 2 | RTCP multiplexing follows offer/answer: an offer with `a=rtcp-mux` muxes, one without does not, a re-offer dropping it moves RTCP off the RTP port, and an answer cannot turn it back on when our re-offer left it out; `setPrimaryRTCPMux` reads the answer's first audio section |
| `internal/api` (SDES-SRTP) | 3 | `srtp` on `POST /v1/legs` resolved against `SIP_SRTP`: default per mode, opt-in under `optional`, 400 for `true` under `disabled` and `false` under `required`, and `rtt` allowed with SRTP; a stream view carries `srtp: true` for an encrypted stream and omits the field for a plain one |
| `internal/api` (SRTP per trunk) | 3 | `outboundSRTP` resolves against the trunk's `srtp` when it has one (relaxing `required`, tightening `optional`, allowing an opt-in under `disabled`), and its 400s name the trunk; a trunk without `srtp` follows `SIP_SRTP`; `applyFromIdentity` carries the trunk's policy into the INVITE options (so REFER-originated calls get it too); `POST /v1/sip/trunks` rejects an unknown `srtp` with 400 |
| `internal/api` (call quality) | 1 | `leg.disconnected` carries `quality.outbound` only once the leg has an RTCP report on its sent audio, with every field mapped through to the JSON |
| `internal/leg` (pcmedia) | 9 | Codec-driven PeerConnection construction, SampleRate wiring, idempotent `Start`, ICE candidate drain, two-peer ICE+DTLS-SRTP loopback with PCM round-trip, `OnDisconnect` on peer close and DTLS handshake failure but not on local close |
| `internal/leg` (pcmedia ice restart) | 5 | `RestartICE` on a live two-peer loopback: new ICE credentials in the answer, a fresh candidate round through `DrainLocalCandidates`, and PCM still arriving afterwards, both while connected (no callbacks) and after an interruption (`OnInterrupted` then `OnRestored`); `OnDisconnect("failed")` only after `OnInterrupted` when the peer never restarts; `OnDisconnect("disconnected")` without `TolerateICEDisconnect`; rejection of offers that are malformed, keep the ICE credentials, or arrive before any negotiation |
| `internal/leg` (whatsapp) | 6 | Outbound starts `connected`, inbound starts `ringing`, `RequestAnswer` rejects outbound and is idempotent, `Hangup` is idempotent, `SIPHeaders` propagation, Leg interface compliance |
| `internal/leg` (websocket) | 4 | Outbound lifecycle (ringing → connected via `AttachTransport`, audio + text round-trip, ClaimDisconnect single-flight, Hangup); inbound auto-connect with header capture (X-/P- filter); SendText returns `ErrRTTNotNegotiated` when RTT is disabled; SendDTMF returns "not supported" |
| `internal/wsmedia` | 14 | Framing (binary s16le and json_base64 round-trips), streamBuffer drop-on-overflow + paced read + Close, Transport echo loopback for both wire formats, text round-trip, hangup frame closes peer, context cancel exits loops, ingress overflow drops increment counters, SendStructured for vendor control messages, write deadline trips after `WriteTimeout`; a reader that stalls for 200 ms reads back to back through the frames that piled up, down to the playout lead when there is one, while frames the producer sent late are still handed out a frame per 20 ms |
| `internal/wsutilx` | 14 | Shared WebSocket helpers: read-deadline arming and `WatchCancel`, `WithBuffered` serving bytes the dialer buffered alongside the handshake before reading the socket, and `LockedWriter` — every write arms a write deadline (a peer that never drains returns `os.ErrDeadlineExceeded` instead of blocking), concurrent writers never overlap inside `conn.Write` so frames stay intact, the client constructor masks frames while the server constructor does not, the first failure is latched so a poisoned mid-frame stream is never appended to, and a server writer's `onFail` teardown hook runs exactly once on that first failure and never on a healthy write |
| `internal/stt` | 55 | Deepgram v1/Flux URLs honour `DEEPGRAM_BASE_URL` and append `mip_opt_out=true` when opted out; ElevenLabs STT URL honours `ELEVENLABS_BASE_URL` and `enable_logging=false`. Azure framing/full-flow against a mock WS server, transcript and DTMF log-level redaction, and per-provider WebSocket guards covering all five providers: every send loop returns on a wedged write rather than pinning its goroutine, and every recv loop logs the peer's close code and reason. Turn detection: `emitTranscript` sink selection (the detail callback supersedes the positional one and never doubles up); `buildDeepgramV1URL` byte-identical to the pre-tuning URL when no new option is set, `utterance_end_ms` forcing `interim_results=true` on the wire while interims stay suppressed locally unless `partial`; Deepgram dispatch separating `is_final` from `speech_final` and routing `UtteranceEnd` (whose `channel` is an array, not an object) to a turn event with no transcript; Deepgram Flux `buildFluxURL`, the full `StartOfTurn→Update→EagerEndOfTurn→TurnResumed→EndOfTurn` sequence with and without partials, `EagerEndOfTurn` never surfacing as `is_final`, error frames not killing the recv loop, `*FluxTranscriber` deliberately not implementing `Finalizer`, and the 80 ms send cadence held against a 20 ms-granularity reader (plus the partial tail flush). Speechmatics: `buildStartRecognition` mapping and clamping (`utterance_end_ms`→`end_of_utterance_silence_trigger` in seconds capped at 2 with `0` disabling turn detection, `endpointing`→`max_delay` clamped into 0.7–4 with `0` falling back to the vendor default, keyterms→`additional_vocab`, and Flux-only options ignored rather than rejected); an utterance spanning two `AddTranscript` segments joined into one `end_of_turn` transcript with punctuation results excluded from `words` and the accumulator reset between turns; partials suppressed unless `partial` while turn events are emitted regardless; no final ever claiming `speech_final`; an `Error` frame not killing the recv loop and `EndOfTranscript` ending it; `ForceEndOfUtterance` written verbatim with the socket surviving it, erroring before Start and after teardown; and `EndOfStream` carrying a `last_seq_no` equal to the audio frames actually written, on both reader close and context cancel |
| `internal/agent` | 20 | Deepgram `Settings` always carry `mip_opt_out: true` when `DEEPGRAM_MIP_OPT_OUT` is set, even over a request's own `settings`, and are untouched otherwise; the Voice Agent URL follows `DEEPGRAM_BASE_URL`. Per-provider WebSocket guards for Deepgram/ElevenLabs/Pipecat/VAPI agent sessions: send loops unblock on a wedged write (VAPI included, whose write was previously neither serialized nor bounded), and recv loops log the peer's close code and reason. ElevenLabs `interruption` discards the speak writer's buffered audio and ignores late audio of the interrupted response (`event_id` ≤ the interruption's); Pipecat `InterruptionFrame` and VAPI `user-interrupted` discard it too. The Pipecat recv loop is fed frames hand-encoded to upstream's `frames.proto` layout, so RTVI `MessageFrame{data}` transcripts and interruptions are checked against the real wire format rather than the vendored proto. A server that sends its first frame in the same write as the 101 handshake response (Pipecat, VAPI) still has that frame delivered rather than lost in the dialer's buffer |
| `internal/api` (agent replacement) | 3 | A leg agent is detached and another attached while the first session is still returning: the first session's exit leaves the second agent attached, running and connected, and the second agent still detaches. A session returns only when its send loop next reads leg audio, so the leg audio is paused across the swap. The same for a room agent, where the first session's exit is held in its `agent.disconnected` event until the second agent is attached. A leg agent session that ends by itself still frees the leg for the next agent |
| `internal/api` (leg STT restart) | 2 | Leg STT is stopped and started again while the first transcriber is still returning (leg audio paused across the restart): the first transcriber's exit leaves the second one registered, and it still stops. A transcriber that ends by itself still frees the leg for the next one |
| `internal/providercfg` | 8 | Vendor origin handling: default, EU, bare-host, `wss://` and plain-`http` proxy origins map to the right REST and WebSocket bases with trailing slashes trimmed; the Deepgram Voice Agent stays on `agent.deepgram.com` for the default origin and moves under the API host otherwise; the VAPI call endpoint is `<origin>/call` for the default, bare-host and plain-`http` origins. |
| `internal/tts` (vendor URLs) | 2 | Deepgram `/v1/speak` and ElevenLabs `text-to-speech` URLs follow the configured origin and carry `mip_opt_out=true` / `enable_logging=false` only when configured. |
| `internal/lkmedia` | 62 | LiveKit signaling and transport: token minting, SDP fixups, audio level parsing, config validation, transport lifecycle — plus signal WebSocket guards: `send` is bounded by a write deadline, control-frame replies from the read goroutine go out under `writeMu` as whole frames, close code/reason are logged, and a normal (1000) closure is classified as a clean disconnect rather than an error; the ingress buffer letting a reader that stalled read through its backlog while still pacing frames the producer sent late |
| `internal/moqmedia` | 16 | MoQ leg transport (draft-22, `MoQ-it/moqt`) against a real loopback HTTP/3 + WebTransport server and a moqt client: room audio fed to `Start` arrives as audible Opus on the client's `mix` subscription; after the client publishes `mic` the server subscribes and the client's Opus tone comes out of `AudioReader` as PCM; an unknown track is rejected with `DOES_NOT_EXIST` and a second `mix` subscription with `REQUEST_ERROR`; the transport finishes when the client closes, with `Err()` nil for a clean session close or a QUIC close with `H3_NO_ERROR` and non-nil when the client closes with `PROTOCOL_VIOLATION`; `isCleanClose` classification; config defaults and validation; the ingress buffer letting a reader that stalled read through its backlog while still pacing frames the producer sent late |

---

### AMR-WB codec tests & benchmarks (sibling `goamr-wb` module)

The AMR-WB codec is a pure-Go port of the Apache-2.0 `opencore-amrwb` (decoder) and
`vo-amrwbenc` (encoder) C reference, maintained as its own published module
(`github.com/VoiceBlender/goamr-wb`) and pinned in VoiceBlender's `go.mod`. Its own tests run
from a local clone of that repo:

```bash
git clone https://github.com/VoiceBlender/goamr-wb && cd goamr-wb

# Unit tests (pure Go; ~98 subtests)
go test .

# Go micro-benchmarks: encode/decode ns/op + an xRT real-time factor, per mode
go test -bench 'BenchmarkEncode|BenchmarkDecode' -benchmem .
```

**Differential + speed-vs-C tests (optional).** Two differential tests validate the port
bit-for-bit, and two speed tests report a per-mode Go-vs-C table (`go ns/frame | c ns/frame |
go/c | ×realtime`). All four **skip** unless pointed at a locally built reference harness (the
C binaries are not vendored and do not run in CI):

```bash
# Encoder: bit-exact + speed vs vo-amrwbenc
AMRWB_ENC=/path/to/vo-amrwbenc-harness go test -run TestEncDiffAgainstCReference .
AMRWB_ENC=/path/to/vo-amrwbenc-harness go test -run TestEncSpeedVsCReference -v .

# Decoder: bit-exact + speed vs opencore-amrwb
AMRWB_DIFF=/path/to/opencore-amr-harness go test -run TestDiffAgainstCReference .
AMRWB_DIFF=/path/to/opencore-amr-harness go test -run TestDecSpeedVsCReference -v .
```

The speed comparison times the C reference across a pipe to a separate process and uses a
two-point (slope) method over `AMRWB_BENCH_FRAMES` frames (default 4000) to cancel process
startup; see the header of `goamr-wb/speed_test.go` for the methodology and its caveats.
Without the env vars all of these skip, so the normal VoiceBlender `go test ./internal/...` run
is unaffected.

---

## Integration Tests

Integration tests spin up two full VoiceBlender instances (SIP + HTTP) on localhost with dynamic ports and make real SIP calls between them. No external services required.

### Run all integration tests

```bash
go test -tags integration -timeout 60s ./tests/integration/
```

The `-tags integration` flag is **required** — without it, the test files are skipped.

### Run with verbose output

```bash
go test -tags integration -v -timeout 60s ./tests/integration/
```

### Run a specific integration test

```bash
go test -tags integration -v -timeout 60s -run TestOutboundInbound_Connect ./tests/integration/
go test -tags integration -v -timeout 60s -run TestRecording ./tests/integration/
go test -tags integration -v -timeout 60s -run TestMute ./tests/integration/
go test -tags integration -v -timeout 60s -run TestDTMFBroadcast ./tests/integration/
go test -tags integration -v -timeout 60s -run TestRTT ./tests/integration/
go test -tags integration -v -timeout 60s -run TestWSEvents ./tests/integration/
go test -tags integration -v -timeout 60s -run MoQ ./tests/integration/
go test -tags integration -v -timeout 60s -run TestSIPInboundAuth ./tests/integration/
go test -tags integration -v -timeout 60s -run TestS3Preflight ./tests/integration/
go test -tags integration -v -timeout 60s -run TestGCSRecording ./tests/integration/
```

### Integration test list

| Test | Description |
|------|-------------|
| `TestOutboundInbound_Connect` | Basic SIP call: A dials B, B answers, both connect |
| `TestUseSourceSocket_RoundTripCall` | Smoke test for `SIP_USE_SOURCE_SOCKET=true`: end-to-end call setup, BYE, and disconnect events still complete with the flag enabled. Unit tests in `internal/sip/engine_test.go` (`TestEngine_PinDestinationToSource`) cover the destination-pinning logic itself. |
| `TestCall_IPv6Loopback` | Same as above, but both instances are bound to `[::1]` (IPv6 loopback). Skipped when the host has no IPv6 loopback. |
| `TestCall_DualStackInterop_V4Caller` | A dual-stack callee answers an IPv4-only caller with `IN IP4` SDP — exercises the family-from-offer rule. |
| `TestDisconnect_DurationFields` | Verify `duration_total` and `duration_answered` in disconnect event |
| `TestDisconnect_UnansweredDuration` | Unanswered call has `duration_answered=0` |
| `TestOutboundInbound_CallerCancel` | Caller cancels before answer |
| `TestCustomData_OutboundLegEvents` | `custom_data` supplied on `POST /v1/legs` is echoed on the create response and `GET /v1/legs/{id}`, and rides `leg.ringing`, `leg.connected` and `leg.disconnected` over VSI — including the disconnect, which is published after the leg has left the manager |
| `TestCustomData_InboundAttachedAtAnswer` | An inbound leg's `leg.ringing` carries no `custom_data`; attaching it on `POST /v1/legs/{id}/answer` makes it appear on `leg.connected` and on the leg view |
| `TestCustomData_OversizeRejected` | `custom_data` beyond `CUSTOM_DATA_MAX_BYTES` is rejected with `400` naming the limit, before any leg is created |
| `TestCustomData_VSICreateLeg` | VSI `create_leg` accepts `custom_data` and returns it on the result view; an oversize value comes back as an `error` frame, matching the REST behaviour |
| `TestCustomData_ModifyMidCall` | `PUT /v1/legs/{id}/custom-data` attaches and then replaces `custom_data` on a live call; each change shows up on the next event for that leg and the latest value rides `leg.disconnected` |
| `TestCustomData_DeleteEndpoint` | `DELETE /v1/legs/{id}/custom-data` clears the value; the returned leg view and every subsequent event omit the field |
| `TestCustomData_VSISetAndDelete` | VSI `set_leg_custom_data` / `delete_leg_custom_data` mirror the two REST routes and return the updated leg view; an unknown leg comes back as an `error` frame |
| `TestOutboundInbound_RoomBridge` | Create room, add/remove leg, verify events |
| `TestRoomBridge_AudioCrossesBidirectional` | Bridge two rooms; audio injected into either room reaches the other; `room.bridged` event |
| `TestRoomBridge_DirectionOneWayAndPatch` | `direction:"send"` blocks the reverse path; live `PATCH` to `receive` re-enables it; `room.bridge_updated` event |
| `TestRoomBridge_None` | Parked (`none`) bridge passes no audio but is still listed |
| `TestRoomBridge_Validation` | Self-bridge/bad-direction → 400, missing room → 404, sample-rate mismatch → 400, duplicate pair → 409 |
| `TestRoomBridge_KeepaliveAndRoomDeleteTeardown` | Bridge keeps a leg-less room's mixer alive; deleting a bridged room tears the bridge down with `room.unbridged` (`reason: room_deleted`) |
| `TestRoomCreate_ComfortNoiseOverride` | `POST /v1/rooms` with `comfort_noise` omitted/`false`/`true` sets the room mixer accordingly |
| `TestRoomCreate_ComfortNoiseOverridesServerDefault` | With the server default off, an omitted `comfort_noise` inherits it and `comfort_noise: true` turns it on for that room only |
| `TestVSI_CreateRoom_ComfortNoiseOff` | VSI `create_room` with `comfort_noise: false` disables comfort noise for that room |
| `TestRoutingMatrix_HTTP_PutGetPatch` | `PUT /v1/rooms/{id}/routing` replaces the role-based audio routing matrix and emits `room.routing_changed` with `reason: set`; `GET` round-trips the matrix; `PATCH` with `"sources": null` clears a row (full mesh) and emits `reason: update` |
| `TestRoutingMatrix_RoomMissing` | All three routing endpoints (`GET/PUT/PATCH`) return 404 for an unknown room ID |
| `TestMixerPanic_TearsDownOnlyPanickedLeg` | A leg whose audio path panics is hung up and reported as `leg.disconnected` with `cdr.reason: mixer_panic`, and disappears from `GET /v1/legs/{id}` (404). A live SIP call sharing the room is untouched and stays a participant; the panic is counted in `voiceblender_recovered_panics_total{site="writeLoop"}` |
| `TestMixerPanic_BadTapDoesNotStopTheRoom` | A participant tap that panics on every frame — a broken recording/STT consumer — only skips ticks: the mix loop keeps ticking, the call stays up, and the panic is counted with `site="mixTick"` |
| `TestSIPREC_InboundSessionAnsweredRecvOnly` | An SRC sends a multipart `SDP` + `rs-metadata` INVITE with `Require: siprec`, a `+sip.src` Contact and two `sendonly` sections over TCP; the SRS answers both `recvonly` with labels echoed, without any REST `/answer`, publishes `siprec.session_started`, types the leg `siprec_in`, and `GET /v1/legs/{id}/siprec` resolves each label to the right participant AOR |
| `TestSIPREC_RejectedWhenDisabled` | With `SIPREC_ENABLED=false` (the shipped default) an INVITE demanding `Require: siprec` is refused and never surfaces as a ringing leg |
| `TestSIPREC_DisabledIgnoresHintOnlyInvite` | With SIPREC disabled, an INVITE carrying only the `+sip.src` Contact tag and no `Require` still connects as an ordinary `sip_inbound` call — only an option tag obliges a response (RFC 3261 §8.2.2.3), so enabling nothing changes nothing |
| `TestSIPREC_MissingMetadataRejected` | An INVITE claiming `Require: siprec` but carrying a plain SDP body is rejected: without metadata no stream can be bound to a participant |
| `TestSIPREC_StreamsAttachedToSessionRoom` | With `SIPREC_ROOM_MODE=per_session`, every stream — including m-line 0, which on an ordinary leg is the privileged primary — joins room `siprec-<legID>`, each with its own participant-derived role |
| `TestSIPREC_ReInviteAddsParticipant` | A party joins mid-session: the re-offer adds a third `m=audio` section and a `datamode=partial` document binds it to a new participant; the section is negotiated `recvonly`, bound to that participant, published as `siprec.participant_joined`, and pulled into the session room |
| `TestSIPREC_ReInviteRemovesParticipant` | A `datamode=partial` document closing an association with `disassociate-time` drops the participant and unbinds the stream it was sending on, publishing `siprec.participant_left` |
| `TestSIPREC_MetadataOnlyReInviteUpdatesSession` | A re-INVITE with no SDP part is still answered and still applies: a participant rename lands, the negotiated media is untouched, and the participants the partial document does not mention survive |
| `TestSIPREC_RecordsOneChannelPerParticipant` | `POST /v1/legs/{id}/record` on a recording session captures every stream separately; RTP is pushed on both, and the merged file is a 2-channel WAV at `DEFAULT_SAMPLE_RATE` (PCMU at 8 kHz resampled up) whose `recording.finished` `channels` map is keyed by participant AOR with no omitted parties |
| `TestSIPREC_SilentStreamKeepsRealTime` | A recorded stream stops sending RTP mid-session (a held call, or loss) and resumes: the merged file must carry silence across the gap and the audio sent afterwards at its real offset, not slid forward over it |
| `TestSIPREC_RoomRecordingCapturesStreamParticipants` | `POST /v1/rooms/{id}/record` on a room whose only participants are a recording session's attached streams: the mix and the multi-channel file are both produced, `channels` is keyed by the mixer participant ID (`<legID>#<streamID>`), and a party left out of the room is absent from the recording — the mechanism a controller uses to record some of a session's parties and not others |
| `TestSIPREC_RoomRecordingStillRefusesAnEmptyRoom` | A room with neither leg participants nor attached streams still answers `409`: counting streams must not turn the refusal into a recording of silence |
| `TestSIPREC_SRCForksRoomToRecordingServer` | Full loop between two instances: one hosts a two-leg room and forks it to the other acting as a recording server. Asserts the `siprec_out` leg type, that the server bound one recvonly stream per room leg, that audio actually reaches the server (recorded as a 2-channel WAV, proving the mixer-tap → pipe → pump → RTP path), and that deleting the SRC leg ends the session on the server |
| `TestSIPREC_SRCSelectsSubsetOfRoom` | `leg_ids` records only the named participants: two of a three-leg room are forked and the third is not |
| `TestSIPREC_SRCSelectsASecondaryStream` | `leg_ids` addresses streams as well as legs — selecting `"<legID>#1"` forks a translated feed mixed into the room without forking the leg's own audio |
| `TestSIPREC_SRCRejectsUnknownLegID` | A `leg_ids` entry naming nothing in the room is a 404 rather than a silently smaller session |
| `TestSIPREC_SRCForksASingleCall` | `POST /v1/legs/{id}/siprec` forks one call as two recvonly sections bound to distinct parties, with no room; an ordinary `/record` on the same leg still works alongside it, proving the dedicated SRC taps do not collide with recording |
| `TestSIPREC_SRCRefusesRecordingALegTwice` | A `siprec_in` leg cannot be forked onward to another recording server |
| `TestSIPREC_SRCDisabledByDefault` | `POST /v1/rooms/{id}/siprec` returns 403 unless `SIPREC_SRC_ENABLED=true` |
| `TestSIPREC_MetadataAgreeingWithOfferIsNotFlagged` | A document whose labels match the offer's `a=label` values produces no `warnings` — the check stays silent on a correct session |
| `TestSIPREC_ReInviteWithNewSectionIsNotFlagged` | A re-INVITE that both re-offers the media with an extra labelled section and carries a partial metadata document produces no warnings. Fails two ways without the fixes: checking new metadata against the original offer's sections reports the new label as `unknown_label`, and checking the delta instead of the accumulated session reports the untouched labels as `unclaimed_label` |
| `TestSIPREC_MetadataOnlyReInviteKeepsTheOfferSections` | A metadata-only re-INVITE carries no SDP, so the established offer's sections stay in force and a partial rename produces no warnings |
| `TestSIPREC_MetadataDisagreeingWithOfferIsFlagged` | Metadata binding a participant to a label the offer never carries is answered and recorded, but `GET /v1/legs/{id}/siprec` reports `unknown_label` and `unclaimed_label` in `warnings`. This is the failure SIPREC cannot otherwise surface: a schema-valid document that attributes the audio to the wrong party while every status code stays 200 |
| `TestSIPREC_OrdinaryCallUnaffected` | A plain call against a SIPREC-enabled server still negotiates as `sip_inbound` and starts no recording session — regression guard for the Content-Type-aware body handling |
| `TestMultiStream_OfferTwoAudioLines_Answered` | A dials B offering two `m=audio` sections (original `a=content:main a=lang:en`, translated `a=sendonly a=content:alt a=lang:es`) on distinct ports; B accepts both, mirrors the sendonly section to `a=recvonly`, echoes `a=lang`, and materializes two media streams on its leg |
| `TestMultiStream_PlainCallIsSingleStream` | An ordinary call offering one `m=audio` section still yields exactly one stream — multi-stream changes nothing for it |
| `TestMultiStream_AnswerWithStreamRooms` | `POST /v1/legs/{id}/answer` with a `streams` array routes the caller's translated stream into its own room in the same request that answers the call; entries are positional over the accepted secondary streams and the primary is left unattached |
| `TestMultiStream_AddLegToRoomWithStreams` | `POST /v1/rooms/{id}/legs` with a `streams` array puts the leg and a named secondary stream into the same room in one request |
| `TestMultiStream_PatchStreamRole` | `PATCH /v1/legs/{id}/streams/{streamId}` changes a stream's routing role in place — the stream stays in its room throughout (no detach/re-attach) — and rejects the primary stream with 400 since its role follows the leg |
| `TestMultiStream_AddLegToRoomStreamValidation` | That endpoint rejects an unknown `stream_id` (404), a missing one (400), and the primary stream (400 — it joins with the leg itself) |
| `TestMultiStream_RESTCreateWithStreams` | `POST /v1/legs` with a `streams` array establishes a two-`m=audio` call from the **initial INVITE** (no re-INVITE): the primary joins the leg's `room_id` while the `sendonly` translated feed joins its own room with its own role, on a distinct RTP port, and the answering side materializes both |
| `TestMultiStream_RESTCreateWithStreamsValidation` | `POST /v1/legs` rejects a malformed `streams` request up front rather than as a failed INVITE: 400 for an invalid direction, 404 for an unknown `room_id` |
| `TestMultiStream_RESTAddAttachRemove` | Drives the whole per-leg stream API over HTTP: `POST /v1/legs/{id}/streams` adds a `sendonly` translated stream to a live call via re-INVITE (own RTP port, `a=content:alt`, `a=lang:es`), attaches it to its own room with a role, the peer materializes the matching stream, and `DELETE` removes it leaving only the primary |
| `TestMultiStream_TranslationTopology` | A two-stream leg's original audio is mixed in one room while its translated stream is mixed in another; the leg's own `RoomID` is unaffected, the stream's participant is `<legID>#<streamID>`, and tearing the leg down detaches the cross-room stream (which removing the leg from its own room would never reach) |
| `TestOutboundInbound_RingTimeout` | Ring timeout expires, call fails |
| `TestRingTimeout_Default` | A leg created without `ring_timeout` is ended by the default ring timeout with reason `ring_timeout` (the 60 s default is shortened for the test) |
| `TestRingTimeout_ExplicitZeroDisablesDefault` | `ring_timeout: 0` still means no timeout — the leg keeps ringing past the default |
| `TestInboundRingTimeout_DropsSilently` | An inbound leg nobody answers, whose caller never CANCELs, is released after `SIP_INBOUND_RING_TIMEOUT_SECONDS` with reason `ring_timeout`; the INVITE handler goroutine exits and the caller sees no final response (its leg keeps ringing) |
| `TestInboundRingTimeout_ZeroIsUnbounded` | `SIP_INBOUND_RING_TIMEOUT_SECONDS=0` keeps an unanswered inbound leg ringing |
| `TestInboundRingTimeout_AnswerBeatsTimeout` | The timeout only bounds the unanswered phase — an answered call outlives it |
| `TestDeleteUnansweredInbound_NoReasonDropsSilently` | `DELETE /v1/legs/{id}` without a `reason` on an unanswered inbound leg releases the parked INVITE handler, reports `api_hangup`, and sends the caller no final response |
| `TestRoomDelete_CancelsPendingOutboundLeg` | `DELETE /v1/rooms/{id}` cancels an outbound leg created with that `room_id` that is still ringing: reason `room_deleted`, exactly one `leg.disconnected`, and the CANCEL reaches the far end |
| `TestRecording_StandaloneSIPLeg` | Stereo recording of standalone SIP leg (left=in, right=out) |
| `TestRecording_InRoomLeg` | Stereo recording of leg in a room (left=participant, right=mix) |
| `TestRecording_Room` | Mono room mix recording |
| `TestRecording_CustomFilename` | Optional `filename` on leg `/record` publishes a WAV with that basename (dotted stems preserved, `.wav` appended) |
| `TestRecording_CustomFilename_RejectsReuse` | Record → stop → record again with the same `filename` returns 409 and leaves the first WAV untouched |
| `TestRecording_CustomFilename_RejectsInFlightCollision` | A room `/record` with the same `filename` as an in-flight leg recording on the same instance returns 409 |
| `TestRecording_CustomFilename_InvalidRejected` | Path-shaped `filename` values (e.g. `../secret`) return 400 |
| `TestRecording_StopsOnDisconnect` | Recording auto-stops when leg hangs up |
| `TestRoomRecording_ContinuesAfterFirstLegHangsUp` | A room recording started with one leg, joined by a second, keeps recording after the first leg ends (hung up through the API, or by the far end): no `recording.finished` while the second leg is in the room, and the mix holds the whole recording, not just the part before the hang-up |
| `TestRoomRecordingFinalize_RemoveLastLeg` | `DELETE /v1/rooms/{id}/legs/{legID}` on the last participant finalizes the room recording: `recording.finished` carries the room's `app_id` and file, a second stop returns 404, and the file stops growing |
| `TestShutdown_EndsCallsAndFinishesRecordings` | `Server.Shutdown` with a call in a recording room: `leg.disconnected` with reason `server_shutdown`, the far end gets a BYE (`remote_bye`), `recording.finished` fires and the file is on disk with no `.rec-*.tmp` left, `/health/live` reports 503 `stopping`, and a new INVITE gets 503 |
| `TestDrain_RefusesNewCallsKeepsExisting` | `POST /v1/drain`: `/health/ready` 503 and `/health/live` 200, a new INVITE ends with `service_unavailable` while the live call stays connected, a room can still be created while a leg is up, the instance turns `drained` after the grace period once the call ends and then refuses creates with 503 + `Retry-After`, `DELETE /v1/drain` returns it to `ready` and calls connect again; `instance.status_changed` runs `ready>draining>drained>ready` |
| `TestDrain_GraceCoversRedial` | Hanging up the last leg and dialling a new one within `DRAIN_EMPTY_GRACE_SECONDS` keeps the instance `draining` |
| `TestDrain_TimeoutRequestsShutdown` | `timeout_seconds` passing with a call up requests the ordered shutdown, which ends the call with `server_shutdown` and a BYE to the far end |
| `TestDrain_VSI` | `start_drain` / `cancel_drain` over VSI return the status body, and a client filtered with `app_id` still receives `instance.status_changed` |
| `TestDrain_TrunkUnregisterOnDrain` | Against an instance acting as registrar: a default trunk unregisters on drain (`reason: drain`) and registers again on cancel; a trunk with `unregister_on_drain: false` stays registered |
| `TestDrain_Metrics` | `voiceblender_draining` and `voiceblender_instance_status{status="drained"}` follow a drain |
| `TestRoomRecordingFinalize_MoveLastLegOut` | Moving a room's last participant into another room finalizes the source room's recording |
| `TestRoomRecordingFinalize_DeleteRoom` | `DELETE /v1/rooms/{id}` finalizes the recording explicitly — the room is gone by then, so the per-leg cleanup cannot reach it and the `app_id` has to be snapshotted first |
| `TestRoomRecordingFinalize_MixerPanicOnLastLeg` | A panicked leg that is the room's last participant finalizes the recording via the panic teardown; the recording is *not* finalized while that leg is still in the room |
| `TestMultiChannel_HangupLegsThenDeleteRoom` | `DELETE /v1/legs/{id}` on both legs and `DELETE /v1/rooms/{id}` with no wait between the requests: `recording.finished` is published once, with a 2-channel `multi_channel_file`, both legs in `channels` and no `omitted_legs` |
| `TestMultiChannel_HangupBothLegs` | `DELETE /v1/legs/{id}` on both legs and no room delete: each leg can find the room empty and stop the recording, and exactly one `recording.finished` still carries the complete multi-channel result |
| `TestMultiChannel_RemoteByeThenDeleteRoom` | The far end hangs up one leg and the room is deleted as soon as `leg.disconnected` arrives: the multi-channel file still holds both legs |
| `TestMultiChannel_RemoteByeThenHangupAndDeleteRoom` | The same call end where the controller also hangs up the surviving leg before it deletes the room: the last leg leaving and the room delete both stop the recording, and exactly one `recording.finished` carries the complete multi-channel result |
| `TestRecording_RoomNoParticipants` | Recording empty room returns 409 |
| `TestRecording_StopWithNoRecording` | Stop without active recording returns 404 |
| `TestRecording_StorageFileExplicit` | Explicit `storage=file` works |
| `TestRecording_StorageS3NotConfigured` | `storage=s3` without config returns 400 |
| `TestRecording_FinishedCarriesAppIDOnLegDelete` | A leg recording ended by `DELETE /v1/legs/{id}` publishes `recording.finished` with the leg's `app_id`, for a standalone leg and for a leg in a room |
| `TestRecording_FinishedReachesAppFilteredStream` | A `/v1/vsi` client with an `app_id` filter receives `recording.finished` for its own leg after `DELETE /v1/legs/{id}` |
| `TestSIPREC_RecordingFinishedCarriesAppIDOnLegDelete` | A SIPREC session recording ended by `DELETE /v1/legs/{id}` publishes `recording.finished` with the `app_id` the session got from `X-App-ID` |
| `TestLegLeftRoom_CarriesAppIDOnLegDelete` | `DELETE /v1/legs/{id}` on a leg in a room publishes `leg.left_room` with the leg's `app_id` |
| `TestGCSRecording_LegUploadsAndReportsGSURI` | A leg recording with `storage=gcs` uploads to the bucket once and reports a `gs://` location in both the stop response and `recording.finished`, with the object name carrying the `GCS_OBJECT_NAME_PREFIX` separator |
| `TestGCSRecording_UnconfiguredRejectsRecordStart` | `storage=gcs` with no bucket configured returns 400 instead of starting a recording with nowhere to go |
| `TestGCSRecording_PerRequestBucketUploadsMultiChannelAndMix` | The per-request `gcs_bucket` path end to end on a `multi_channel` room recording — the one case that uploads twice through a single backend: both the merged per-participant file and the room mix land in the request's bucket |
| `TestGCSRecording_RoomUploadsMix` | A room recording takes its own path to the same backend: the merged mix is uploaded and reported as a `gs://` URI |
| `TestS3Preflight_MissingBucketRejectsRecordStart` | A bucket the store reports absent fails record-start with 400 and never attempts an upload, so the caller finds out before the call is recorded |
| `TestS3Preflight_NoListBucketPermissionStillRecords` | A probe that cannot get a verdict (403 without `s3:ListBucket`, a 5xx, or an expired budget) is only warned about: record-start returns 200 and the recording still uploads, with `recording.finished` naming the `s3://` location |
| `TestS3Preflight_InsecureEndpoint` | A plaintext `http://` `s3_endpoint` on a non-local host returns 400, and 200 once the operator sets `S3_ALLOW_INSECURE_ENDPOINT=true` |
| `TestS3Preflight_UnresponsiveEndpointDoesNotStallRecordStart` | An endpoint that accepts the connection and never answers does not hold record-start beyond `S3_REQUEST_PREFLIGHT_TIMEOUT`, and does not fail it |
| `TestStereoRecording_StaysAlignedAcrossIncomingStall` | A real loopback call stalls incoming RTP mid-recording while outgoing keeps flowing; marker bursts injected on both sides before and after prove the channels' offset did not change, i.e. the stall left no lasting skew |
| `TestStereoRecording_SurvivesOutgoingStall` | The mirror case a producer-paced recorder cannot handle: holding the *recorded* leg stops its outgoing tap writes entirely, and the recording must still span the call in real time with the incoming audio at its true offsets |
| `TestRecording_PauseResume_Leg` | Pause/resume endpoints, events, idempotency, 404 after stop; also asserts the advertised path does not exist while recording is in progress and no `.rec-*.tmp` staging residue is left behind |
| `TestRecording_PauseResume_Room` | Room-level pause/resume with events |
| `TestMute_LegInRoom` | Mute/unmute in room, verify mix excludes muted audio |
| `TestMute_SpeakingEventsSuppressed` | No speaking events for muted legs (with speech detection explicitly enabled) |
| `TestMute_BeforeRoomJoin` | Mute before joining room, verify it persists |
| `TestAddLegToRoom_JoinMutedAndDeaf` | Join a room already muted + deaf via `mute`/`deaf` on `POST /v1/rooms/{id}/legs` (race-free) |
| `TestSpeechDetection_DisabledByDefault` | No speaking detector attached when `SPEECH_DETECTION_ENABLED` is unset |
| `TestSpeechDetection_EnabledGlobally` | `SPEECH_DETECTION_ENABLED=true` attaches the detector on every leg |
| `TestSpeechDetection_PerCallOutboundOverride` | `speech_detection: true` on `POST /v1/legs` overrides a disabled default |
| `TestSpeechDetection_PerCallAnswerOverride` | `speech_detection: false` on `POST /v1/legs/{id}/answer` overrides an enabled default |
| `TestAMD_NoisyAccuracy_Denoised` | The clean human greetings mixed with real busy-street and office noise at 15 dB and 5 dB SNR, scored twice: unfiltered, and through the push-mode chain the live AMD feed uses. Measured 1.6% correct as-is against 100% denoised over 184 files, with AMD already failing at 15 dB SNR — the evidence that AMD needs denoised audio on noisy trunks. Reports rather than asserts; a threshold would freeze today's numbers as a requirement. Build the corpora with `make gen-noisy-greetings` |
| `TestAMD_SNRSweep` | AMD accuracy against SNR, to locate the point where detection starts failing rather than guess it. Skipped unless `SWEEP_DIR` names a corpus tree built by `cmd/gen-noisy-greetings` with an `-snr` list. Measured: unfiltered AMD is intact at 28 dB and above, loses its first calls around 26–24 dB, is at half accuracy by 20 dB and effectively dead at 15 dB and below — the failure being *human read as machine*. Denoised it holds 100% down to 0 dB and only gives out below that (−10 dB: 72% busy-street, 33% office), so denoise is worth roughly 25 dB of headroom |
| `TestAMD_Human` | AMD classifies short tone burst as `human` |
| `TestAMD_Machine` | AMD classifies continuous tone as `machine` |
| `TestAMD_NoSpeech` | AMD returns `no_speech` when no audio is played |
| `TestAMD_Disabled` | No AMD event when `amd` field is omitted |
| `TestAMD_InvalidParams` | A window too short to reach any verdict and a negative override are rejected with 400; suppressing a single verdict with one oversized threshold stays valid |
| `TestAMD_TeardownMidAnalysis` | Hanging up mid-analysis ends AMD with no `amd.result` event and leaks no goroutine |
| `TestAMD_DefaultParams` | Empty `"amd": {}` uses all defaults |
| `TestAMD_FilteredLeg_KeepsReadingAfterVerdict` | A roomless outbound leg with AMD and a corrective filter (`bandpass`, and `denoise` when the kernel installs) publishes `amd.result`, then still receives DTMF sent afterwards, proving the readLoop keeps reading RTP past the verdict |
| `TestAMD_RoomLeg` | An outbound leg created with `amd` and `room_id` publishes `amd.result` for a silent answer (`no_speech`) and a tone (`machine`); deleting it then publishes its `leg.disconnected`, and `GET /v1/rooms` still answers |
| `TestDTMFBroadcast_Default` | DTMF received on one leg is forwarded to other legs in the same room |
| `TestDTMFBroadcast_RejectAtRuntime` | `POST /v1/legs/{id}/dtmf/reject` blocks reception; `accept` re-enables it |
| `TestDTMFBroadcast_RejectAtOriginate` | `accept_dtmf:false` in originate body blocks reception from the start |
| `TestDTMFBroadcast_SequenceNumbers` | DTMF events carry monotonically increasing per-leg sequence numbers |
| `TestDTMFBroadcast_SenderExcluded` | Originating leg never receives a forwarded copy of its own DTMF |
| `TestRTT_RoundTrip` | Two RTT-enabled instances exchange T.140 / RFC 4103 text in both directions; `rtt.received` events fire with the sent payload |
| `TestRTT_NotEnabledRejectsSendCleanly` | When the peer omits `m=text`, audio still negotiates; `POST /v1/legs/{id}/rtt` on the un-negotiated side returns 409 |
| `TestVSI_RTT_SendDelivers` | VSI `send_leg_rtt` over the `/v1/vsi` WebSocket delivers text to the remote leg (parity with REST `POST /rtt`) |
| `TestVSI_RTT_AcceptRejectFlags` | VSI `accept_leg_rtt`/`reject_leg_rtt` toggle the receiver's `accept_text` flag; rejected legs suppress `rtt.received` events |
| `TestVSI_RTT_SendOnNonNegotiatedLegReturns409` | VSI `send_leg_rtt` returns an error frame when RTT was never negotiated on the leg |
| `TestVSI_CreateLeg_Originates` | Outbound SIP originate over the `/v1/vsi` WebSocket (`create_leg` type `sip`) returns a `create_leg.result` leg view; the callee receives the INVITE, answers, and both legs reach `connected` (parity with REST `POST /v1/legs`) |
| `TestVSI_CreateLeg_InvalidURI` | VSI `create_leg` with an invalid SIP URI returns an `error` frame with code 400 (not a 501 or silent accept) |
| `TestVSI_CreateLeg_WebSocket` | VSI `create_leg` type `websocket` dials an in-test echo server and the leg reaches `connected` (parity with REST `POST /v1/legs` type websocket) |
| `TestVSI_CreateLeg_WebSocketValidation` | VSI `create_leg` type `websocket` with no `url` returns an `error` frame with code 400 |
| `TestVSI_CreateLeg_WhatsAppValidation` | VSI `create_leg` type `whatsapp` with no `to` returns an `error` frame with code 400 (validation runs over VSI, not "unsupported leg type") |
| `TestVSI_CreateLeg_LiveKitError` | VSI `create_leg` type `livekit_room` is dispatched and returns a real `error` frame (503 when LiveKit disabled — the default — or 400 for missing params), never a 501/unsupported |
| `TestVSI_DeleteRegistration` | Over VSI: a raw client REGISTERs, `list_sip_registrations` shows the binding, `delete_sip_registration` unbinds it, the list goes empty, and an unknown-AOR delete returns an `error` frame with code 404 |
| `TestVSI_WebRTC_FullFlow` | VSI `webrtc_offer` / `webrtc_get_candidates` / `webrtc_add_candidate` round-trip with a real pion client; leg appears in `list_legs` and emits `leg.connected` |
| `TestVSI_WebRTC_OfferInvalidSDP` | VSI `webrtc_offer` with malformed SDP returns a 400 error frame |
| `TestVSI_WebRTC_AddCandidateNotFound` | VSI `webrtc_add_candidate` for an unknown leg returns a 404 error frame |
| `TestVSI_WebRTC_ICERestart` | VSI `webrtc_ice_restart` returns an answer with new ICE credentials for the same leg; unknown leg, unchanged credentials and malformed SDP return 404/400 error frames |
| `TestMoQLegInbound_AudioRoundTrip` | A draft-22 MoQ client (WebTransport protocol `moqt-22`) dials `CONNECT /v1/legs/moq`, publishes `mic`, answers the server's `SUBSCRIBE mic/audio` with Opus frames, subscribes to `mix` and receives a mix Object; `leg.connected` fires |
| `TestMoQLeg_TwoLegsExchangeAudio` | Two MoQ legs in one room: a 440 Hz tone published on leg A's `mic` is audible (RMS above threshold) in leg B's decoded `mix` |
| `TestMoQLeg_ClientCloseDisconnects` | Closing the client MoQ session ends the leg with `leg.disconnected` and `cdr.reason: hangup` |
| `TestWSEvents_ConnectedAndEvents` | Connect to `/v1/vsi`, originate a call, verify `leg.ringing` event arrives |
| `TestWSEvents_UnknownCommand` | Send unknown command with `request_id`, verify error response echoes it |
| `TestWSEvents_StopCommand` | Send `stop`, verify server closes the connection |
| `TestWSCommands_RoomLifecycle` | Create, get, list, delete room via WS commands; error on deleted room |
| `TestWSCommands_MuteLeg` | Mute/get_leg via WS; error on missing leg; error on unknown command |
| `TestWSEvents_AppIDFilter` | Two WS clients (filtered + unfiltered), two legs with different `app_id`; filtered client only sees matching events |
| `TestCodecRenegotiation_MidCallRateChange` | A real dialog renegotiated mid-call: VoiceBlender calls a raw UA, the UA answers PCMU (8 kHz) then re-INVITEs to G.722 (16 kHz). Asserts the answer accepts G.722 **and** that the leg is actually running it — the stream view reports the live codec, so this fails if the pipeline keeps decoding PCMU behind an accepted answer |
| `TestReInvite_HoldResumeWithAudioFlowing` | Two instances with a tone playing on both legs: the answering side holds and resumes twice, and audio must flow again both ways each time. A guard for `-race` runs, where every re-INVITE lands on streams whose media loops are busy |
| `TestAudioFilters_ServerDefault` | `AUDIO_FILTERS` reaches both legs of a call and the leg view reports it with its parameters |
| `TestAudioFilters_PerLegOverride` | A leg's own `filters` replaces the server default, and an explicitly empty array opts out rather than falling back to the default |
| `TestAudioFilters_RejectsBadChain` | Unknown filter, over-long chain, duplicate single-use filter and out-of-range parameter are all rejected with 400 at the request, not when audio starts |
| `TestAudioFilters_DenoiseDegrades` | With no denoise kernel installed, requesting `denoise` still places the call and the leg view reports no filtering |
| `TestAudioFilters_ChangeMidCall` | `PUT /v1/legs/{id}/filters` swaps a live leg's chain (`robotic` -> `pitch`), clears it to none, and enables then disables `denoise` — all while the call stays up |
| `TestAudioFilters_EnableOnUnfilteredLeg` | Denoise turned on mid-call for a leg created with `"filters": []`, the live-calls-board case: the room used to register no chain for an unfiltered leg, so there was nothing to change |
| `TestAudioFilters_DenoiseActive` | A denoising leg in a room holds a live pool state, and deleting the leg returns it — guarding against the state leak that would walk an instance toward its heap ceiling |
| `TestAudioFilters_DenoiseFullScaleNoClicks` | A WebSocket leg sends full-scale speech through `denoise` in an 8, 16 and 48 kHz room, and a second leg reads it back. The denoiser overshoots int16 range at the loud peaks; those samples must clip to full scale, not wrap to the opposite sign as a single-sample click. Fails if no sample reaches full scale, since the input would then no longer exercise the overshoot |
| `TestAudioFilters_GTCRNActive` | `denoise_gtcrn` on a live call in a 16 kHz and a 48 kHz room: the leg view reports it, the pool holds a live state, swapping to `denoise` and back mid-call keeps the call up (in the 48 kHz room this moves the chain between 48 and 16 kHz), and deleting the leg returns the state |
| `TestAudioFilters_GTCRNServerDefault` | `AUDIO_FILTERS=denoise_gtcrn` reaches a leg that asked for nothing |
| `TestAudioFilters_GTCRNWithDenoiseRejected` | A chain naming both `denoise` and `denoise_gtcrn` is rejected with 400 |
| `TestAudioFilters_VoxlockActive` | `voxlock` on a live call in a 16 kHz and a 48 kHz room: the leg view reports it, the kernel holds a live state, swapping to `denoise_gtcrn` and back mid-call keeps the call up, and deleting the leg returns the state and its GPU place. Needs `VOXLOCK_MODEL`; with `-tags cuda` it runs on the GPU |
| `TestAudioFilters_VoxlockServerDefault` | `AUDIO_FILTERS=bandpass,voxlock` reaches a leg that asked for nothing. Needs `VOXLOCK_MODEL` |
| `TestAudioFilters_VoxlockDegrades` | With no voxlock kernel, as without `VOXLOCK_MODEL`, requesting `voxlock` still places the call and the leg view reports no filtering |
| `TestAudioFilters_BlockFilterKeepsWSAudioWhole` | A WebSocket leg streaming in real time has a test filter with 40 ms blocks, as `voxlock` uses, turned on mid-call; over 8 s the mixer must neither drop nor miss a frame of it (one tick of slack). Regression guard for the chain reading the WS ingress buffer in reads longer than a block, which released two blocks at once every couple of seconds — a 20 ms skip and a 20 ms gap each time. Needs no model |
| `TestAudioFilters_StallingFilterKeepsLatencyFlat` | A WebSocket talker's filter holds every 50th block up for 100 ms and asks for a 120 ms playout lead; a second WebSocket leg in the room times loud markers sent every 500 ms, as a voicebot hears them. Over 14 s the median delay must not climb by more than 60 ms or end above 400 ms, and the mixer must neither drop nor miss the talker's frames. Without the ingress catch-up the delay climbed to ~920 ms; without the lead 68 frames were lost. Needs no model |
| `TestEventID_WebhookHeaderAndBody` | A delivered webhook POST carries an `X-Event-Id` header equal to the `event_id` in the flattened body; `voiceblender_webhook_enqueued_total` and `voiceblender_webhook_deliveries_total` advance on `/metrics` |
| `TestEventID_SharedAcrossWebhookAndVSI` | One published event reaches a webhook receiver and a `/v1/vsi` subscriber with the same `event_id` — the cross-subscriber guarantee that makes it usable as an idempotency key |
| `TestWebRTC_AppIDFilter` | A WebRTC leg tagged with `app_id` on the offer reaches an `app_id`-filtered VSI subscriber, while an untagged WebRTC leg on the same server is dropped by the filter |
| `TestWebRTC_AppIDInLegEvents` | `app_id` set on `POST /v1/webrtc/offer` is carried on the leg's `leg.connected` event |
| `TestWebRTC_PeerCloseDisconnectsLeg` | A WebRTC leg whose peer closes its connection is removed and emits `leg.disconnected` with reason `peer_closed` |
| `TestWebRTC_ICERestartKeepsLegAndMedia` | A client that drops its network path gets `leg.ice_interrupted`, restarts ICE via `POST /v1/legs/{id}/ice-restart`, gets `leg.ice_restored`, and its tone reaches a room recording started after the restart; no `leg.disconnected`, a single `leg.connected` |
| `TestWebRTC_ICEFailureAfterInterruption` | A WebRTC leg whose peer never restarts ICE emits `leg.ice_interrupted`, then `leg.disconnected` with reason `ice_failure` once ICE fails |
| `TestWebRTC_ICERestartRejects` | `ice-restart` returns 404 for an unknown leg and 400 for malformed SDP or unchanged ICE credentials, leaving the leg in place |
| `TestTransfer_Blind_Outbound` | A↔B, REFER on B's leg dials C, completion event fires, original hung up |
| `TestTransfer_Blind_RemoteByeEndsTransferredLeg` | After the transfer completes, C hangs up: B must publish `leg.disconnected` with `remote_bye` for the leg it originated and drop it from the manager (the referrer that would otherwise watch it is already gone) |
| `TestTransfer_Inbound_AutoDeclineOnTimeout` | Auto-dial off: an undecided inbound REFER is parked, surfaced as `leg.transfer_requested` (declined vestigial), then auto-declined 603 after `SIP_REFER_CONSULT_TIMEOUT_MS`; referrer sees `transfer_failed` |
| `TestTransfer_Inbound_AppAcceptsAndCompletes` | App-driven happy path: `transfer/accept` then `transfer/complete{success:true}`; referrer observes 202→NOTIFY 100→NOTIFY 200 as `transfer_completed` |
| `TestTransfer_Inbound_AppDeclines` | App calls `transfer/decline`; referrer sees `transfer_failed` |
| `TestTransfer_NotConnected` | `/transfer` on a ringing leg returns 409 |
| `TestTransfer_Blind_CustomHeaders` | `refer_to_headers` arrive percent-encoded in the Refer-To URI and `headers` on the REFER itself, asserted on the wire at the receiving instance; a caller-supplied `Referred-By` replaces the default |
| `TestTransfer_Blind_DefaultReferredBy` | Without `headers` the REFER carries exactly one default `Referred-By` and a bare Refer-To |
| `TestTransfer_BadRequest` | Missing or malformed `target` returns 400, as does every `refer_to_headers` / `headers` validation failure |
| `TestCodecSelect_RingingExposesOffer` | `leg.ringing` payload includes `offered_codecs` array with priority order |
| `TestCodecSelect_AnswerWithExplicitCodec` | `POST /v1/legs/{id}/answer` honors a `codec` field in the request body |
| `TestCodecSelect_AnswerRejectsCodecNotInOffer` | Answer with a codec not in the remote offer returns 400 |
| `TestAMRWB_NegotiateAndConnect` | AMR-WB-only offer exposed in `leg.ringing` (16 kHz clock, dynamic PT), `/answer` with `AMR-WB` connects both legs |
| `TestAMRWB_EndToEndAudio` | AMR-WB call recovers non-silent audio through encode → RTP → decode, for both octet-aligned and bandwidth-efficient framing |
| `TestAMRWB_DTMF` | Out-of-band DTMF (RFC 4733) flows in both directions over the 16 kHz telephone-event negotiated alongside AMR-WB |
| `TestAMRNB_NegotiateAndConnect` | AMR-NB-only offer exposed in `leg.ringing` (8 kHz clock, dynamic PT, rtpmap name "AMR" per RFC 4867 §8.1), `/answer` with `AMR-NB` connects both legs |
| `TestAMRNB_EndToEndAudio` | AMR-NB call recovers non-silent audio through encode → RTP → decode, for both octet-aligned and bandwidth-efficient framing |
| `TestAMR_DTX` | AMR-WB and AMR-NB calls between two instances: with the caller silent, the far leg receives SID updates only (≤ 30 packets in 2 s, none counted lost) yet decodes one frame per 20 ms (comfort noise); playing a tone brings the packet rate back to ~50/s |
| `TestOpusBitrate_SIP` | A bare SIP peer offers Opus and VoiceBlender sends it a tone with energy up to 14 kHz; the test measures the RTP it receives. Default: about 24 kbps and fullband. `SIP_OPUS_BITRATE=12000`: under 15 kbps. The peer's `maxaveragebitrate=10000`: under 13 kbps. Its `maxplaybackrate=8000`: every packet narrowband. Both limits with a 32 kbps setting: under 20 kbps and wideband at most |
| `TestOpusBitrate_WebRTC` | The same cases for a pion WebRTC client, with `WEBRTC_OPUS_BITRATE` and the limits written into the Opus fmtp of the client's offer |
| `TestSIPLossConcealment` | A bare SIP client calls an instance on PCMU and on Opus, with the jitter buffer off and at 60 ms, and sends a 440 Hz tone over RTP with every tenth packet and two in a row missing (17 of 150). Read at the leg, the audio must be continuous: at most 24 blocks of 5 ms under a tenth of the tone's level (unconcealed loss gives 64 or more with the buffer on), and with the buffer off the stream must be as long as what was sent (unconcealed loss leaves it 340 ms short) |
| `TestSIPLossKeepsDelay` | Two bare SIP clients join a 16 kHz room on PCMU with the jitter buffer off. One sends a quiet tone with a click every 200 ms and loses one packet. Heard by the other, the first click after the loss must be no later than the last click before it, counted in samples, and the lost 20 ms must play at half the tone's level or more. Run with the audio started after the legs join (the mixer has no frame in hand: it conceals the tick itself) and before (frames in hand: the leg's fill is played). The clocks of the sender, the mixer and the leg are free of each other, so one clean run in three passes. Before the fix the first case was 20 ms late; with the fill held back but no concealment in the mixer it was silent |
| `TestSIPLossDelayProbe` | A measuring tool, skipped unless `LOSS_DELAY_PROBE=1`. Two bare SIP clients join a 16 kHz room on PCMU with the jitter buffer off. One sends a quiet tone with a click every 200 ms and loses one, two, one, three and four packets in a row; the other times each click. It prints the delay of every click, its shift in samples against the first, and the mixer's count of ticks that found the sender's queue empty. It runs with the audio started after and before the legs join the room, at three clock offsets, and asserts nothing. `LOSS_DELAY_LOST` lists the frames to lose; `LOSS_DELAY_RANDOM` loses that share of packets at random instead; `LOSS_DELAY_JITTER_MS` sends each packet up to that much late |
| `TestAMRNB_DTMF` | Out-of-band DTMF (RFC 4733) flows in both directions over the 8 kHz telephone-event paired with AMR-NB |
| `TestG722_DTMF` | Out-of-band DTMF (RFC 4733) flows in both directions over a G.722 call (telephone-event stays at G.722's 8 kHz RTP clock despite 16 kHz sampling) |
| `TestRing_ExplicitRingingThenAnswer` | Default `SIP_AUTO_RINGING=false`; multiple `/ring` calls send 180s, then `/answer` connects |
| `TestRing_AutoRingingPreservesLegacyFlow` | `SIP_AUTO_RINGING=true` restores auto-180 behavior; no explicit `/ring` needed |
| `TestRing_RejectsAfterAnswer` | `/ring` on a connected leg returns 409 |
| `TestWSLegInboundAutoConnect` | WebSocket client connects to `/v1/legs/websocket`, joins a room, exchanges audio + text, `headers` map captures X-/P- headers |
| `TestWSLegOutboundDialAndHeaders` | `POST /v1/legs` with `type:"websocket"` dials a remote WS echo server, verifies the echo server received the supplied X-Correlation-ID header |
| `TestWSLegOutboundDialFailure` | Outbound WS dial to a non-listening port produces a `leg.disconnected` event with a mapped reason |
| `TestWSLegAudioFlows` | Egress audio: WS leg joins a room, a tone playback runs into the room, the WS client reads binary PCM frames and asserts RMS is well above the silence floor |
| `TestWSLegAudioFlowsBidirectional` | Ingress + egress audio: two WS legs in the same room; client A streams a 1 kHz sine, client B reads PCM frames and asserts the sine survives the WS→mixer→WS round-trip (RMS above the silence floor) |
| `TestRoomWSCompatibleWithLegWS` | Confirms `/v1/rooms/{id}/ws` and `/v1/legs/websocket` speak the same wire protocol after both endpoints share `wsmedia.Transport`: a leg WS writer and a room WS reader exchange JSON-base64 audio (`{"audio":"<b64>"}` shape) end-to-end, including the welcome `connected` frame and the `{"type":"stop"}` close verb |
| `TestRoomWSJitterBufferAbsorbsIngressStalls` | Runs the same periodically-stalling WS leg producer with `WS_JITTER_BUFFER_MS` at `0` and at `200`, and compares `Mixer.ParticipantFeed`'s starved-tick count over a 3 s steady-state window. Passthrough must starve on the stalls; the playout lead must absorb essentially all of them (at most 2 ticks) — regression guard for the lead never being rebuilt after an underrun |
| `TestRoomPlaybackMixerClockedNoStall` | Runs a looping tone playback into a room for 2 s and asserts the mixer-clocked playback source keeps delivering roughly a frame per tick with no starvation — proves the blocking backpressure in `readLoop` never wedges the mix loop |
| `TestRoomWSJitterBufferAbsorbsSlowProducerDrift` | Reproduces the reported click: a WS leg producer paced 2.75% slow (a naive `send(); sleep(20ms)` loop) alternating speech and pauses. With `WS_JITTER_BUFFER_MS=0` the mixer punches a 20 ms hole roughly every 730 ms; with the lead enabled the drift is absorbed during the pauses and no gap reaches the mix |
| `TestRoomWSJitterBufferRewarmsLeadPerTalkspurt` | A WS leg producer streams five utterances in real time with nothing sent between them (a TTS paced to playback) and some frames 30 ms late inside each utterance. With `WS_JITTER_BUFFER_MS=80` it reads the leg's `AudioDrift()` and asserts the lead was rebuilt for every talkspurt after the first and that the only underruns are the one at each utterance's end — regression guard for later utterances playing from an empty buffer |
| `TestWSLegPing` | Inbound WS leg replies to a `{"type":"ping","event_id":N}` text frame with a matching pong |
| `TestPlaybackCrossSampleRate` | Sweeps leg/room sample-rate combinations (8/16/48 kHz × 8/16/48 kHz) with a tone playback started before the leg joins a room. The captured WS egress must hold the original 425 Hz tone across the inject path even when room rate ≠ producer rate — regression guard for the high-pitched-TTS bug where `legPlaybackWriter` skipped resampling on the room inject path |
| `TestResampleAntiAliasing` | Two 16 kHz WS legs in an 8 kHz room; leg A injects a 6 kHz tone (above the 4 kHz room Nyquist), the mixer routes it to leg B. Asserts the 2 kHz fold-back alias stays ≥20 dB below a genuine in-band reference tone — end-to-end proof the polyphase resampler filters above-Nyquist energy instead of aliasing it, which the old linear/decimation downsampler could not do |
| `TestSIPRegister_Basic` | Raw sipgo client REGISTERs; expects 200 OK echoing `Expires`, a `sip.registration_active` event, and the binding visible via `GET /v1/sip/registrations` with the client's actual source socket |
| `TestSIPRegister_Refresh` | Same Contact re-registers from a different ephemeral source port; binding's `Socket` updates in-place; only one binding remains for the (AOR, Contact) pair |
| `TestSIPRegister_MultiContact` | Same AOR registers from two distinct Contacts; both bindings are listed; per-contact unregister and the `SIP_REGISTRATION_ALLOW_MULTIPLE_CONTACTS=false` displacement path are also exercised |
| `TestSIPRegister_Expiry` | Short-expires REGISTER → TTL sweeper removes the binding and emits `sip.registration_expired` with `reason:ttl` |
| `TestSIPRegister_Unregister` | REGISTER with `Contact: *` and `Expires: 0` removes all bindings with `reason:unregistered` |
| `TestSIPRegister_ForceDelete` | `DELETE /v1/sip/registrations/{aor}` force-unbinds with `reason:forced` |
| `TestSIPRegister_DialAOR` | After REGISTER, `POST /v1/legs {"type":"sip","to":"sip:alice@..."}` routes the outbound INVITE to the bound socket (via a loose Route) while keeping the dialed AOR as the Request-URI |
| `TestSIPLocalNets_RegisteredPhone` | Wire-level: a registered phone on a `SIP_LOCAL_NETS` network is sent the local address in the INVITE's Contact and SDP `c=`, and again in the hold re-INVITE (a target refresh); with no local networks both carry `SIP_EXTERNAL_IP` |
| `TestSIPLocalNets_CallFromLocalPhone` | Wire-level: a call placed by a phone on a local network gets the local address in the 200 OK's Contact and SDP, and in a later re-INVITE from VoiceBlender |
| `TestSIPLocalNets_OutboundRemoteHangup` | With `SIP_EXTERNAL_IP` unreachable, a local peer's BYE still reaches an outbound leg because its Contact is the local address |
| `TestSIPLocalNets_InboundRemoteHangup` | Same for an inbound leg: the caller's BYE follows the local Contact from the 200 OK |
| `TestSIPLocalNets_UnsetKeepsExternalContact` | Default unchanged: without `SIP_LOCAL_NETS` every peer is advertised `SIP_EXTERNAL_IP`, so an unreachable one never delivers its BYE |
| `TestSIPInboundAnswer_TCPContact` | Wire-level, `SIP_TCP_ENABLED=true`: an INVITE sent over TCP is answered with a Contact carrying `;transport=tcp` on `SIP_PORT`; the ACK and BYE sent to it connect and end the leg |
| `TestSIPInboundAnswer_UDPContactUnchanged` | Default unchanged: a UDP call is answered with the plain `sip:host:port` Contact |
| `TestSIPInboundAnswer_SDPMirrorsOffer` | Wire-level: an offer listing telephone-event at 48 kHz (lower PT) and 8 kHz with PCMU first is answered with PCMU and telephone-event/8000 only; `a=rtcp-mux` appears in the answer only when the offer carried it |
| `TestSRTP_RawPeerEncryptedMedia` | Wire-level: a bare SIP peer offers `RTP/SAVP` with its own `AES_CM_128_HMAC_SHA1_80` key; the 200 OK answers `RTP/SAVP` with VoiceBlender's own key under the same tag; media VoiceBlender sends authenticates and decrypts under that key, and RFC 4733 DTMF the peer sends encrypted under its key arrives as `dtmf.received` |
| `TestSRTP_RejectedOffers` | Wire-level: `488 Not Acceptable Here` and no leg for a plain offer under `SIP_SRTP=required`, an SDES offer under `disabled`, `RTP/SAVP` without `a=crypto`, and a DTLS-SRTP (`UDP/TLS/RTP/SAVPF`) offer on the classic path |
| `TestSRTP_InstanceToInstance` | Two instances, with the leg opting in (`"srtp": true`) and with `SIP_SRTP=required` on the caller: the call connects only because the answer accepted an offered key; DTMF flows both ways, still does after a hold/unhold re-INVITE pair, and after `POST /v1/legs/{id}/streams` adds an SRTP stream |
| `TestSRTP_OutboundOfferRejected` | `"srtp": true` toward a peer with `SIP_SRTP=disabled` ends the leg with `leg.disconnected` instead of falling back to plain RTP, and the peer surfaces no leg |
| `TestSRTP_CreateLegValidation` | Under `SIP_SRTP=required`, `POST /v1/legs` rejects `"srtp": false` with 400 |
| `TestSRTP_RTTInstanceToInstance` | Real-time text on an SDES-SRTP call between two instances, with the leg opting in (`"srtp": true, "rtt": true`) and with `SIP_SRTP=required` on the caller: the text section is offered on `RTP/SAVP` with its own keys, so text delivered both ways, again after a hold/unhold pair, is encrypted text |
| `TestSRTP_RTTRawPeer` | Wire-level: a bare peer offers `RTP/SAVP` audio and text with a separate `AES_CM_128_HMAC_SHA1_32` text key; the answer keys the text section with its own key of that suite, distinct from the peer's and from the audio key; T.140 the peer sends encrypted is delivered as `rtt.received`, and text sent through the API authenticates and decodes under the answered key |
| `TestSRTP_TrunkValidation` | `POST /v1/sip/trunks` rejects an unknown `srtp`; a trunk without it reports none on `GET`; a leg's `"srtp": true` through a `disabled` trunk, named by `trunk_id` or selected by `from`, gets a 400 naming the trunk |
| `TestSRTP_TrunkOutbound` | Calls at a plain-only peer: through a `required` trunk on an `optional` server the SRTP offer is refused and the call ends; through a `disabled` trunk on a `required` server the call connects plain and carries DTMF both ways, again after hold/unhold |
| `TestSRTP_TrunkInbound` | INVITEs from a source a trunk claims follow its `srtp`: a `required` trunk 488s a plain offer on an `optional` server; a `disabled` trunk on a `required` server 488s an SDES offer and answers a plain one plain; a trunk claiming other sources leaves `SIP_SRTP=required` in force |
| `TestSRTP_ReOfferRejected` | On an SDES call under `SIP_SRTP=required`, a plain re-INVITE and a plain `UPDATE` (new port, `sendonly`) each get 488; media keeps flowing encrypted to the original port, the leg stays connected, and an SDES `UPDATE` is still answered 200 on `RTP/SAVP` |
| `TestSRTP_LegSRTPHoldsForCall` | A leg created with `"srtp": true` on an `optional` server: the peer's plain `UPDATE` gets 488, an SDES one 200 |
| `TestSRTP_PlainAnswerReason` | A peer answering an SRTP offer with plain RTP ends the leg with `reason: "not_acceptable"` |
| `TestSRTP_StreamFlag` | `GET /v1/legs/{id}/streams` reports `srtp: true` on both ends of an SDES call, on a stream added to it and in that stream's `201` view, and `false` on both ends of a plain call |
| `TestSRTP_HoldFromAnsweringSide` | Two instances: the called end holds and resumes an SDES call, so the caller answers the re-INVITEs; both ends still report `srtp` and DTMF flows both ways |
| `TestSRTP_EarlyMedia` | Two instances: an SDES call is keyed from the 183, the caller's leg reports `srtp` and decodes the callee's audio while in `early_media`, and both ends stay encrypted with DTMF both ways after the 200 OK |
| `TestSRTP_ForkedInvite` | An SDES INVITE forked to two registered contacts carries the same `a=crypto` lines on both branches; the answering branch keys the media, which authenticates under the offered key |
| `TestSRTP_PeerReOffersKeepKey` | Wire-level: a bare peer re-offers an SDES call with its key unchanged (refresh, hold, resume); each 200 stays on `RTP/SAVP` and repeats our key, the hold is answered `recvonly`, and media authenticates both ways after the resume |
| `TestRTCP_RawPeer` | Plain and SDES (SRTCP) calls with a bare peer that runs its own RTCP: the answer keeps `a=rtcp-mux`; the peer measures a round-trip time from the server's receiver reports, which proves they name its SSRC and echo its SR; `leg.disconnected` then carries `quality.outbound` with packets sent and an RTT from the peer's reports |
| `TestRTPStats_InboundAccounting` | A bare peer sends PCMU that crosses a sequence wrap with one packet lost and STUN interleaved, then changes SSRC, then restarts sequence and timestamps under that SSRC: the leg's `RTPStats` counts the RTP alone (the restart's unconfirmed first packet excluded), reports exactly one loss, and keeps the jitter at loopback level |
| `TestRTCP_NotSent` | No RTCP reaches a peer's RTP port over the first report window when the offer lacks `a=rtcp-mux` (the answer then omits it too) or under `SIP_RTCP=false`, while RTP does flow |
| `TestRTCP_InstanceToInstance` | A call between two instances: both `leg.disconnected` events carry `quality.outbound` from the other side's reports |
| `TestSIPRegister_CancelUnansweredRoutesToContact` | Deleting an unanswered outbound leg dialed to a registered AOR sends CANCEL to the registered contact (not the AOR host / VoiceBlender itself); the CANCEL Request-URI stays the dialed AOR per RFC 3261 §9.1 |
| `TestSIPRegister_Fork` | AOR registered from two raw clients; `POST /v1/legs` parallel-forks (both clients receive an INVITE, both carrying the leg ID as Call-ID); the second client answers 200 OK, the first receives CANCEL and its INVITE transaction terminates (after Timer I = 5 s for UDP) |
| `TestSIPInboundAuth_RegisterChallengeSuccess` | Consult enabled (webhook set); REGISTER parks → `sip.registration_attempt` event → `POST /v1/sip/registrations/attempts/{id}/challenge` → `401`; credentialed re-REGISTER (same Call-ID) verifies → `200 OK` and a live binding |
| `TestSIPRegister_AcceptClaimsAppID` | Accepting the first REGISTER with `app_id: acme` claims the binding: `sip.registration_active` carries `acme`, the first attempt is unscoped while the refresh attempt carries `acme`, a refresh accepted without `app_id` keeps the owner, `GET /v1/sip/registrations` shows it, and an INVITE from the registered socket rings with `app_id: acme` despite a spoofed `X-App-ID` |
| `TestSIPRegister_ChallengeClaimsAppID` | `app_id` given on a challenge survives to the binding made by the credentialed re-REGISTER (which is not consulted again) and to its `sip.registration_active` event |
| `TestSIPInboundAuth_RegisterChallengeMaxExpires` | Challenge with `max_expires: 30`; the UA requests 600 s and the credentialed re-REGISTER binds at `granted_expires_seconds == 60` (the cap floored to the 60 s minimum) |
| `TestSIPInboundAuth_RegisterChallengeWrongPassword` | Same challenge flow but the retry signs with a wrong password → `403 Forbidden` and no binding is created |
| `TestSIPInboundAuth_RegisterTimeoutAcceptsWhenConfigured` | With `SIP_INBOUND_REGISTER_DEFAULT=accept`, the REGISTER is surfaced (`sip.registration_attempt` fires) and, with no client decision, the fallback binds it with `200 OK` after the consult window |
| `TestSIPInboundAuth_RegisterTimeoutRejectsByDefault` | Shipped fail-closed default (`SIP_INBOUND_REGISTER_DEFAULT=reject`): an undecided REGISTER is denied `403` and never binds |
| `TestSIPInboundAuth_InviteChallengeSuccess` | Inbound INVITE → `POST /v1/legs/{id}/challenge` → `401`; credentialed re-INVITE surfaced as a new `leg.ringing` with `authenticated=true` + `auth_username`; answered → `200 OK` |
| `TestTrunk_SIPRegister_HappyPath` | `POST /v1/sip/trunks {"type":"sip_register",...}` → 202; the fake registrar receives one REGISTER, returns 200 with `Expires=120`; trunk status flips to `active`; `sip.outbound_registration_active` event emitted; no response body leaks `password` |
| `TestTrunk_SIPRegister_ViaOffersRport` | The REGISTER the fake registrar receives from a wired-up trunk carries `;rport` on its Via, so a NATed deployment gets the response back on the socket it actually sent from |
| `TestTrunk_SIPRegister_DigestAuth` | Fake registrar challenges the initial REGISTER with `401 Unauthorized` + `WWW-Authenticate`; the trunk computes the digest response and the second REGISTER carries an `Authorization` header that the registrar accepts |
| `TestTrunk_SIPRegister_Refresh` | Registrar grants `Expires=2`; the trunk refreshes at `granted * SIP_OUTBOUND_REGISTRATION_REFRESH_RATIO` (default 0.5) so a second REGISTER hits the registrar within ~1 s |
| `TestTrunk_SIPRegister_Unregister` | `DELETE /v1/sip/trunks/{id}` returns 202; a final REGISTER with `Expires: 0` lands at the registrar; `sip.outbound_registration_expired` event with `reason: unregistered`; subsequent `GET /v1/sip/trunks/{id}` returns 404 |
| `TestTrunk_SIPRegister_RefreshFailedEmitsExpired` | First REGISTER succeeds with `Expires=1`, then the registrar rejects every subsequent REGISTER with 503. After the granted lifetime lapses, exactly one `sip.outbound_registration_expired` event with `reason: refresh_failed` is emitted; the trunk keeps retrying in the background |
| `TestTrunk_SIPRegister_OutboundCallUsesTrunk` | After REGISTER, `POST /v1/legs {"type":"sip","to":"sip:bob@<non-listening host>","from":"alice"}` auto-attaches the trunk's credentials and adds a `Route: <registrar_uri;lr>` header, which is the only way the INVITE reaches the registrar. The bare `from` carries no host, so the From and P-Asserted-Identity land in the trunk's AOR realm (`sip:alice@vb.test`) rather than the engine's public host (all verified at the fake registrar) |
| `TestTrunk_SIPRegister_OutboundCallToRegistrarHasNoRoute` | Same call with `to` naming the registrar's own socket: the INVITE carries no redundant `Route` header, while the trunk's From identity still applies |
| `TestTrunk_SIPRegister_OutboundCallFromFullURI` | Same call to the registrar with `from` given as the full URI `sip:alice@vb.test`: trunk matching still hits (From in the AOR realm) and the From/P-Asserted-Identity are well-formed. Guards the two-`@` From (`sip:sip:alice@vb.test@<public host>`) produced when the whole URI landed in the user part |
| `TestTrunk_SIPRegister_OutboundCallFromHostNormalized` | `from: "sip:alice@VB.TEST"` — the caller's spelling of the host does not reach the wire: trunk matching still hits and the From goes out as `sip:alice@vb.test`, while the case-sensitive user-part is unchanged |
| `TestTrunk_SIPRegister_InboundInheritsAppID` | Two trunks with different `app_id`s registered against the same fake registrar; an INVITE from that host addressed to each trunk's Contact user rings with that trunk's `trunk_id` and `app_id`, and the trunk's `app_id` beats a spoofed `X-App-ID` header |
| `TestTransfer_ReferInheritsTrunkIdentity` | instB holds a registered trunk (AOR `sip:alice@vb.test`) whose registrar is instA, and calls instA over it; instA answers and then REFERs instB to instC. instB's auto-dialled transfer leg goes out under the trunk — its `leg.ringing` carries `from: "sip:alice@vb.test"` and the referrer's `trunk_id` — so the INVITE inherits the trunk's credentials and Route instead of going out unauthenticated |
| `TestTrunk_IPIP_CreateGetDelete` | `POST /v1/sip/trunks {"type":"ip_ip",...}` → 202 with `status: active`; the snapshot carries the `ip_ip` block (peer, AOR, default username, effective `inbound_sources` including the peer literal) and never the password; the peer receives no REGISTER and no OPTIONS; `DELETE` → 202, then 404, with no trunk event published |
| `TestTrunk_IPIP_Validation` | 400 for a missing `ip_ip` block or `peer_uri`, a non-SIP `peer_uri`, a hostname or `/0` entry in `inbound_sources`, a `username` without `password`, and an out-of-range `options_ping_interval_seconds` |
| `TestTrunk_IPIP_OutboundByTrunkID` | `POST /v1/legs` with `trunk_id`: a call to a port nothing listens on reaches the peer through a loose `Route` with the Request-URI intact, the From realm is the engine's own host (the trunk has no AOR), and `leg.ringing` carries `trunk_id`; a call whose `to` already targets the peer carries no `Route` at all |
| `TestTrunk_IPIP_OutboundByFromAOR` | An `ip_ip` trunk with an `aor` is selected by `from` alone, as a bare user-part and as a full URI; the From / P-Asserted-Identity go out in the AOR realm |
| `TestTrunk_IPIP_TrunkIDBeatsFrom` | `from` matches one trunk's AOR while `trunk_id` names another: the INVITE reaches only the named trunk's peer |
| `TestTrunk_IPIP_DigestAuth` | The peer answers the INVITE with `407`; the retry carries `Proxy-Authorization` with the trunk's username |
| `TestLeg_TrunkID_SIPRegister` | `trunk_id` selects a `sip_register` trunk too: with `from` omitted the INVITE goes out under the trunk's AOR with the registrar `Route` |
| `TestLeg_TrunkID_Unknown` | `POST /v1/legs` with an unknown `trunk_id` returns 404 and creates no leg |
| `TestTrunk_IPIP_InboundByPeerSocket` | Two `ip_ip` trunks peered with two raw clients on one address: an INVITE from each client's port is tagged with its own trunk, and the trunk's `app_id` beats a spoofed `X-App-ID` |
| `TestSIPCallID_Inbound` | A raw INVITE rings with its own Call-ID as `sip_call_id`, distinct from `leg_id`, on `leg.ringing`, the leg view and `leg.disconnected` |
| `TestSIPCallID_OutboundIsLegID` | `POST /v1/legs` to a registered AOR: the 201 leg view and `leg.ringing` report `sip_call_id` equal to `leg_id` before the INVITE is answered, the INVITE the contact receives carries that Call-ID, and the connected leg's view and its `leg.disconnected` report it too |
| `TestVSI_SIPCallID` | Over `/v1/vsi`: an inbound raw INVITE's Call-ID is on the `leg.ringing` and `leg.disconnected` frames and the `get_leg` result; an outbound `create_leg` to a registered AOR returns `sip_call_id` equal to the leg id, the INVITE carries it, and `get_leg` and the `leg.disconnected` frame report it |
| `TestSIPInbound_CustomHeadersAnyCase` | A raw INVITE carrying upper- and lower-case `X-`/`P-` headers: all of them appear on `leg.ringing` `sip_headers` and on the leg view's `headers`/`sip_headers` keyed as received, other headers are left out, and a lower-case `x-app-id` sets the leg's `app_id` |
| `TestTrunk_IPIP_InboundByCIDR` | A hostname peer recognised only through `inbound_sources`; once a second trunk lists a longer matching prefix, the call is attributed to that one |
| `TestTrunk_IPIP_InboundUnmatchedStillRings` | `inbound_sources` is a matching rule, not an access list: an INVITE from an address no trunk lists still rings, with no `trunk_id` and no `app_id` |
| `TestTrunk_IPIP_OptionsPing_UpDownUp` | With `options_ping_interval_seconds: 1`: a `200` publishes `sip.trunk_up`; switching the peer to `503` publishes `sip.trunk_down` and flips the trunk to `failed` with `last_error`; a call through the failed trunk is still sent; a `404` counts as up and publishes a second `sip.trunk_up`; further pings publish nothing |
| `TestTrunk_IPIP_OptionsPing_Unreachable` | A peer nothing listens on: `sip.trunk_down` with no status code, trunk `failed`, never a `sip.trunk_up` |
| `TestTrunk_IPIP_OptionsPing_SilentDelete` | Deleting a trunk while its OPTIONS is still unanswered publishes no trunk event |
| `TestTrunk_IPIP_GlobalProxyAdopted` | A trunk created with `SIP_OUTBOUND_PROXY` set reports it as `outbound_proxy`; its OPTIONS (Request-URI still the unroutable peer, no `Route`) and its INVITE (loose `Route` to the proxy) both arrive at the proxy; a call from the proxy's address is not tagged with the trunk |
| `TestTransfer_ReferInheritsIPIPTrunk` | instB dials instA through an `ip_ip` trunk that has no AOR; instA REFERs it to instC and the auto-dialled leg's `leg.ringing` carries the same `trunk_id` and the referrer's caller ID |
| `TestVSI_Trunk_IPIP_Lifecycle` | `create_sip_trunk` with `type: ip_ip` over VSI returns an active trunk, `sip.trunk_up` fires, `get_sip_trunk` returns the `ip_ip` block without the password, and `delete_sip_trunk` removes it |
| `TestVSI_CreateLeg_UnknownTrunk` | `create_leg` with an unknown `trunk_id` returns a VSI `error` frame with code 404 |
| `TestTrunk_TypeUnknown_BadRequest` | `POST /v1/sip/trunks {"type":"bogus"}` returns 400 with an "unknown trunk type" error |
| `TestVSI_Trunk_Lifecycle` | Full trunk lifecycle over the `/v1/vsi` WebSocket: `create_sip_trunk` → `list_sip_trunks` → `get_sip_trunk` → `delete_sip_trunk`; the trunk REGISTERs at the fake registrar, list/get return it without leaking `password`, and a get after delete returns an error frame |
| `TestVSI_Trunk_CreateValidationError` | `create_sip_trunk` with a missing `sip_register` block returns a VSI `error` frame with code 400 (not silently accepted) |
| `TestTrunk_OutboundProxy_RegisterRoutedViaProxy` | Trunk whose `registrar_uri` points at a port nothing listens on and whose `outbound_proxy` points at the fake: the REGISTER arrives at the proxy — so the proxy socket really was the transport destination — carrying **no** `Route` header while its Request-URI still names the unreachable registrar, and the trunk reaches `active`. A pre-loaded Route is deliberately absent: a proxy that does not recognise the Route URI as one of its own forwards the REGISTER back at itself rather than popping it, and the registration times out with no response. `GET /v1/sip/trunks/{id}` reports the proxy |
| `TestTrunk_NoProxy_RegisterHasNoRoute` | Backwards-compatibility pin: with no proxy configured anywhere the REGISTER carries no `Route` header at all and the snapshot omits `outbound_proxy` |
| `TestTrunk_OutboundProxy_InviteRoutedViaProxy` | With the same trunk, `POST /v1/legs` with a matching `from` sends the INVITE to the proxy with the proxy's `Route`, leaving the dialed `to` intact as the Request-URI |
| `TestLeg_OutboundProxy_Explicit` | Per-call `outbound_proxy` with no trunk involved: the INVITE reaches the named proxy and the Request-URI is unchanged |
| `TestLeg_OutboundProxy_OverridesTrunk` | Leg beats trunk — the per-leg proxy receives the INVITE while the trunk's own next hop does not |
| `TestLeg_GlobalOutboundProxy_Default` | `SIP_OUTBOUND_PROXY` with no trunk and no per-leg value: the INVITE routes via the configured default |
| `TestLeg_OutboundProxy_Invalid` | `POST /v1/legs` with a malformed `outbound_proxy` returns 400 before any leg is created |
| `TestTLSTrust_LegacyCNRejectedByDefault` | A `sips:` trunk against a registrar whose self-signed cert names itself only in the Common Name (no SAN): with no trust options the handshake fails, the trunk goes to `failed` with the `x509` error in `last_error`, and no REGISTER reaches the registrar |
| `TestTLSTrust_PerTrunkSkipVerify` | The narrow fix: `sip_register.tls_insecure_skip_verify: true` on that trunk registers successfully, reaches `active`, and the flag comes back in the trunk snapshot |
| `TestTLSTrust_PooledConnectionSharedAcrossTrunks` | Pins the consequence of exemptions applying at handshake time: sipgo pools TLS connections per remote socket, so a later unexempted trunk to the same peer rides the exempted connection |
| `TestTLSTrust_CAFileStillChecksName` | `SIP_TLS_CA_FILE` pinning that registrar's certificate is not enough — the name is still verified, so a SAN-less cert fails with the legacy Common Name error |
| `TestTLSTrust_InsecureSkipVerify` | `SIP_TLS_INSECURE_SKIP_VERIFY=true` (server-wide, no CA file) registers against the same untrusted peer |
| `TestTLSTrust_SipsRecipientDialsTLS` | `POST /v1/legs` with `to: "sips:bob@localhost:<port>"` reaches a peer that speaks **TLS only** — proof the scheme selects the transport. Fails without the next-hop derivation in `Invite`: sipgo's own resolution leaves a `sips:` Request-URI on UDP, so the INVITE went to a UDP socket nothing was listening on |
| `TestSIPUpdate_SessionTimerRefresh` | In-dialog UPDATE (RFC 3311) with no body and a `Session-Expires` header is accepted with 200 OK and the `Session-Expires` value is echoed (RFC 4028 §10) — guards against the legacy 405 Method Not Allowed response for session-timer refreshes |
| `TestSessionTimer_OutboundLegRefreshesAsUAC` | A raw UA answers an outbound call with `Session-Expires: 2;refresher=uac`, and again with no refresher named. VoiceBlender is the UAC on that leg, so it sends a refresh re-INVITE every half interval and the leg stays connected. Before the fix no refresh was sent and the leg ended as `session_expired` |
| `TestSessionTimer_OutboundLegLeavesRefreshToUAS` | With `refresher=uas` in the answer the far end refreshes: the outbound leg sends no refresh of its own, and accepts the far end's UPDATE refresh |
| `TestSessionTimer_RefreshCarriesSessionExpires` | The refresh re-INVITE carries `Supported: timer` and `Session-Expires: <interval>;refresher=uac` (RFC 4028 §7.4), so the far end keeps its timer running and the role stays with VoiceBlender |
| `TestSessionTimer_RefreshKeepsHold` | The refresh repeats the direction the call already has: `a=sendonly` after `POST /v1/legs/{id}/hold` (the hold 200 OK repeats `Session-Expires`, which keeps the timer running). A refresh that offered `sendrecv` took a held call off hold. A hold from the far end resets the timer to at least 90 s, or turns it off, so the `a=recvonly` case is covered by the `internal/leg` unit test |
| `TestSessionTimer_FollowsFarEndRequest` | A raw UA answers an outbound call with `Session-Expires: 4;refresher=uac`, so VoiceBlender refreshes every 2 s. It then hands the role to the far end by UPDATE and by re-INVITE: the 200 OK echoes the request and the leg stops refreshing. A request for 2 s is answered with 90 s, the minimum. Before the change the leg kept the role from call setup and went on refreshing. Handing the role to VoiceBlender, a new interval and a timer started in mid call are covered by the `internal/leg` unit tests, since at a 90 s minimum the first refresh is 45 s away. An UPDATE with no `Session-Expires` turns the timer off: the 200 OK carries none and the refreshes stop. Each 200 OK that makes the far end the refresher carries `Require: timer` |
| `TestSessionTimer_RefusedOfferLeavesTimer` | A re-INVITE whose offer gets 488 (no common codec) and that hands the refresher role to the far end changes nothing: the leg goes on refreshing, since the far end got no 200 OK |
| `TestSessionTimer_GlareKeepsFarEndTimer` | Glare. VoiceBlender's refresh is left unanswered while the far end's UPDATE takes the refresher role and gets its 200 OK. The far end then answers the refresh with 491. The leg stays connected, since the UPDATE refreshed the session. An expiry armed at a quarter of the old interval would end the leg after 1 s |
| `TestSessionTimer_InitialAnswerRequiresTimer` | A raw UA sends an INVITE with `Supported: timer`. The 200 OK carries `Require: timer` when it makes the caller the refresher (`refresher=uac`), and not when VoiceBlender refreshes |
| `TestSessionTimer_OwnReInviteCarriesTimer` | The hold re-INVITE VoiceBlender sends repeats the call's timer: `Supported: timer` and `Session-Expires: 90;refresher=uac` when VoiceBlender refreshes, `90;refresher=uas` when the far end does, and no `Session-Expires` on a call without a timer. Before the change it carried none, which turns the timer off at a far end that follows RFC 4028 §7.4 |
| `TestSessionTimer_FollowsAnswerToOwnReInvite` | The 200 OK to that hold re-INVITE settles the timer: with no `Session-Expires`, or with `refresher=uas`, the leg stops refreshing; with `refresher=uac` on a call where the far end refreshed, VoiceBlender sends the next refresh, still `a=sendonly`. Before the change the leg ignored the 200 OK and kept the timer from call setup |
| `TestSIPUpdate_OutOfDialogRejected` | UPDATE that doesn't match any active dialog gets 481 Call/Transaction Does Not Exist (RFC 3311 §5.2), not 405 |
| `TestLiveKit_PublishLegLifecycle` | Gated on `LIVEKIT_TEST_*` env vars. `POST /v1/legs type=livekit_room` creates a `livekit_publish` leg with the correct `livekit_identity` / `livekit_room` headers; `DELETE` tears it down with `leg.disconnected`. |
| `TestLiveKit_RemoteParticipantBecomesLeg` | Gated on `LIVEKIT_TEST_*` env vars. VB joins the LK room via the API; a second LK client (driven by `lkmedia.NewTransport`) joins the same room; VB auto-registers a `livekit_participant` leg with role `livekit_listen`. Disconnecting the second client triggers `leg.disconnected` for the participant leg. |
| `TestLiveKit_BadTokenReturns502` | Gated on `LIVEKIT_TEST_*` env vars. A JWT signed with the wrong secret causes the LK server to reject the JOIN; VB returns 502 with no leg registered. |
| `TestIPAllowlist_DefaultAllowsLoopback` | Default config (no `ALLOWED_IPS`) — loopback request returns 200 (sanity baseline). |
| `TestIPAllowlist_LoopbackAllowed` | `ALLOWED_IPS=127.0.0.1` — loopback request returns 200. |
| `TestIPAllowlist_LoopbackRejected` | `ALLOWED_IPS=10.0.0.0/8` — loopback request returns 403. |
| `TestIPAllowlist_MixedListWithRanges` | `ALLOWED_IPS` mixing IPv4 CIDR, IPv4 literal, and IPv6 CIDR in one value — loopback still matches the literal entry. |
| `TestIPAllowlist_VSIWebSocketRejected` | `ALLOWED_IPS=10.0.0.0/8` — `ws://host/v1/vsi` handshake from loopback fails (allowlist gates WebSocket upgrades). |
| `TestIPAllowlist_TrustProxyHeadersUsesXFF` | `TRUST_PROXY_HEADERS=true` — leftmost `X-Forwarded-For` entry is used for the allowlist match. |
| `TestIPAllowlist_XFFIgnoredWhenTrustProxyOff` | Default `TRUST_PROXY_HEADERS=false` — `X-Forwarded-For` is ignored; only the socket peer is consulted. |
| `TestIPAllowlist_RejectedBody` | Rejected requests return the standard `{"error":"forbidden"}` envelope with status 403. |
| `TestSIPAllowedIPs_AcceptedCall` | `SIP_ALLOWED_IPS` unset, `0.0.0.0/0`, `127.0.0.0/8` and a mixed list naming the peer: a call between two instances connects and is torn down by the far end's BYE, and neither side counts a rejection |
| `TestSIPAllowedIPs_UnlistedInviteDropped` | `SIP_ALLOWED_IPS=10.0.0.0/8` — an INVITE from loopback gets no response at all (not even `100 Trying`), creates no leg and publishes no `leg.ringing` |
| `TestSIPAllowedIPs_UnlistedRegisterAndOptionsDropped` | The filter is not INVITE-specific: REGISTER from an unlisted source gets no response and no `sip.registration_attempt` / `sip.registration_active`, and OPTIONS is not answered |
| `TestSIPAllowedIPs_TCP_ListedAccepted` | Over TCP with `SIP_TCP_ENABLED=true`, a listed source completes INVITE, ACK and BYE |
| `TestSIPAllowedIPs_TCP_UnlistedDropped` | Over TCP, an unlisted source's INVITE gets no response and creates no leg |
| `TestSIPAllowedIPs_InDialogRequestDropped` | The list covers in-dialog requests: a call dialed to an unlisted peer connects (responses are not filtered), but that peer's BYE is dropped and the leg stays connected |
| `TestSIPAllowedIPs_RejectedMetric` | A dropped request increments `voiceblender_sip_requests_rejected_total` on `/metrics` |
| `TestAgentSession_StuckPeerReleasesSession` | A local WS server completes the agent handshake and then stops draining (small receive buffer, so the client's send buffer fills in milliseconds). The write deadline breaks the send loop, whose exit cancels the recv loop, so `Start` returns and `Running()` goes false in well under a second instead of stranding the session — no external provider or API key needed. |
| `TestLeak_VSIZombieConnection` | A VSI client whose TCP has gone half-open (no FIN, no RST, no traffic) is freed by the idle read deadline: `vsiRecvLoop` wakes, unsubscribes from the bus, and every goroutine it pinned drains back to baseline. |
| `TestLeak_VSIStalledReader` | The write-side sibling: the client stays connected and simply stops draining, which the read deadline cannot detect. The write deadline fires, the server hangs up, and the goroutines drain — the read timeout is left at its 60s default so the test cannot pass by the wrong mechanism. |
| `TestTTSPreflight_CommitAvoidsSynthesisLatency` | The feature's whole justification, measured on a real call: a fixture provider with a 700 ms synthesis delay is driven twice, once through `POST /legs/{id}/tts` and once through preflight + commit. Both latencies are logged; the test fails if commit → first audio is no better than paying the synthesis delay. |
| `TestTTSPreflight_DiscardOverVSI` | The `leg_tts_preflight` / `leg_tts_discard` VSI commands over `/v1/vsi`: staging returns `status:"staged"`, `tts.staged` arrives, discarding returns `status:"discarded"` and publishes `tts.discarded{reason:"app"}`, and the discarded utterance never produces `tts.started`. |
| `TestTTSPreflight_ExpiresAfterTTL` | With `TTS_PREFLIGHT_TTL=300ms`, a staged utterance nobody commits is dropped with `reason:"expired"`, and committing the id afterwards is a 404 rather than a silent no-op. |
| `TestTTSPreflight_LegHangupDiscards` | Hanging up mid-stage drops the buffered audio with `reason:"leg_gone"` instead of holding it for the rest of the TTL. |
| `TestDeepgramFlux_TurnLifecycle` | Live `/v2/listen`: real speech (synthesized through Deepgram TTS, so only `DEEPGRAM_API_KEY` is needed) is streamed at wall-clock speed with `eager_eot_threshold` set. Asserts an `end_of_turn` with a non-empty transcript matching the preceding `eager_end_of_turn`, and exactly one final `stt.text` per turn, marked `speech_final`. **Skipped unless `DEEPGRAM_API_KEY` is set.** |
| `TestDeepgramV1_SpeechFinalAndUtteranceEnd` | The v1 fallback mode against the live API: with `utterance_end_ms=1000` and `partial:false`, an `utterance_end` turn event and a `speech_final` transcript both arrive, and **no interim transcripts leak** despite `interim_results` being forced on the wire. **Skipped unless `DEEPGRAM_API_KEY` is set.** |
| `TestSpeechmaticsMock_LegLifecycle` | The whole REST→provider→bus path on a live call with **no Speechmatics account**: `SPEECHMATICS_URL` points the instance at a scripted mock of the Realtime v2 endpoint. Asserts the handshake (`Authorization: Bearer` from `SPEECHMATICS_API_KEY`, `pcm_s16le`/16 kHz, `utterance_end_ms:800`→`end_of_utterance_silence_trigger:0.8`, `endpointing:1000`→`max_delay:1`), that leg audio arrives as binary frames, that an utterance split across two `AddTranscript` segments surfaces as one `stt.turn` `end_of_turn` with the segments joined, six words (punctuation excluded) and the audio window in milliseconds, that one interim plus two final `stt.text` events are published with `speech_final` never set, and that `DELETE /stt` closes the session with `EndOfStream`. **Runs unconditionally.** |
| `TestSpeechmaticsMock_Finalize` | `POST /stt/finalize` against the mock: the flush reaches the wire as `ForceEndOfUtterance`, the response is `200 stt_finalized` (not the 501 the other providers give), the forced `EndOfUtterance` becomes an `end_of_turn`, and the session survives — a second start is a 409 and no `EndOfStream` was sent. **Runs unconditionally.** |
| `TestSpeechmaticsMock_DefaultEndOfUtterance` | The default that makes turn events work at all: a request with no timing fields still asks for `end_of_utterance_silence_trigger: 0.6` and `language: en`, while `max_delay` and `enable_partials` stay off the wire. **Runs unconditionally.** |
| `TestVendorDataHandling_RegionAndRetentionFlags` | `DEEPGRAM_BASE_URL`/`ELEVENLABS_BASE_URL` pointed at one mock origin with `DEEPGRAM_MIP_OPT_OUT=true` and `ELEVENLABS_ENABLE_LOGGING=false`: Deepgram v1 STT, Flux, Deepgram TTS and the Deepgram Voice Agent all dial the configured origin with `mip_opt_out=true` (in the agent's `Settings` frame), ElevenLabs STT carries `enable_logging=false`, and the ElevenLabs agent dials the configured origin. No vendor account needed. |
| `TestAgent_LegDetachDiscardsBufferedSpeech` | A mock ElevenLabs agent bursts 6 s of speech into a standalone SIP leg, far faster than real time. `DELETE /agent` must silence the far end within 1.5 s (`speaking.stopped` on the other instance) and it must stay silent, instead of the buffered speech playing on — interleaved frame by frame with whatever the app plays next. No vendor account needed. |
| `TestAgent_LegInterruptionDiscardsBufferedSpeech` | Same setup; the mock sends an `interruption` instead. The far end goes silent within 1.5 s while the agent stays attached (the following `DELETE /agent` is a 200). No vendor account needed. |
| `TestAgent_PipecatInterruptionDiscardsBufferedSpeech` | A mock Pipecat bot speaking upstream's protobuf wire format sends an RTVI `bot-transcription` (must arrive as `agent.agent_response`), bursts 6 s of speech, then an `InterruptionFrame`. The far end goes silent within 1.5 s while the agent stays attached. No Pipecat install needed. |
| `TestAgent_VAPIInterruptionDiscardsBufferedSpeech` | `VAPI_BASE_URL` points at a mock VAPI: `POST /call` must arrive there with the configured key and `assistantId`, and returns a `listenUrl` on the same mock. Its WebSocket sends an assistant `transcript` (must arrive as `agent.agent_response`), bursts 6 s of speech, then `user-interrupted`. The far end goes silent within 1.5 s while the agent stays attached. Never contacts the real VAPI service. |
| `TestAgent_LegSwapKeepsNewAgent` | `DELETE /agent` on a standalone leg followed at once by `POST /agent/elevenlabs`, on a live call against a mock vendor origin: 500 ms later the second agent is still attached (`DELETE /agent` is a 200, not a 404). The first session returns on the leg's next audio frame, after the second agent is attached, and must not detach it. No vendor account needed. |
| `TestAgent_RoomSwapKeepsNewAgent` | The same swap on a room agent. A room agent's session returns as soon as it is stopped, so only the unit test forces the order that matters. |
| `TestSTT_LegRestartKeepsNewTranscriber` | `DELETE /stt` on a standalone leg followed at once by `POST /stt` with another provider: 500 ms later the second transcriber is still registered (`DELETE /stt` is a 200, not a 404). |
| `TestSpeechmaticsSTT_Connectivity` | The cheap liveness check: the Realtime v2 handshake is accepted, ~2 s of silence streams through, and `EndOfStream` tears the session down so `Start` returns and `Running()` goes false. **Skipped unless `SPEECHMATICS_API_KEY` is set.** |
| `TestSpeechmatics_TurnLifecycle` | Live Realtime v2 with default turn detection: real speech (synthesized through Deepgram TTS) streams at wall-clock speed followed by a 4 s pause. Asserts an `end_of_turn` carrying the utterance text, word timings and a positive audio window, that only `end_of_turn` events are emitted, that no interim leaks with `partial:false`, that no transcript claims `speech_final`, and that the recognized text contains the spoken phrase. **Skipped unless both `SPEECHMATICS_API_KEY` and `DEEPGRAM_API_KEY` are set** (the latter only to synthesize the fixture). |
| `TestSpeechmatics_ForceEndOfUtterance` | The `/stt/finalize` path against the live API: with a deliberately slow 2000 ms silence trigger, `Finalize` is called mid-speech and must close a turn on its own, so the run ends with at least two `end_of_turn` events where an unforced run of the same audio produces one. **Skipped unless both `SPEECHMATICS_API_KEY` and `DEEPGRAM_API_KEY` are set.** |
| `TestHarnessPortsStayBelowTheEphemeralPool` | Every instance constructor (default, metrics, IPv6, dual-stack) takes its SIP port from the reserved band and gives its engine an RTP allocator, both below the OS ephemeral pool, with pion's range disjoint from the SIP RTP pool. A constructor that skips the wiring brings back RTP-into-a-SIP-port flake. |
| `TestRTPSessionsBindInsideThePool` | Sessions created from an instance's allocator bind inside its pool — a nil allocator would silently fall back to `:0`. |
| `TestSIPPortsDifferPerLiveInstance` | No two live instances are given the same SIP port — an engine's sockets outlive the test that created it. |
| `TestReservedSIPPortsSkipBoundPorts` | A port anything is bound to is skipped rather than reserved, which is what makes reusing the band safe. |

---

### Port bands used by the harness

Every port the harness picks sits below the OS ephemeral range (Linux
32768-60999, macOS 49152-65535), so nothing it binds can collide with a port
the kernel hands to an unrelated `:0` bind:

| Band | Use |
|------|-----|
| 8192-16383 | SIP ports, one per instance, checked free before use and only reused after the whole band |
| 16384-28671 | RTP, one pool shared by every instance in the process |
| 28672-32767 | `RTP_PORT_MIN`/`RTP_PORT_MAX` — pion's range for WebRTC/LiveKit/WhatsApp/MoQ legs |
| 6000-8191 | Third-party endpoints of the [interop suite](#interop-tests-third-party-sip-endpoints), on the host network |

Wiring lives in `tests/integration/ports_test.go`; new instance constructors
must use `reserveSIPPort` and `testRTPAllocator` rather than binding `:0`.

---

### LiveKit integration tests — env-var setup

The three `TestLiveKit_*` tests above are skipped unless **all** of these env vars are set:

| Variable | Description |
|----------|-------------|
| `LIVEKIT_TEST_URL` | LiveKit server endpoint (e.g. `ws://localhost:7880` or `wss://lk.example.com`) |
| `LIVEKIT_TEST_KEY` | LiveKit API key used to mint test JWTs |
| `LIVEKIT_TEST_SECRET` | LiveKit API secret used to mint test JWTs |

Quick local setup with `livekit-server` in Docker:

```bash
docker run --rm -p 7880:7880 \
  -e LIVEKIT_KEYS="devkey: secret" \
  livekit/livekit-server --dev

export LIVEKIT_TEST_URL=ws://localhost:7880
export LIVEKIT_TEST_KEY=devkey
export LIVEKIT_TEST_SECRET=secret

go test -tags integration -v -timeout 120s -run TestLiveKit_ ./tests/integration/
```

The tests use `lkmedia.NewTransport` directly to act as a second LK client joining the same room — no separate LK client SDK or browser is required.

## Interop Tests (third-party SIP endpoints)

Every other SIP test runs VoiceBlender against another in-process VoiceBlender
or a bare sipgo client, so both ends share one SIP/SDP/RTP implementation and
a bug both sides agree on goes unnoticed. The interop suite puts a real,
independent SIP stack on the far end — FreeSWITCH today — and checks
signalling, audio (by tone frequency), DTMF, SRTP, transfers, registration
and trunks in both call directions.

The suite lives next to the integration tests but builds only with the extra
`interop` tag, so `make test-integration` is unaffected and needs no Docker.

### Requirements

- Docker, and a host where `--network host` works (Linux). The endpoint binds
  `127.0.0.1` alongside the in-process VoiceBlender instances.
- Ports 6000-8191 free on `127.0.0.1`. FreeSWITCH uses 7021 (event socket),
  7060 (UDP/TCP), 7061 (TLS), 7062 (digest-auth profile), 7063 (stoppable
  profile for OPTIONS-ping tests) and 7100-7999 for RTP.
- The first run pulls the pinned image (`safarov/freeswitch`, FreeSWITCH
  1.11.3, pinned by digest).

### Run

```bash
# Everything: peers unit tests, then the interop suite (~10 min)
make test-interop

# Skip the slow cases (session-timer expiry, registration refresh, 20 s continuity)
go test -tags 'integration interop' -short -v -run '^TestInterop' ./tests/integration/

# One test
go test -tags 'integration interop' -v -run '^TestInterop_DTMF_RFC2833$' ./tests/integration/

# Unit tests of the endpoint drivers (event socket parser, config rendering)
go test ./tests/integration/peers/...
```

The harness starts the container on first use, once per `go test` run, and
removes it in `TestMain`. Leftovers from an aborted run carry the
`vb-interop` label and are replaced on the next run:

```bash
docker ps -a --filter label=vb-interop
```

### Environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `VB_INTEROP_PEERS` | `freeswitch` | Comma-separated endpoints to run every test against. |
| `VB_INTEROP_FREESWITCH_IMAGE` | pinned `safarov/freeswitch` digest | Docker image to run instead. |
| `VB_INTEROP_FREESWITCH_REUSE` | unset | Keep the container after the run and reuse it on the next one, as long as the rendered config is unchanged. Saves the startup when iterating. Config, recordings and logs live in `$TMPDIR/vb-interop-freeswitch/`. |
| `VB_INTEROP_FREESWITCH_SIPTRACE` | unset | Log every SIP message FreeSWITCH sends and receives. |
| `VB_INTEROP_FREESWITCH_LOGLEVEL` | `info` | FreeSWITCH log level (`debug` for media negotiation detail). |

### Debugging a failure

- The FreeSWITCH log is `log/freeswitch.log` under the config dir — keep it
  with `VB_INTEROP_FREESWITCH_REUSE=1` and add `VB_INTEROP_FREESWITCH_SIPTRACE=1`
  to see the wire.
- A failed wait prints the channel's event history, e.g.
  `waiting for unheld: ... (events: CHANNEL_CREATE,...,CHANNEL_HOLD)`.
- With a reused container, `docker exec vb-interop-freeswitch fs_cli -H 127.0.0.1 -P 7021 -p ClueCon`
  gives a FreeSWITCH console.

### Interop test list

Each test runs once per endpoint (`TestInterop_X/freeswitch`), and most once
per call direction (`vb-dials`, `peer-dials`) and per codec (PCMU, PCMA,
G722, OPUS). A case the endpoint cannot perform is skipped, not failed.

| Test | Description |
|------|-------------|
| `TestInterop_PeerPortsOutsideHarnessBands` | The 6000-8191 peer band stays clear of the harness's SIP and RTP bands. |
| `TestInterop_VBToPeer_VBHangsUp` / `_PeerHangsUp` | Answered call, BYE from each side; reasons and Q.850 causes on both ends. |
| `TestInterop_VBToPeer_CancelWhileRinging` | VoiceBlender cancels; the peer sees ORIGINATOR_CANCEL. |
| `TestInterop_VBToPeer_PeerRejects` | 486 / 603 / 404 map to busy / declined / not_found. |
| `TestInterop_VBToPeer_RingTimeout` | `ring_timeout` expires and CANCELs the peer. |
| `TestInterop_VBToPeer_EarlyMedia` | 183 with a tone reaches the leg in `early_media`, then the call is answered. |
| `TestInterop_PeerToVB_*` | Answer through the API, hangup from each side, DELETE with a reason (486/603/480 on the wire), caller CANCEL. |
| `TestInterop_Media_Codecs` | Each codec and direction: both ends run the codec, a tone arrives each way. |
| `TestInterop_Media_WidebandEndToEnd` | A 5 kHz tone survives G722 and Opus in both directions (no hop through 8 kHz). |
| `TestInterop_Media_EchoRoundTrip` | VoiceBlender's tone comes back through the peer's echo. |
| `TestInterop_Media_Continuity` | 20 s of tone each way with no dropout in any 100 ms window. Skipped with `-short`. |
| `TestInterop_DTMF_RFC2833` | `0123456789*#` each way, once and in order, per codec and direction. |
| `TestInterop_CodecSelect_*` | Answering with each offered codec; 400 for a codec not offered. |
| `TestInterop_CodecRenegotiation` | Peer re-INVITEs PCMU→G722→OPUS→PCMA→PCMU; both ends switch codec and rate, audio stays clean. |
| `TestInterop_SDPOriginStableAcrossReOffers` | VoiceBlender keeps its `o=` session id and bumps the version across a re-negotiation (RFC 3264 §8). |
| `TestInterop_CustomHeaders` | X- headers pass through in both directions. |
| `TestInterop_Hold_PeerHolds` / `_VBHolds` | Hold and unhold from each side; events, `held` flag, audio afterwards. |
| `TestInterop_Hold_VBUnholdWhileHoldPending` | An unhold accepted while the hold re-INVITE is outstanding still takes effect. |
| `TestInterop_RTCP` / `_Disabled` | RTCP reports flow both ways; none from VoiceBlender with `SIP_RTCP` off. |
| `TestInterop_SessionTimer_Survives` | A 120 s session interval is refreshed in both directions. Skipped with `-short`. |
| `TestInterop_SessionTimer_SurvivesVBHold` | VoiceBlender holds the call, with a 120 s session interval in both directions, and the call stays held past the interval: the hold re-INVITE carries the timer, so the peer keeps refreshing, and its `recvonly` refresh does not end the hold. Unhold brings media back both ways. Skipped with `-short`. |
| `TestInterop_SessionTimer_422Retry` | A 422 Session Interval Too Small is retried with the peer's Min-SE (RFC 4028 §6). |
| `TestInterop_SRTP*` | SDES-SRTP each way with audio and DTMF; kept across hold; refused when the peer forbids it. |
| `TestInterop_TLS_VBToPeer` / `_PeerToVB` | Calls over TLS in each direction, with and without SRTP, against an instance with a TLS listener (`newInteropVBTLS`). |
| `TestInterop_TLS_RemoteTargetTransport` | A TLS call answered with a `;transport=udp` Contact sends its ACK and BYE over UDP, as the Contact says. |
| `TestInterop_Transfer_*` | REFER from the peer (auto-dial, app accept, app decline, consult timeout, Refer-To URI headers, BYE on the transferred leg) and from VoiceBlender. |
| `TestInterop_Register_*` | The peer registers to VoiceBlender, is reachable at its AOR, CANCEL routes to the contact, unregister, refresh, digest challenge. |
| `TestInterop_Auth_*` | Digest challenge on INVITE in each direction. |
| `TestInterop_Trunk_*` | `sip_register` trunk to the peer as registrar, wrong password, REFER through the trunk, `ip_ip` digest/inbound by socket and CIDR, OPTIONS ping down and up, SRTP-required trunk. |
| `TestInterop_Room_*` | Three peer legs in a room hear each other but not themselves, across mixed codecs; the room recording carries every member. |
| `TestInterop_Ptime` | 30 and 40 ms packetization each way. Skipped for FreeSWITCH, which only sends the ptime the remote advertises. |

### Adding an endpoint

Endpoints live under `tests/integration/peers/<name>/`:

1. Implement `peers.Peer` and `peers.Call` (`tests/integration/peers/peer.go`).
   Correlate calls VoiceBlender places by the `X-Interop-Tag` header.
2. Declare what the endpoint can do in `Caps()`; tests skip the rest. Return
   `peers.ErrUnsupported` from a `Call` method it cannot perform.
3. Register it in an `init` function: `peers.Register("asterisk", start)`,
   start it with `peers.Run` (host network, `vb-interop` label) and clean up in
   `Close`.
4. Give it its own ports inside 6000-8191 (FreeSWITCH holds 7021-7999).
5. Blank-import the package in `tests/integration/interop_harness_test.go`
   and run with `VB_INTEROP_PEERS=freeswitch,asterisk`.

---

## AMD Accuracy Tests

The accuracy tests run the AMD analyzer directly against real audio files (no SIP transport) to measure classification accuracy at scale. They require test data to be downloaded or generated first.

### Test data setup

```bash
# Download voicemail greeting recordings (machine-expected)
make download-greetings

# Generate short human greeting WAV files via ElevenLabs TTS (human-expected)
# Requires ELEVENLABS_API_KEY — generates 46 greetings in 11 languages with 3s trailing silence
ELEVENLABS_API_KEY=sk-... make gen-human-greetings
```

Test data is stored in `tests/data/greetings/` and gitignored. Directory structure:

```
tests/data/greetings/
  frankj-dob/       # 7 MP3 voicemail greetings (expected: machine)
  gavvllaw/         # 34 MP3/WAV voicemail greetings (expected: machine)
  chetaniitbhilai/  # 7 WAV voicemail greetings (expected: machine)
  human/            # 46 WAV short human greetings in 11 languages (expected: human)
```

### Run accuracy tests

```bash
# Voicemail greetings — expected: machine (requires make download-greetings)
go test -tags integration -v -run TestAMD_Accuracy ./tests/integration/

# Human greetings — expected: human (requires make gen-human-greetings)
go test -tags integration -v -run TestAMD_FalsePositives ./tests/integration/

# Combined report — both machine and human sources
go test -tags integration -v -run TestAMD_AccuracyAll ./tests/integration/
```

Tests skip automatically if the required test data is not present.

### Accuracy test list

| Test | Description |
|------|-------------|
| `TestAMD_Accuracy` | Voicemail greetings (48 files, 3 sources) — expected `machine` |
| `TestAMD_FalsePositives` | Human greetings (46 files, 11 languages) — expected `human` |
| `TestAMD_AccuracyAll` | Combined report across all sources |

### Example output

```
=== AMD Accuracy Report ===
Total files:  94
Correct:      93
Accuracy:     98.9%

  frankj-dob           7/7 (100%)   [expected: machine]
  gavvllaw             34/34 (100%) [expected: machine]
  chetaniitbhilai      6/7 (86%)    [expected: machine]
  human                46/46 (100%) [expected: human]

Misclassified files:
  chetaniitbhilai/vm1_output.wav  got=no_speech  expected=machine (greeting=0ms silence=2500ms)
```

---

## Benchmark / Scaling Test

The scaling benchmark creates many concurrent rooms with 2 SIP legs each and measures:

- **Setup throughput** — rooms/sec and per-room latency percentiles
- **Resource usage** — goroutines and heap allocation at each stage
- **CPU usage** — process CPU consumed during the steady-state sustain phase, normalized as % of one core, % of all cores, and µs of CPU per room-second (linux/darwin only, via `getrusage`)
- **Call quality** — per-leg MOS score, RTP jitter, and packet loss aggregated from `leg.disconnected` events (min/avg/p50/p95 across all legs, both instances)
- **Audio latency** — end-to-end impulse injection through the full SIP + mixer path, located via cross-correlation against the known impulse waveform (immune to codec pre-ringing)
- **Connection health** — verifies all legs remain connected under load
- **Teardown throughput** — cleanup speed

### Run the full benchmark (default scales: 5, 10, 25, 50, 100 rooms)

```bash
go test -tags integration -v -timeout 300s -run TestConcurrentRoomsScale ./tests/integration/
```

### Custom room counts

Use the `-bench-rooms` flag or `BENCH_ROOMS` env var to specify a comma-separated list of room counts:

```bash
# Single custom scale
go test -tags integration -v -timeout 120s -run TestConcurrentRoomsScale ./tests/integration/ -bench-rooms=200

# Multiple custom scales
go test -tags integration -v -timeout 600s -run TestConcurrentRoomsScale ./tests/integration/ -bench-rooms=50,100,200,500

# Via environment variable
BENCH_ROOMS=500 go test -tags integration -v -timeout 600s -run TestConcurrentRoomsScale ./tests/integration/
```

For large room counts, increase the timeout accordingly (~1s per 10 rooms for setup + 3s sustain + latency measurement per scale).

### Run a single scale from the default set

```bash
go test -tags integration -v -timeout 120s -run 'TestConcurrentRoomsScale/rooms_25$' ./tests/integration/
```

### Opus codec variant

`TestConcurrentRoomsScaleOpus` runs the same workload but negotiates the **Opus** codec on every leg (48 kHz native, gopus encode/decode, 6× resampling to/from the 16 kHz mixer). It accepts the same `-bench-rooms` / `BENCH_ROOMS`, `-bench-latency-rooms`, and `-bench-latency-trials` flags. Compare its log output against `TestConcurrentRoomsScale` (PCMU baseline) to characterize codec-path overhead.

```bash
# Default scales with Opus
go test -tags integration -v -timeout 300s -run TestConcurrentRoomsScaleOpus ./tests/integration/

# Custom scales
go test -tags integration -v -timeout 600s -run TestConcurrentRoomsScaleOpus ./tests/integration/ -bench-rooms=50,100,200

# Side-by-side PCMU vs Opus at one scale
BENCH_ROOMS=50 go test -tags integration -v -timeout 300s -run 'TestConcurrentRoomsScale(Opus)?$' ./tests/integration/
```

### Dedicated Opus latency test

`TestOpusAudioLatency` characterizes the Opus codec round-trip with a single 2-leg room and many trials (default 100), reporting min/avg/p50/p90/p95/p99/max/stddev. Runs without the throughput stress of the scale benchmark, giving a clean distribution.

```bash
# Default 100 trials (~30s)
go test -tags integration -v -timeout 120s -run TestOpusAudioLatency ./tests/integration/

# Custom trial count
OPUS_LATENCY_TRIALS=500 go test -tags integration -v -timeout 300s -run TestOpusAudioLatency ./tests/integration/
```

### Audio latency measurement

The benchmark measures leg-to-leg audio latency by:

1. Injecting a 1kHz sine impulse into one leg via `SIPLeg.AudioWriter()` on instance B
2. Detecting it at the other leg's mixer output tap (`SetParticipantOutTap`) on instance A
3. Measuring the time delta

This covers the full path: `B.writeLoop → RTP → A.readLoop → resample → mixer → participantOutTap`.

By default, up to 10 rooms are sampled, 3 trials each, for up to 30 latency measurements per scale.

Use `-bench-latency-rooms` and `-bench-latency-trials` flags (or `BENCH_LATENCY_ROOMS` / `BENCH_LATENCY_TRIALS` env vars) to customize:

```bash
# Sample all 50 rooms, 5 trials each
go test -tags integration -v -timeout 300s -run TestConcurrentRoomsScale ./tests/integration/ -bench-rooms=50 -bench-latency-rooms=50 -bench-latency-trials=5

# Via environment variables
BENCH_LATENCY_ROOMS=20 BENCH_LATENCY_TRIALS=5 go test -tags integration -v -timeout 300s -run TestConcurrentRoomsScale ./tests/integration/
```

### Example output

```
Phase 1 — Setup: 100 rooms in 3.7s (26.9 rooms/sec)
  call+room setup latency: avg=570ms p50=615ms p95=728ms p99=751ms max=751ms (n=100)
  Goroutines: 1914
  Heap alloc: 19.0 MB (delta: 8.0 MB)
Phase 2 — Sustaining 100 rooms for 3s...
  All 200 calls still connected
Phase 3 — Measuring audio latency...
  audio leg-to-leg latency: avg=20ms p50=10ms p95=62ms p99=64ms max=64ms (n=30)
Phase 4 — Teardown: 100 rooms in 5.6ms (17782 rooms/sec)
```

---

## CI / All Tests

To run everything in one command:

```bash
go test ./internal/... && go test -tags integration -v -timeout 120s ./tests/integration/ -count=1
```

Add `-count=1` to disable test caching.

To include the scaling benchmark (adds ~40s):

```bash
go test ./internal/... && go test -tags integration -v -timeout 300s ./tests/integration/ -count=1
```

---

## Troubleshooting

**Tests hang or timeout:** Integration tests use loopback UDP for SIP, except the SIPREC ones, which dial over TCP because a SIPREC INVITE exceeds the 1300-byte limit RFC 3261 §18.1.1 puts on UDP requests. If the system firewall blocks localhost UDP (or TCP for the SIPREC tests), tests will timeout waiting for SIP responses. Increase timeout with `-timeout 120s` on slower machines.

**Port conflicts:** Each test instance picks random free UDP/TCP ports. Conflicts are unlikely but possible under heavy system load. Re-running usually resolves this.

**`no test files` for integration tests:** You forgot `-tags integration`. The test files have a `//go:build integration` constraint.

---

## Manual RTT (Real-Time Text) Interop

Automated coverage exercises VoiceBlender against itself. To verify wire-level interop with a third-party SIP UA, [Linphone](https://www.linphone.org/) is the most reliable open-source RFC 4103 implementation:

1. Start VoiceBlender with `RTT_ENABLED=true` and a webhook receiver listening for `rtt.received`.
2. In Linphone, enable Real-Time Text in account settings, then call into VoiceBlender's SIP port.
3. Answer the call via the REST API: `POST /v1/legs/{id}/answer`.
4. Type in Linphone's RTT pane — observe `rtt.received` events arriving at your webhook with the typed text and a monotonically increasing `seq`.
5. Send text from VoiceBlender:

   ```bash
   curl -X POST http://localhost:8080/v1/legs/<leg_id>/rtt \
     -H 'Content-Type: application/json' \
     -d '{"text":"hello"}'
   ```

   The text appears in Linphone's RTT pane.
6. To verify RFC 2198 redundancy, force packet loss on loopback before step 4:
   ```bash
   sudo tc qdisc add dev lo root netem loss 10%
   # ... run the test ...
   sudo tc qdisc del dev lo root netem
   ```
   Most characters should still arrive; bursts of loss show up as the U+FFFD replacement character with `loss_marker: true` on the event.
