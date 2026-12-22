package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/oliver-frommel/marto/internal/ramdisk"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cmdline := ramdisk.ParseKernelCmdline("/proc/cmdline")

	var (
		configPath  = flag.String("config", "/run/marto/config.json", "Optional per-node JSON config mounted from marto-agent.iso")
		apiURL      = flag.String("api-url", "", "marto control-plane URL (overrides kernel cmdline / config.json)")
		nodeUUID    = flag.String("node-uuid", "", "Optional node UUID hint (overrides kernel cmdline / config.json)")
		listenAddr  = flag.String("listen", ":9999", "Agent command API listen address")
		callbackURL = flag.String("callback-url", os.Getenv("MARTO_CALLBACK_URL"), "Reachable agent callback URL (auto-detected if empty)")
		inspect     = flag.Bool("inspect", false, "Submit hardware inventory to /v1/continue_inspection on boot")
		insecureTLS = flag.Bool("insecure", true, "Skip TLS verification for control-plane & image downloads when no CA is configured")
	)
	flag.Parse()

	bootCfg, err := ramdisk.LoadBootConfig(*configPath)
	if err != nil {
		logger.Warn("failed to read boot config file", "path", *configPath, "err", err)
	}

	// Merge kernel cmdline, boot config.json, env vars, and CLI flags.
	resolvedAPI := *apiURL
	if resolvedAPI == "" {
		resolvedAPI = cmdline["ipa-api-url"]
	}
	if resolvedAPI == "" && bootCfg != nil {
		resolvedAPI = bootCfg.APIURL
	}
	if resolvedAPI == "" {
		resolvedAPI = os.Getenv("MARTO_API_URL")
	}

	resolvedNodeUUID := *nodeUUID
	if resolvedNodeUUID == "" {
		resolvedNodeUUID = cmdline["marto-node-uuid"]
	}
	if resolvedNodeUUID == "" && bootCfg != nil {
		resolvedNodeUUID = bootCfg.NodeUUID
	}

	shouldInspect := *inspect || cmdline["ipa-inspection-collectors"] != ""
	if !shouldInspect && bootCfg != nil {
		for _, arg := range bootCfg.KernelArgs {
			if strings.HasPrefix(arg, "ipa-inspection-collectors=") {
				shouldInspect = true
				break
			}
		}
	}

	// Apply static network_data.json (zero-DHCP provisioning) before probing local IP.
	if bootCfg != nil && len(bootCfg.NetworkData) > 0 {
		if err := ramdisk.ApplyNetworkData("/", bootCfg.NetworkData); err != nil {
			logger.Warn("failed to apply static network_data.json", "err", err)
		} else {
			logger.Info("applied static network_data.json")
		}
	}

	if resolvedAPI == "" {
		logger.Error("api-url is required (pass --api-url, MARTO_API_URL, config.json, or kernel cmdline ipa-api-url=...)")
		os.Exit(1)
	}

	if *callbackURL == "" {
		host := detectLocalIP(resolvedAPI)
		_, port, err := net.SplitHostPort(*listenAddr)
		if err != nil || port == "" {
			port = "9999"
		}
		*callbackURL = "http://" + net.JoinHostPort(host, port)
	}

	tlsCfg := &tls.Config{InsecureSkipVerify: *insecureTLS} //nolint:gosec
	if bootCfg != nil && strings.TrimSpace(bootCfg.CACertPEM) != "" {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM([]byte(bootCfg.CACertPEM)) {
			tlsCfg.RootCAs = pool
			tlsCfg.InsecureSkipVerify = false
		}
	}

	httpCli := &http.Client{
		Timeout: 30 * time.Minute,
		Transport: &http.Transport{
			TLSClientConfig: tlsCfg,
		},
	}

	ag := ramdisk.NewAgent(ramdisk.Config{
		APIURL:           resolvedAPI,
		CallbackURL:      *callbackURL,
		NodeUUID:         resolvedNodeUUID,
		InspectOnStartup: shouldInspect,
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
		logger.Info("starting marto-agent command server",
			"listen", *listenAddr,
			"callback_url", *callbackURL,
			"api_url", resolvedAPI,
			"node_uuid", resolvedNodeUUID,
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("agent server exited", "err", err)
			os.Exit(1)
		}
	}()

	// Optional in-band inspection on boot
	if shouldInspect {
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

// detectLocalIP discovers the outbound local IPv4 or IPv6 address toward apiURL,
// falling back to the first non-loopback unicast interface address.
func detectLocalIP(apiURL string) string {
	if u, err := url.Parse(apiURL); err == nil && u.Host != "" {
		target := u.Host
		if _, _, err := net.SplitHostPort(target); err != nil {
			port := "80"
			if u.Scheme == "https" {
				port = "443"
			}
			target = net.JoinHostPort(u.Hostname(), port)
		}
		if conn, err := net.DialTimeout("udp", target, 2*time.Second); err == nil {
			defer conn.Close()
			if udpAddr, ok := conn.LocalAddr().(*net.UDPAddr); ok && udpAddr.IP != nil {
				return udpAddr.IP.String()
			}
		}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return "127.0.0.1"
	}
	var fallbackIPv6 string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 || iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() || ipNet.IP.IsLinkLocalUnicast() {
				continue
			}
			if ip4 := ipNet.IP.To4(); ip4 != nil {
				return ip4.String()
			}
			if fallbackIPv6 == "" {
				fallbackIPv6 = ipNet.IP.String()
			}
		}
	}
	if fallbackIPv6 != "" {
		return fallbackIPv6
	}
	return "127.0.0.1"
}
