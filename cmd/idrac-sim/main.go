package main

import (
	"flag"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/oliver-frommel/marto/internal/idracsim"
)

func main() {
	var (
		listen           = flag.String("listen", ":8443", "HTTP listen address for simulated Dell PowerEdge iDRAC9")
		disableSessions  = flag.Bool("disable-sessions", false, "Return 404 on SessionService (force Basic Auth fallback)")
		lieVMedia        = flag.Int("lie-vmedia", 0, "Silently ignore first N VirtualMedia InsertMedia calls")
		lieBoot          = flag.Int("lie-boot", 0, "Silently ignore first N System.Boot PATCH calls")
		ignoreGraceful   = flag.Bool("ignore-graceful-off", false, "Ignore ACPI GracefulShutdown to test ForceOff escalation")
	)
	flag.Parse()

	sim := idracsim.New(idracsim.Faults{
		DisableSessions:      *disableSessions,
		IgnoreFirstInsert:    *lieVMedia,
		IgnoreFirstBootPatch: *lieBoot,
		IgnoreGracefulOff:    *ignoreGraceful,
	})

	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	logger.Info("starting simulated Dell PowerEdge R650 iDRAC9 Redfish BMC",
		"listen", *listen,
		"bmc_address", "idrac-redfish+http://localhost"+*listen+"/redfish/v1/Systems/System.Embedded.1",
	)
	srv := &http.Server{
		Addr:              *listen,
		Handler:           sim,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		logger.Error("idrac-sim exited", "err", err)
		os.Exit(1)
	}
}
