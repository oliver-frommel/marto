package redfish_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oliver-frommel/marto/internal/bmc"
	"github.com/oliver-frommel/marto/internal/bmc/redfish"
	"github.com/oliver-frommel/marto/internal/domain"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRedfishClientRetriesTransientErrors(t *testing.T) {
	var attempts atomic.Int32
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		n := attempts.Add(1)
		switch n {
		case 1:
			return nil, io.ErrUnexpectedEOF
		case 2:
			rec := httptest.NewRecorder()
			rec.Header().Set("Retry-After", "0")
			rec.WriteHeader(http.StatusServiceUnavailable)
			_, _ = rec.WriteString("iDRAC busy")
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		case 3:
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusTooManyRequests)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		default:
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"@odata.id":  "/redfish/v1/Systems/1",
				"PowerState": "On",
			})
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		}
	})

	drv := redfish.New(
		redfish.WithTransport(tr),
		redfish.WithHTTPBackoff(3, 5*time.Millisecond),
	)
	ps, err := drv.GetPowerState(context.Background(), bmc.Endpoint{
		Address:  "https://10.0.0.10",
		SystemID: "/redfish/v1/Systems/1",
	})
	if err != nil {
		t.Fatalf("expected transient errors to recover via retry, got: %v", err)
	}
	if ps != domain.PowerOn {
		t.Fatalf("power state = %q, want power on", ps)
	}
	if attempts.Load() != 4 {
		t.Fatalf("expected 4 total attempts (1 initial + 3 retries), got %d", attempts.Load())
	}
}

func TestRedfishClientDoesNotRetry404(t *testing.T) {
	var attempts atomic.Int32
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		attempts.Add(1)
		rec := httptest.NewRecorder()
		rec.WriteHeader(http.StatusNotFound)
		resp := rec.Result()
		resp.Request = req
		return resp, nil
	})

	drv := redfish.New(
		redfish.WithTransport(tr),
		redfish.WithHTTPBackoff(3, 5*time.Millisecond),
	)
	_, err := drv.GetPowerState(context.Background(), bmc.Endpoint{
		Address:  "https://10.0.0.10",
		SystemID: "/redfish/v1/Systems/1",
	})
	if err == nil {
		t.Fatalf("expected error on 404")
	}
	if attempts.Load() != 1 {
		t.Fatalf("404 should not be retried, got %d attempts", attempts.Load())
	}
}
