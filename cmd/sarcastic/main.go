package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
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
	"github.com/sarcastic-metal/sarcastic/internal/store/postgres"
	"github.com/sarcastic-metal/sarcastic/internal/store/sqlite"
	"github.com/sarcastic-metal/sarcastic/internal/telemetry"
	"github.com/sarcastic-metal/sarcastic/internal/workflow"
)

func main() {
	var (
		listenAddr       = flag.String("listen", envOrDefault("SARCASTIC_LISTEN", ":6385"), "HTTP(S) listen address")
		apiURL           = flag.String("api-url", envOrDefault("SARCASTIC_API_URL", "http://localhost:6385"), "Externally reachable sarcastic API URL for IPA callbacks")
		dbDSN            = flag.String("db", envOrDefault("SARCASTIC_DB", "sarcastic.db"), "Database DSN: 'sqlite:///path' / file path, 'postgres://...', or 'memory'")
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
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := openStore(ctx, *dbDSN)
	if err != nil {
		logger.Error("failed to initialize database store", "db", *dbDSN, "err", err)
		os.Exit(1)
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

	// When backed by SQLite or PostgreSQL, attach River durable workflows automatically!
	var riverDisp *workflow.RiverDispatcher
	if sqlStore, ok := st.(store.SQLBacked); ok {
		riverDisp, err = workflow.NewRiverDispatcher(sqlStore, eng, workflow.RiverConfig{
			PowerSyncInterval: *syncInterval,
			Logger:            logger,
		})
		if err != nil {
			logger.Error("failed to initialize River workflow engine", "dialect", sqlStore.Dialect(), "err", err)
			os.Exit(1)
		}
		if err := riverDisp.Start(ctx); err != nil {
			logger.Error("failed to start River workflow engine", "dialect", sqlStore.Dialect(), "err", err)
			os.Exit(1)
		}
		eng.SetDispatcher(riverDisp)
		logger.Info("durable River workflow engine started", "dialect", sqlStore.Dialect())
	} else {
		eng.StartPowerSync(ctx, *syncInterval)
	}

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

	go func() {
		logger.Info("starting sarcastic Ironic-compatible API server",
			"listen", *listenAddr,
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
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful HTTP shutdown failed", "err", err)
	}
	if riverDisp != nil {
		if err := riverDisp.Stop(shutdownCtx); err != nil {
			logger.Error("graceful River shutdown failed", "err", err)
		}
	}
	eng.Wait()
}

func openStore(ctx context.Context, dsn string) (store.Store, error) {
	switch {
	case dsn == "memory":
		return memory.New(), nil
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		return postgres.Open(ctx, dsn)
	default:
		path := strings.TrimPrefix(dsn, "sqlite://")
		return sqlite.Open(path)
	}
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
