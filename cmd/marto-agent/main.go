package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/oliver-frommel/marto/internal/ramdisk"
)

func main() {
	cmdline := ramdisk.ParseKernelCmdline("/proc/cmdline")
	defaultAPI := cmdline["ipa-api-url"]
	if defaultAPI == "" {
		defaultAPI = os.Getenv("MARTO_API_URL")
	}
	defaultInspect := cmdline["ipa-inspection-collectors"] != ""

	var (
		apiURL      = flag.String("api-url", defaultAPI, "marto control-plane URL (also read from /proc/cmdline ipa-api-url)")
		listenAddr  = flag.String("listen", ":9999", "Agent command API listen address")
		callbackURL = flag.String("callback-url", os.Getenv("MARTO_CALLBACK_URL"), "Reachable agent callback URL (auto-detected if empty)")
		inspect     = flag.Bool("inspect", defaultInspect, "Submit hardware inventory to /v1/continue_inspection on boot")
		insecureTLS = flag.Bool("insecure", true, "Skip TLS verification for control-plane & image downloads")
	)
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if *apiURL == "" {
		logger.Error("api-url is required (pass --api-url, MARTO_API_URL, or kernel cmdline ipa-api-url=...)")
		os.Exit(1)
	}
	if *callbackURL == "" {
		*callbackURL = "http://" + detectLocalIP() + *listenAddr
	}

	httpCli := &http.Client{
		Timeout: 30 * time.Minute,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: *insecureTLS}, //nolint:gosec
		},
	}

	ag := ramdisk.NewAgent(ramdisk.Config{
		APIURL:           *apiURL,
		CallbackURL:      *callbackURL,
		InspectOnStartup: *inspect,
		HTTPClient:       httpCli,
		Logger:           logger,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	httpSrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           ag.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		logger.Info("starting marto-agent command server", "listen", *listenAddr, "callback_url", *callbackURL)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("agent server exited", "err", err)
			os.Exit(1)
		}
	}()

	// Optional in-band inspection on boot
	if *inspect {
		if uuid, err := ag.Inspect(ctx); err != nil {
			logger.Warn("continue_inspection failed (will proceed to lookup)", "err", err)
		} else {
			logger.Info("submitted hardware inspection", "node_uuid", uuid)
		}
	}

	// Retry /v1/lookup until the control plane matches this host
	for {
		if err := ag.Lookup(ctx); err == nil {
			logger.Info("lookup succeeded", "node_uuid", ag.NodeUUID())
			break
		} else {
			logger.Warn("lookup failed, retrying in 5s", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}

	_ = ag.RunHeartbeatLoop(ctx)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(shutdownCtx)
}

func detectLocalIP() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			if ipNet, ok := a.(*net.IPNet); ok {
				if ip4 := ipNet.IP.To4(); ip4 != nil {
					return ip4.String()
				}
			}
		}
	}
	return "127.0.0.1"
}
