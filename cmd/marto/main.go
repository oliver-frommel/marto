package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/oliver-frommel/marto/internal/agent/ipa"
	"github.com/oliver-frommel/marto/internal/api/ironic"
	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/bmc/mock"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/engine"
	"github.com/oliver-frommel/marto/internal/media"
	"github.com/oliver-frommel/marto/internal/migrate"
	"github.com/oliver-frommel/marto/internal/store"
	"github.com/oliver-frommel/marto/internal/store/memory"
	"github.com/oliver-frommel/marto/internal/store/postgres"
	"github.com/oliver-frommel/marto/internal/store/sqlite"
	"github.com/oliver-frommel/marto/internal/telemetry"
	"github.com/oliver-frommel/marto/internal/workflow"
)

// Set via -ldflags "-X main.version=... -X main.commit=..." at build time.
var (
	version = "dev"
	commit  = "unknown"
)

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "--version", "-v":
			fmt.Printf("marto %s (commit %s)\n", version, commit)
			return
		case "migrate-from-ironic":
			runMigrateFromIronic(os.Args[2:])
			return
		case "db-migrate":
			runDBMigrate(os.Args[2:])
			return
		}
	}
	runServer()
}

func runServer() {
	var (
		showVersion          = flag.Bool("version", false, "Print version and exit")
		logLevelStr          = flag.String("log-level", envOrDefault("MARTO_LOG_LEVEL", "info"), "Log level: debug, info, warn, error")
		listenAddr           = flag.String("listen", envOrDefault("MARTO_LISTEN", ":6385"), "HTTP(S) listen address")
		apiURL               = flag.String("api-url", envOrDefault("MARTO_API_URL", "http://localhost:6385"), "Externally reachable marto API URL for IPA callbacks")
		dbDSN                = flag.String("db", envOrDefault("MARTO_DB", "marto.db"), "Database DSN: 'sqlite:///path' / file path, 'postgres://...', or 'memory'")
		bmcDriver            = flag.String("bmc-driver", envOrDefault("MARTO_BMC_DRIVER", "redfish"), "BMC driver: 'redfish' (default, includes Dell iDRAC) or 'mock'")
		mediaDir             = flag.String("media-dir", envOrDefault("MARTO_MEDIA_DIR", "./data/media"), "Directory for cached large OS/IPA images")
		mediaBaseURL         = flag.String("media-base-url", envOrDefault("MARTO_MEDIA_BASE_URL", "http://localhost:6385/media"), "Externally reachable base URL for BMC virtual media mounts")
		mediaCacheMaxBytes   = flag.Int64("media-cache-max-bytes", envOrDefaultInt64("MARTO_MEDIA_CACHE_MAX_BYTES", 10<<30), "Maximum cached OS/ISO image disk budget in bytes (0 = unlimited)")
		ipaISO               = flag.String("ipa-iso", os.Getenv("MARTO_IPA_ISO"), "Default upstream IPA boot ISO URL for inspection/cleaning/deploy")
		fastTrack            = flag.Bool("fast-track", envOrDefault("MARTO_FAST_TRACK", "true") == "true", "Reuse live heartbeating IPA ramdisk across inspection/cleaning/deploy")
		heartbeatTimeout     = flag.Duration("heartbeat-timeout", 60*time.Second, "IPA agent heartbeat timeout")
		maxConcurrentDeploys = flag.Int("max-concurrent-deploys", 50, "Max concurrent OS/ISO deployments per replica (0 = unlimited)")
		tlsCert              = flag.String("tls-cert", os.Getenv("MARTO_TLS_CERT"), "Optional TLS certificate PEM path")
		tlsKey               = flag.String("tls-key", os.Getenv("MARTO_TLS_KEY"), "Optional TLS private key PEM path")
		authUser             = flag.String("basic-auth-user", os.Getenv("MARTO_BASIC_AUTH_USER"), "Optional HTTP Basic Auth username")
		authPass             = flag.String("basic-auth-pass", os.Getenv("MARTO_BASIC_AUTH_PASS"), "Optional HTTP Basic Auth password")
		syncInterval         = flag.Duration("power-sync-interval", 60*time.Second, "Periodic BMC power & health sync interval (0 disables)")
	)
	flag.Parse()
	if *showVersion {
		fmt.Printf("marto %s (commit %s)\n", version, commit)
		return
	}

	logLevel := parseLogLevel(*logLevelStr)
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))
	riverLevel := slog.LevelWarn
	if logLevel > riverLevel {
		riverLevel = logLevel
	}
	riverLogger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: riverLevel}))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	st, err := openStore(ctx, *dbDSN)
	if err != nil {
		logger.Error("failed to initialize database store", "db", *dbDSN, "err", err)
		os.Exit(1)
	}
	defer st.Close()

	var (
		drv      bmc.Driver
		rfDriver *redfish.Driver
	)
	switch *bmcDriver {
	case "redfish":
		rfDriver = redfish.New()
		drv = rfDriver
	case "mock":
		drv = mock.New()
	default:
		logger.Error("unknown bmc driver", "driver", *bmcDriver)
		os.Exit(1)
	}

	var blobStore store.MediaBlobStore
	if bs, ok := st.(store.MediaBlobStore); ok {
		blobStore = bs
	}
	mediaMgr, err := media.NewManager(media.Config{
		RootDir:       *mediaDir,
		BaseURL:       *mediaBaseURL,
		BlobStore:     blobStore,
		MaxCacheBytes: *mediaCacheMaxBytes,
	})
	if err != nil {
		logger.Error("failed to initialize media manager", "dir", *mediaDir, "err", err)
		os.Exit(1)
	}

	metrics := telemetry.NewMetrics()
	eng := engine.New(st, drv, metrics, logger)
	eng.SetMediaService(mediaMgr)
	eng.SetMaxConcurrentDeploys(*maxConcurrentDeploys)
	eng.SetAgentClient(ipa.NewClient(), engine.AgentConfig{
		APIURL:           *apiURL,
		DefaultIPAISO:    *ipaISO,
		FastTrack:        *fastTrack,
		HeartbeatTimeout: *heartbeatTimeout,
	})

	var riverDisp *workflow.RiverDispatcher
	var sqlStore store.SQLBacked
	if s, ok := st.(store.SQLBacked); ok {
		sqlStore = s
		riverDisp, err = workflow.NewRiverDispatcher(sqlStore, eng, workflow.RiverConfig{
			PowerSyncInterval: *syncInterval,
			Logger:            riverLogger,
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
		if err := eng.ClearStaleInFlight(ctx); err != nil {
			logger.Warn("startup stale in-flight cleanup failed", "err", err)
		}
		logger.Info("durable River workflow engine started", "dialect", sqlStore.Dialect())
	} else {
		if err := eng.RecoverOnStartup(ctx); err != nil {
			logger.Warn("startup node recovery failed", "err", err)
		}
		eng.StartPowerSync(ctx, *syncInterval)
	}

	var draining atomic.Bool
	readinessCheck := func(reqCtx context.Context) error {
		if draining.Load() {
			return errors.New("server is shutting down")
		}
		if sqlStore != nil {
			pingCtx, cancel := context.WithTimeout(reqCtx, 2*time.Second)
			defer cancel()
			if err := sqlStore.DB().PingContext(pingCtx); err != nil {
				return fmt.Errorf("database ping failed: %w", err)
			}
		}
		return nil
	}

	apiServer := ironic.NewServer(st, eng, ironic.Config{
		BasicAuthUser:  *authUser,
		BasicAuthPass:  *authPass,
		MediaHandler:   mediaMgr.Handler(),
		ReadinessCheck: readinessCheck,
		Metrics:        metrics,
		Logger:         logger,
	})

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           apiServer,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		logger.Info("starting marto Ironic-compatible API server",
			"version", version,
			"commit", commit,
			"listen", *listenAddr,
			"bmc_driver", *bmcDriver,
			"media_base_url", *mediaBaseURL,
			"max_concurrent_deploys", *maxConcurrentDeploys,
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
	draining.Store(true)
	logger.Info("shutting down marto")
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
	if rfDriver != nil {
		if err := rfDriver.Close(shutdownCtx); err != nil {
			logger.Error("redfish session cleanup failed", "err", err)
		}
	}
}

func runMigrateFromIronic(args []string) {
	fs := flag.NewFlagSet("migrate-from-ironic", flag.ExitOnError)
	ironicURL := fs.String("ironic-url", "", "Source OpenStack Ironic API URL (e.g. https://ironic:6385)")
	ironicUser := fs.String("ironic-user", "", "Optional Basic Auth username for source Ironic")
	ironicPass := fs.String("ironic-pass", "", "Optional Basic Auth password for source Ironic")
	microversion := fs.String("ironic-microversion", "1.89", "Ironic API microversion")
	insecure := fs.Bool("insecure", false, "Skip TLS verification when connecting to source Ironic")
	dryRun := fs.Bool("dry-run", false, "Read from source Ironic without writing to destination DB")
	dbDSN := fs.String("db", envOrDefault("MARTO_DB", "marto.db"), "Destination marto DB DSN (sqlite://... or postgres://...)")
	_ = fs.Parse(args)

	ctx := context.Background()
	dst, err := openStore(ctx, *dbDSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open destination db: %v\n", err)
		os.Exit(1)
	}
	defer dst.Close()

	report, err := migrate.ImportFromIronic(ctx, migrate.IronicImportConfig{
		Endpoint:     *ironicURL,
		Username:     *ironicUser,
		Password:     *ironicPass,
		Microversion: *microversion,
		Insecure:     *insecure,
		DryRun:       *dryRun,
	}, dst)
	if err != nil {
		fmt.Fprintf(os.Stderr, "migrate-from-ironic failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Import complete (dry_run=%v): nodes_imported=%d nodes_updated=%d ports=%d inventories=%d bios=%d firmware=%d warnings=%d\n",
		*dryRun, report.NodesImported, report.NodesUpdated, report.PortsImported, report.Inventories, report.BIOSSets, report.FirmwareSets, len(report.SkippedWarnings))
}

func runDBMigrate(args []string) {
	fs := flag.NewFlagSet("db-migrate", flag.ExitOnError)
	fromDSN := fs.String("from", "", "Source marto DB DSN (e.g. sqlite:///data/marto.db)")
	toDSN := fs.String("to", "", "Destination marto DB DSN (e.g. postgres://...)")
	_ = fs.Parse(args)

	if *fromDSN == "" || *toDSN == "" {
		fmt.Fprintln(os.Stderr, "both --from and --to DSNs are required")
		os.Exit(1)
	}
	ctx := context.Background()
	src, err := openStore(ctx, *fromDSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open source db: %v\n", err)
		os.Exit(1)
	}
	defer src.Close()

	dst, err := openStore(ctx, *toDSN)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open destination db: %v\n", err)
		os.Exit(1)
	}
	defer dst.Close()

	report, err := migrate.CopyStore(ctx, src, dst)
	if err != nil {
		fmt.Fprintf(os.Stderr, "db-migrate failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("DB migration complete: nodes_imported=%d nodes_updated=%d ports=%d inventories=%d bios=%d firmware=%d\n",
		report.NodesImported, report.NodesUpdated, report.PortsImported, report.Inventories, report.BIOSSets, report.FirmwareSets)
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

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envOrDefaultInt64(key string, fallback int64) int64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return fallback
}
