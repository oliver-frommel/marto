package telemetry

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Metrics provides zero-dependency Prometheus text-format exposition at /metrics.
type Metrics struct {
	mu           sync.RWMutex
	httpRequests map[string]uint64
	transitions  map[string]uint64
	bmcCalls     map[string]uint64
	bmcErrors    map[string]uint64
	startTime    time.Time
}

func NewMetrics() *Metrics {
	return &Metrics{
		httpRequests: make(map[string]uint64),
		transitions:  make(map[string]uint64),
		bmcCalls:     make(map[string]uint64),
		bmcErrors:    make(map[string]uint64),
		startTime:    time.Now(),
	}
}

func (m *Metrics) IncHTTPRequest(method, path string, status int) {
	if m == nil {
		return
	}
	key := fmt.Sprintf(`method=%q,status="%d"`, method, status)
	m.mu.Lock()
	m.httpRequests[key]++
	m.mu.Unlock()
}

func (m *Metrics) IncTransition(from, verb, to string) {
	if m == nil {
		return
	}
	key := fmt.Sprintf(`from=%q,verb=%q,to=%q`, from, verb, to)
	m.mu.Lock()
	m.transitions[key]++
	m.mu.Unlock()
}

func (m *Metrics) ObserveBMCCall(op string, err error) {
	if m == nil {
		return
	}
	key := fmt.Sprintf(`op=%q`, op)
	m.mu.Lock()
	m.bmcCalls[key]++
	if err != nil {
		m.bmcErrors[key]++
	}
	m.mu.Unlock()
}

// Handler serves Prometheus text exposition format 0.0.4.
func (m *Metrics) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		m.mu.RLock()
		defer m.mu.RUnlock()

		var b strings.Builder
		b.WriteString("# HELP sarcastic_uptime_seconds Process uptime in seconds.\n")
		b.WriteString("# TYPE sarcastic_uptime_seconds gauge\n")
		fmt.Fprintf(&b, "sarcastic_uptime_seconds %.3f\n", time.Since(m.startTime).Seconds())

		writeCounter(&b, "sarcastic_http_requests_total", "Total HTTP API requests.", m.httpRequests)
		writeCounter(&b, "sarcastic_provision_transitions_total", "Total node provision state transitions.", m.transitions)
		writeCounter(&b, "sarcastic_bmc_calls_total", "Total out-of-band BMC driver calls.", m.bmcCalls)
		writeCounter(&b, "sarcastic_bmc_errors_total", "Total failed out-of-band BMC driver calls.", m.bmcErrors)

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(b.String()))
	}
}

func writeCounter(b *strings.Builder, name, help string, counts map[string]uint64) {
	fmt.Fprintf(b, "# HELP %s %s\n", name, help)
	fmt.Fprintf(b, "# TYPE %s counter\n", name)
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s{%s} %d\n", name, k, counts[k])
	}
}
