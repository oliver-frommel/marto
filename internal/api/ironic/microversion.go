package ironic

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/sarcastic-metal/sarcastic/internal/domain"
)

const (
	HeaderIronicMicroversion    = "X-OpenStack-Ironic-API-Version"
	HeaderOpenStackAPIVersion   = "OpenStack-API-Version"
	HeaderMinMicroversion       = "X-OpenStack-Ironic-API-Minimum-Version"
	HeaderMaxMicroversion       = "X-OpenStack-Ironic-API-Maximum-Version"
	DefaultMinMicroversionMajor = 1
	DefaultMinMicroversionMinor = 1
	DefaultMaxMicroversionMajor = 1
	DefaultMaxMicroversionMinor = 110
)

// Microversion represents an OpenStack Ironic API microversion (e.g. 1.89).
type Microversion struct {
	Major int
	Minor int
}

func (v Microversion) String() string {
	return fmt.Sprintf("%d.%d", v.Major, v.Minor)
}

func (v Microversion) Compare(other Microversion) int {
	if v.Major != other.Major {
		if v.Major < other.Major {
			return -1
		}
		return 1
	}
	if v.Minor < other.Minor {
		return -1
	}
	if v.Minor > other.Minor {
		return 1
	}
	return 0
}

// ParseMicroversion parses strings like "1.89" or "baremetal 1.89".
func ParseMicroversion(raw string) (Microversion, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "baremetal")
	s = strings.TrimSpace(s)
	parts := strings.Split(s, ".")
	if len(parts) != 2 {
		return Microversion{}, domain.NotAcceptable("invalid microversion format %q", raw)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil || major < 1 {
		return Microversion{}, domain.NotAcceptable("invalid microversion major %q", raw)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil || minor < 0 {
		return Microversion{}, domain.NotAcceptable("invalid microversion minor %q", raw)
	}
	return Microversion{Major: major, Minor: minor}, nil
}

type mvCtxKey struct{}

// MicroversionFromContext retrieves the negotiated API microversion for the request.
func MicroversionFromContext(ctx context.Context) Microversion {
	if mv, ok := ctx.Value(mvCtxKey{}).(Microversion); ok {
		return mv
	}
	return Microversion{Major: DefaultMinMicroversionMajor, Minor: DefaultMinMicroversionMinor}
}

func (s *Server) microversionMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := strings.TrimSpace(r.Header.Get(HeaderIronicMicroversion))
		if raw == "" {
			// OpenStack-API-Version may contain "baremetal 1.89"
			if osv := strings.TrimSpace(r.Header.Get(HeaderOpenStackAPIVersion)); osv != "" {
				for _, part := range strings.Split(osv, ",") {
					p := strings.TrimSpace(part)
					if strings.HasPrefix(strings.ToLower(p), "baremetal") {
						raw = strings.TrimSpace(p[len("baremetal"):])
						break
					}
				}
			}
		}

		mv := s.minVersion
		if raw != "" {
			if strings.EqualFold(raw, "latest") {
				mv = s.maxVersion
			} else {
				parsed, err := ParseMicroversion(raw)
				if err != nil {
					s.writeError(w, err)
					return
				}
				if parsed.Compare(s.minVersion) < 0 || parsed.Compare(s.maxVersion) > 0 {
					s.writeError(w, domain.NotAcceptable(
						"version %s is not supported; supported range is %s to %s",
						parsed.String(), s.minVersion.String(), s.maxVersion.String(),
					))
					return
				}
				mv = parsed
			}
		}

		w.Header().Set(HeaderIronicMicroversion, mv.String())
		w.Header().Set(HeaderOpenStackAPIVersion, "baremetal "+mv.String())
		w.Header().Set(HeaderMinMicroversion, s.minVersion.String())
		w.Header().Set(HeaderMaxMicroversion, s.maxVersion.String())
		w.Header().Add("Vary", HeaderIronicMicroversion)
		w.Header().Add("Vary", HeaderOpenStackAPIVersion)

		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mvCtxKey{}, mv)))
	})
}
