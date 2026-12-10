package main

import (
	"context"
	"crypto/tls"
	"errors"
	"github.com/VoiceBlender/voiceblender/internal/audiofilter/denoise"
	"github.com/VoiceBlender/voiceblender/internal/audiofilter/denoisegtcrn"
	"github.com/VoiceBlender/voiceblender/internal/audiofilter/voxlock"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/VoiceBlender/voiceblender/internal/api"
	"github.com/VoiceBlender/voiceblender/internal/config"
	"github.com/VoiceBlender/voiceblender/internal/events"
	"github.com/VoiceBlender/voiceblender/internal/leg"
	"github.com/VoiceBlender/voiceblender/internal/lifecycle"
	"github.com/VoiceBlender/voiceblender/internal/metrics"
	"github.com/VoiceBlender/voiceblender/internal/moqmedia"
	"github.com/VoiceBlender/voiceblender/internal/room"
	sipmod "github.com/VoiceBlender/voiceblender/internal/sip"
	"github.com/VoiceBlender/voiceblender/internal/storage"
	"github.com/VoiceBlender/voiceblender/internal/tts"
	"github.com/quic-go/quic-go/http3"
	"github.com/quic-go/webtransport-go"
	"golang.org/x/sync/errgroup"
)

var version = "dev"

func main() {
	cfg := config.Load()

	// Logger
	level := slog.LevelInfo
	switch cfg.LogLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	// Root context, cancelled once the ordered shutdown has finished.
	ctx, stopRoot := context.WithCancel(context.Background())
	defer stopRoot()

	// Event bus + webhooks
	bus := events.NewBus(cfg.InstanceID)
	_ = bus.Subscribe(func(e events.Event) { events.LogEvent(log, e) })
	webhookReg := events.NewWebhookRegistry(bus, log, cfg.WebhookURL, cfg.WebhookSecret)
	defer webhookReg.Stop()

	log.Info("starting voiceblender", "version", version)
	log.Info("config loaded", "default_sample_rate", cfg.DefaultSampleRate)

	// Resolve "auto" WebRTC external IPs via STUN. An empty value stays
	// empty (no NAT1To1 rewrite); the literal "auto" triggers discovery
	// against the configured ICE_SERVERS. Discovery failure is non-fatal.
	if len(cfg.WebRTCExternalIPs) == 1 && strings.EqualFold(cfg.WebRTCExternalIPs[0], "auto") {
		ips := leg.DiscoverPublicIPs(cfg.ICEServers, log)
		cfg.WebRTCExternalIPs = ips
		if len(ips) == 0 {
			log.Warn("webrtc external IP discovery returned no addresses; advertising host candidates only")
		}
	}

	// Leg and room managers
	legMgr := leg.NewManager()
	roomMgr := room.NewManager(legMgr, bus, log)
	roomMgr.SetComfortNoiseEnabled(cfg.ComfortNoiseEnabled)

	// A kernel that will not start must not stop the server or refuse calls:
	// legs simply run without the filters that depend on it, and the leg view
	// reports the chain that actually runs.
	if err := denoise.Install(); err != nil {
		log.Error("audio denoise unavailable; legs requesting it will run unfiltered", "error", err)
	} else {
		log.Info("audio denoise ready")
	}
	if err := denoisegtcrn.Install(); err != nil {
		log.Error("audio denoise_gtcrn unavailable; legs requesting it will run unfiltered", "error", err)
	} else {
		log.Info("audio denoise_gtcrn ready")
	}
	if cfg.VoxlockModel == "" {
		log.Info("audio voxlock off: VOXLOCK_MODEL is not set")
	} else if err := voxlock.Install(voxlock.Config{
		Model:       cfg.VoxlockModel,
		Int8:        cfg.VoxlockInt8,
		FrameMs:     cfg.VoxlockFrameMs,
		GPU:         cfg.VoxlockGPU,
		GPUDevice:   cfg.VoxlockGPUDevice,
		GPUMaxCalls: cfg.VoxlockGPUMaxCalls,
		PlayoutMs:   cfg.VoxlockPlayoutMs,
	}); err != nil {
		log.Error("audio voxlock unavailable; legs requesting it will run unfiltered", "error", err)
	} else {
		log.Info("audio voxlock ready", "backend", voxlock.Backend())
	}

	log.Info("mixer audio",
		"comfort_noise", cfg.ComfortNoiseEnabled,
		"ws_jitter_buffer_ms", cfg.WSJitterBufferMs,
	)

	// Parse SIP port
	sipPort, err := strconv.Atoi(cfg.SIPPort)
	if err != nil {
		log.Error("invalid SIP_PORT", "error", err)
		os.Exit(1)
	}

	// Parse optional SIP TLS port
	var sipTLSPort int
	if cfg.SIPTLSPort != "" {
		sipTLSPort, err = strconv.Atoi(cfg.SIPTLSPort)
		if err != nil {
			log.Error("invalid SIP_TLS_PORT", "error", err)
			os.Exit(1)
		}
	}

	// Fail fast on a malformed default outbound proxy rather than silently
	// dropping it on every call.
	if cfg.SIPOutboundProxy != "" {
		if _, perr := sipmod.ParseProxyURI(cfg.SIPOutboundProxy); perr != nil {
			log.Error("invalid SIP_OUTBOUND_PROXY", "error", perr)
			os.Exit(1)
		}
		log.Info("default SIP outbound proxy configured", "proxy", cfg.SIPOutboundProxy)
	}

	// RTP port allocator (nil when range not configured)
	portAlloc, err := sipmod.NewPortAllocator(cfg.RTPPortMin, cfg.RTPPortMax)
	if err != nil {
		log.Error("invalid RTP port range", "error", err)
		os.Exit(1)
	}
	if portAlloc != nil {
		log.Info("RTP port range configured", "min", cfg.RTPPortMin, "max", cfg.RTPPortMax)
	}

	// AOR registrar (in-memory).
	registrar := sipmod.NewRegistrar(bus, log, sipmod.RegistrarConfig{
		DefaultExpiresSeconds: cfg.SIPRegistrationDefaultExpiresSeconds,
		MaxExpiresSeconds:     cfg.SIPRegistrationMaxExpiresSeconds,
		SweepInterval:         time.Duration(cfg.SIPRegistrationSweepIntervalMs) * time.Millisecond,
		AllowMultipleContacts: cfg.SIPRegistrationAllowMultipleContacts,
	})
	registrar.Start(ctx)

	sipLocalNets, err := sipmod.ParseLocalNets(cfg.SIPLocalNets)
	if err != nil {
		log.Error("invalid SIP_LOCAL_NETS", "error", err)
		os.Exit(1)
	}
	sipAllowedSources, err := sipmod.ParseAllowedSources(cfg.SIPAllowedIPs)
	if err != nil {
		log.Error("invalid SIP_ALLOWED_IPS", "error", err)
		os.Exit(1)
	}
	if len(sipAllowedSources) > 0 {
		log.Info("SIP source allowlist enabled", "prefixes", len(sipAllowedSources))
	}

	srtpMode, err := sipmod.ParseSRTPMode(cfg.SIPSRTP)
	if err != nil {
		log.Error("invalid SIP_SRTP", "error", err)
		os.Exit(1)
	}

	var rtcpInterval time.Duration
	if cfg.SIPRTCP {
		rtcpInterval = sipmod.DefaultRTCPInterval
	}

	// SIP engine (replaces diago)
	engine, err := sipmod.NewEngine(sipmod.EngineConfig{
		BindIP:         cfg.SIPBindIP,
		BindIPV6:       cfg.SIPBindIPV6,
		ListenIP:       cfg.SIPListenIP,
		ListenIPV6:     cfg.SIPListenIPV6,
		ExternalIP:     cfg.SIPExternalIP,
		LocalNets:      sipLocalNets,
		AllowedSources: sipAllowedSources,
		PublicHost:     cfg.SIPDomain,
		BindPort:       sipPort,
		TLSBindPort:    sipTLSPort,
		TLSCertPath:    cfg.SIPTLSCert,
		TLSKeyPath:     cfg.SIPTLSKey,
		ClientTLS: sipmod.ClientTLSConfig{
			CAFile:             cfg.SIPTLSCAFile,
			InsecureSkipVerify: cfg.SIPTLSInsecure,
		},
		SIPDebug:          cfg.SIPDebug,
		SIPHost:           cfg.SIPHost,
		UseSourceSocket:   cfg.SIPUseSourceSocket,
		TCPEnabled:        cfg.SIPTCPEnabled,
		Codecs:            cfg.Codecs,
		AMRWBMode:         cfg.AMRWBMode,
		StrictMLineAnswer: cfg.SIPSDPStrictMLineAnswer,
		SRTPMode:          srtpMode,
		RTCPInterval:      rtcpInterval,
		AMRWBOctetAligned: cfg.AMRWBOctetAligned,
		AMRNBMode:         cfg.AMRNBMode,
		AMRNBOctetAligned: cfg.AMRNBOctetAligned,
		OpusBitrate:       cfg.SIPOpusBitrate,
		Log:               log,
		PortAllocator:     portAlloc,
		Registrar:         registrar,
		NonceTTL:          time.Duration(cfg.SIPInboundAuthNonceTTLSeconds) * time.Second,
	})
	if err != nil {
		log.Error("failed to create SIP engine", "error", err)
		os.Exit(1)
	}

	// TTS provider (always created; per-request API key can override env var)
	ttsProvider := tts.NewElevenLabs(cfg.ElevenLabsAPIKey, cfg.ElevenLabs, log)
	if cfg.ElevenLabsAPIKey != "" {
		log.Info("ElevenLabs TTS enabled (default API key set)")
	} else {
		log.Info("ElevenLabs TTS enabled (no default API key; per-request key required)")
	}

	// TTS cache (optional)
	var ttsCache *tts.Cache
	if cfg.TTSCacheEnabled {
		c, err := tts.NewCache(cfg.TTSCacheDir, cfg.TTSCacheIncludeAPIKey, log)
		if err != nil {
			log.Error("failed to create TTS cache", "error", err)
			os.Exit(1)
		}
		ttsCache = c
		log.Info("TTS cache enabled", "dir", cfg.TTSCacheDir)
	}

	// Object-store backends (optional). S3 and GCS are independent; either or
	// both may be configured. Recordings pick one per request via
	// `storage=s3` / `storage=gcs`.
	var s3Backend storage.Backend
	if cfg.S3Bucket != "" {
		b, err := storage.NewS3Backend(ctx, storage.S3Config{
			Bucket:        cfg.S3Bucket,
			Region:        cfg.S3Region,
			Endpoint:      cfg.S3Endpoint,
			Prefix:        cfg.S3Prefix,
			AllowInsecure: cfg.S3AllowInsecureEndpoint,
		})
		if err != nil {
			log.Error("failed to create S3 backend", "error", err)
			os.Exit(1)
		}
		if cfg.S3PreflightTimeout > 0 {
			pctx, cancel := context.WithTimeout(ctx, cfg.S3PreflightTimeout)
			err := b.Preflight(pctx)
			cancel()
			switch {
			case errors.Is(err, storage.ErrPreflightInconclusive):
				// Uploads may still work, and a recording server must not be
				// held hostage by a store that is merely unreachable right now.
				log.Warn("could not verify S3 bucket; continuing", "bucket", cfg.S3Bucket, "error", err)
			case err != nil:
				log.Error("S3 bucket unusable", "error", err)
				os.Exit(1)
			}
		}
		log.Info("S3 storage enabled", "bucket", cfg.S3Bucket, "region", cfg.S3Region)
		s3Backend = b
	}
	var gcsBackend storage.Backend
	if cfg.GCSBucket != "" {
		// Detached from the signal context so a shutdown does not break the
		// credential refresh under the uploads that drain with it.
		b, err := storage.NewGCSBackend(context.WithoutCancel(ctx), storage.GCSConfig{
			Bucket: cfg.GCSBucket,
			Prefix: cfg.GCSObjectNamePrefix,
		})
		if err != nil {
			log.Error("failed to create GCS backend", "error", err)
			os.Exit(1)
		}
		log.Info("GCS storage enabled", "bucket", cfg.GCSBucket, "prefix", cfg.GCSObjectNamePrefix)
		gcsBackend = b
		defer b.Close()
	}

	// Prometheus metrics collector
	metricsCollector := metrics.New(bus)
	metricsCollector.SetDenoiseStatsSource(denoise.Stats)
	metricsCollector.SetDenoiseGTCRNStatsSource(denoisegtcrn.Stats)
	metricsCollector.SetVoxlockStatsSource(func() metrics.VoxlockStats {
		s := voxlock.CurrentStats()
		return metrics.VoxlockStats{Streams: s.Streams, Instances: s.Instances, GPUStreams: s.GPUStreams, GPUPasses: s.GPUPasses, GPUFailed: s.GPUFailed}
	})
	webhookReg.SetMetricsObserver(metricsCollector)

	// HTTP API server
	allowedIPs, err := api.ParseAllowedIPs(cfg.AllowedIPs)
	if err != nil {
		log.Error("invalid ALLOWED_IPS", "error", err)
		os.Exit(1)
	}
	if len(allowedIPs) > 0 {
		log.Info("HTTP IP allowlist enabled", "prefixes", len(allowedIPs), "trust_proxy_headers", cfg.TrustProxyHeaders)
	}
	apiSrv := api.NewServer(legMgr, roomMgr, engine, bus, webhookReg, ttsProvider, ttsCache, s3Backend, metricsCollector, cfg, allowedIPs, log)
	apiSrv.GCS = gcsBackend
	apiSrv.Version = version
	httpSrv := &http.Server{
		Addr:    cfg.HTTPAddr,
		Handler: apiSrv,
	}

	// Optional MoQ-over-WebTransport listener. Reuses chi (apiSrv.Router)
	// as the HTTP/3 handler so /v1/legs/moq routes the same way the rest
	// of the API does; the CONNECT method gates the route to extended-
	// CONNECT requests only.
	var moqSrv *webtransport.Server
	if cfg.MoQEnabled {
		if cfg.MoQTLSCertFile == "" || cfg.MoQTLSKeyFile == "" {
			log.Error("MOQ_ENABLED=true requires MOQ_TLS_CERT_FILE and MOQ_TLS_KEY_FILE")
			os.Exit(1)
		}
		cert, err := tls.LoadX509KeyPair(cfg.MoQTLSCertFile, cfg.MoQTLSKeyFile)
		if err != nil {
			log.Error("load MoQ TLS cert/key", "error", err)
			os.Exit(1)
		}
		moqSrv = &webtransport.Server{
			H3: &http3.Server{
				Addr:    cfg.MoQListenAddr,
				Handler: apiSrv.Router,
				TLSConfig: &tls.Config{
					Certificates: []tls.Certificate{cert},
					NextProtos:   []string{"h3"},
				},
			},
			// PoC: accept any Origin. Browser demos served from a different
			// host/port than the MoQ endpoint would otherwise fail the
			// same-origin check. Tighten before any production use.
			ApplicationProtocols: []string{moqmedia.ALPN},
			CheckOrigin:          func(*http.Request) bool { return true },
		}
		apiSrv.MoQWebTransport = moqSrv
	}

	// Register inbound call handler
	engine.OnInvite(apiSrv.HandleInboundCall)

	// Register inbound REGISTER decision handler (challenge / accept / reject).
	engine.OnRegisterAttempt(apiSrv.HandleRegisterAttempt)

	// Register re-INVITE handler for hold/unhold detection
	engine.OnReInvite(apiSrv.HandleReInvite)

	// Register UPDATE handler for session-timer refresh and in-dialog media renegotiation (RFC 3311, RFC 4028).
	engine.OnUpdate(apiSrv.HandleUpdate)

	// Register REFER + NOTIFY handlers for SIP transfer (RFC 3515).
	engine.OnRefer(apiSrv.HandleIncomingRefer)
	engine.OnNotify(apiSrv.HandleReferNotify)

	// Bound before the SIP listeners so the instance only turns ready once
	// both are serving.
	httpLn, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		log.Error("listen HTTP", "addr", cfg.HTTPAddr, "error", err)
		os.Exit(1)
	}

	// The SIP listeners get their own context: BYEs and the final
	// unregisters go out on them, so they close last.
	sipCtx, stopSIP := context.WithCancel(context.Background())
	defer stopSIP()

	var shutdownOnce sync.Once
	shutdownCh := make(chan struct{})
	requestShutdown := func() { shutdownOnce.Do(func() { close(shutdownCh) }) }

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, append(stopSignals, drainSignals...)...)
	go func() {
		stopping := false
		for sig := range sigCh {
			if isDrainSignal(sig) {
				st, err := apiSrv.Lifecycle.StartDrain(lifecycle.DrainOptions{Source: lifecycle.SourceSignal, ExitWhenDrained: true})
				if err != nil {
					log.Warn("drain signal ignored", "signal", sig.String(), "error", err)
					continue
				}
				log.Info("drain started by signal; exiting once drained", "signal", sig.String(), "legs", st.Legs)
				continue
			}
			if stopping {
				log.Warn("second stop signal, exiting now", "signal", sig.String())
				os.Exit(1)
			}
			stopping = true
			log.Info("stop signal received", "signal", sig.String())
			requestShutdown()
		}
	}()
	go func() {
		<-apiSrv.Lifecycle.ShutdownRequested()
		log.Info("drain finished or timed out; shutting down")
		requestShutdown()
	}()

	// Run SIP and HTTP servers
	g, gCtx := errgroup.WithContext(ctx)

	log.Info("instance", "id", cfg.InstanceID)

	// SIP server
	g.Go(func() error {
		args := []any{"bind", cfg.SIPBindIP, "port", sipPort}
		if cfg.SIPBindIPV6 != "" {
			args = append(args, "bind_v6", cfg.SIPBindIPV6)
		}
		if sipTLSPort > 0 {
			args = append(args, "tls_port", sipTLSPort)
		}
		log.Info("starting SIP server", args...)
		return engine.Serve(sipCtx)
	})

	// HTTP server
	g.Go(func() error {
		log.Info("starting HTTP server", "addr", cfg.HTTPAddr)
		if err := httpSrv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})

	// MoQ-over-WebTransport server (HTTP/3 over UDP). Listens on
	// MoQ_LISTEN_ADDR (UDP) with the same chi router as the TCP HTTP
	// server above.
	if moqSrv != nil {
		g.Go(func() error {
			log.Info("starting MoQ (WebTransport/H3) server", "addr", cfg.MoQListenAddr)
			err := moqSrv.ListenAndServe()
			// Close() surfaces as context.Canceled rather than http.ErrServerClosed.
			if err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, context.Canceled) {
				return err
			}
			return nil
		})
	}

	// Ordered shutdown: on a stop signal, at the end of an exit drain, or when
	// a server fails.
	g.Go(func() error {
		select {
		case <-shutdownCh:
		case <-gCtx.Done():
		}
		timeout := time.Duration(cfg.ShutdownTimeoutSeconds) * time.Second
		log.Info("shutting down", "timeout", timeout.String(), "legs", legMgr.Count())
		shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		if err := apiSrv.Shutdown(shutdownCtx); err != nil {
			log.Warn("ordered shutdown incomplete", "error", err)
		}
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			_ = httpSrv.Close()
		}
		if moqSrv != nil {
			_ = moqSrv.Close()
		}
		stopSIP()
		webhookReg.Stop()
		stopRoot()
		return nil
	})

	if err := g.Wait(); err != nil && err != http.ErrServerClosed {
		log.Error("server error", "error", err)
		os.Exit(1)
	}

	log.Info("shutdown complete")
}
