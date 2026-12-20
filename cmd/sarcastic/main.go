package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/sarcastic-metal/sarcastic/internal/agent/ipa"
	"github.com/sarcastic-metal/sarcastic/internal/api/ironic"
	"github.com/sarcastic-metal/sarcastic/internal/bmc"
	"github.com/sarcastic-metal/sarcastic/internal/bmc/mock"
	"github.com/sarcastic-metal/sarcastic/internal/bmc/redfish"
	"github.com/sarcastic-metal/sarcastic/internal/engine"
	"github.com/sarcastic-metal/sarcastic/internal/media"
	"github.com/sarcastic-metal/sarcastic/internal/store"
	"github.com/sarcastic-metal/sarcastic/internal/store/memory"
	"github.com/sarcastic-metal/sarcastic/internal/store/sqlite"
	"github.com/sarcastic-metal/sarcastic/internal/telemetry"
)

func main() {
	var (
		listenAddr       = flag.String("listen", envOrDefault("SARCASTIC_LISTEN", ":6385"), "HTTP(S) listen address")
		apiURL           = flag.String("api-url", envOrDefault("SARCASTIC_API_URL", "http://localhost:6385"), "Externally reachable sarcastic API URL for IPA callbacks")
		dbPath           = flag.String("db", envOrDefault("SARCASTIC_DB", "sarcastic.db"), "SQLite DB path (or 'memory' for ephemeral store)")
		bmcDriver        = flag.String("bmc-driver", envOrDefault("SARCASTIC_BMC_DRIVER", "redfish"), "BMC driver: 'redfish' (default, includes Dell iDRAC) or 'mock'")
		mediaDir         = flag.String("media-dir", envOrDefault("SARCASTIC_MEDIA_DIR", "./data/media"), "Directory for cached images and per-node virtual media ISOs")
		mediaBaseURL     = flag.String("media-base-url", envOrDefault("SARCASTIC_MEDIA_BASE_URL", "http://localhost:6385/media"), "Externally reachable base URL for BMC virtual media mounts")
		ipaISO           = flag.String("ipa-iso", os.Getenv("SARCASTIC_IPA_ISO"), "Default upstream IPA boot ISO URL for inspection/cleaning/deploy")
		fastTrack        = flag.Bool("fast-track", envOrDefault("SARCASTIC_FAST_TRACK", "true") == "true", "Reuse live heartbeating IPA ramdisk across inspection/cleaning/deploy")
		heartbeatTimeout = flag.Duration("heartbeat-timeout", 60*time.Second, "IPA agent heartbeat timeout")
		tlsCert          = flag.String("tls-cert", os.Getenv("SARCASTIC_TLS_CERT"), "Optional TLS certificate PEM path")
		tlsKey           = flag.String("tls-key", os.Getenv("SARCASTIC_TLS_KEY"), "Optional TLS private key PEM path")
		authUser         = flag.String("basic-auth-user", os.Getenv("SARCASTIC_BASIC_AUTH_USER"), "Optional HTTP Basic Auth username")
		authPass         = flag.String("basic-auth-pass", os.Getenv("SARCASTIC_BASIC_AUTH_PASS"), "Optional HTTP Basic Auth password")
		syncInterval     = flag.Duration("power-sync-interval", 60*time.Second, "Periodic BMC power & health sync interval (0 disables)")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var (
		st  store.Store
		err error
	)
	if *dbPath == "memory" {
		st = memory.New()
	} else {
		st, err = sqlite.Open(*dbPath)
		if err != nil {
			logger.Error("failed to open sqlite store", "db", *dbPath, "err", err)
			os.Exit(1)
		}
	}
	defer st.Close()

	var drv bmc.Driver
	switch *bmcDriver {
	case "redfish":
		drv = redfish.New()
	case "mock":
		drv = mock.New()
	default:
		logger.Error("unknown bmc driver", "driver", *bmcDriver)
		os.Exit(1)
	}

	mediaMgr, err := media.NewManager(media.Config{
		RootDir: *mediaDir,
		BaseURL: *mediaBaseURL,
	})
	if err != nil {
		logger.Error("failed to initialize media manager", "dir", *mediaDir, "err", err)
		os.Exit(1)
	}

	metrics := telemetry.NewMetrics()
	eng := engine.New(st, drv, metrics, logger)
	eng.SetMediaService(mediaMgr)
	eng.SetAgentClient(ipa.NewClient(), engine.AgentConfig{
		APIURL:           *apiURL,
		DefaultIPAISO:    *ipaISO,
		FastTrack:        *fastTrack,
		HeartbeatTimeout: *heartbeatTimeout,
	})

	apiServer := ironic.NewServer(st, eng, ironic.Config{
		BasicAuthUser: *authUser,
		BasicAuthPass: *authPass,
		MediaHandler:  mediaMgr.Handler(),
		Metrics:       metrics,
		Logger:        logger,
	})

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           apiServer,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := eng.RecoverOnStartup(ctx); err != nil {
		logger.Error("startup crash recovery failed", "err", err)
	}
	eng.StartPowerSync(ctx, *syncInterval)

	go func() {
		logger.Info("starting sarcastic Ironic-compatible API server",
			"listen", *listenAddr,
			"db", *dbPath,
			"bmc_driver", *bmcDriver,
			"media_base_url", *mediaBaseURL,
			"fast_track", *fastTrack,
			"tls", *tlsCert != "",
		)
		var serveErr error
		if *tlsCert != "" && *tlsKey != "" {
			serveErr = httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
		} else {
			serveErr = httpSrv.ListenAndServe()
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			logger.Error("server exited unexpectedly", "err", serveErr)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down sarcastic")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown failed", "err", err)
	}
	eng.Wait()
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
