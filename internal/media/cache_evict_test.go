package media_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oliver-frommel/marto/internal/media"
)

type staticRoundTripper struct {
	payloads map[string][]byte
}

func (s staticRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	if data, ok := s.payloads[req.URL.Path]; ok {
		rec.WriteHeader(http.StatusOK)
		_, _ = rec.Write(data)
	} else {
		rec.WriteHeader(http.StatusNotFound)
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func TestMediaCacheLRUEviction(t *testing.T) {
	root := t.TempDir()
	rt := staticRoundTripper{
		payloads: map[string][]byte{
			"/img1.iso": []byte(strings.Repeat("A", 100)),
			"/img2.iso": []byte(strings.Repeat("B", 100)),
			"/img3.iso": []byte(strings.Repeat("C", 100)),
		},
	}

	mgr, err := media.NewManager(media.Config{
		RootDir:       root,
		BaseURL:       "http://marto.local/media",
		HTTPClient:    &http.Client{Transport: rt},
		MaxCacheBytes: 220, // Fits at most 2 of the 100-byte images
	})
	if err != nil {
		t.Fatal(err)
	}

	pathFor := func(u string) string {
		return filepath.Join(root, "images", strings.TrimPrefix(u, "http://marto.local/media/images/"))
	}

	ctx := context.Background()
	u1, err := mgr.EnsureCachedImage(ctx, "http://upstream/img1.iso", "", "")
	if err != nil {
		t.Fatalf("cache img1: %v", err)
	}
	u2, err := mgr.EnsureCachedImage(ctx, "http://upstream/img2.iso", "", "")
	if err != nil {
		t.Fatalf("cache img2: %v", err)
	}
	// Set well-separated historical mtimes (img1 older than img2) so LRU ordering
	// is 100% deterministic across all filesystem timestamp granularities.
	base := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(pathFor(u1), base, base); err != nil {
		t.Fatalf("chtimes img1: %v", err)
	}
	t2 := base.Add(1 * time.Hour)
	if err := os.Chtimes(pathFor(u2), t2, t2); err != nil {
		t.Fatalf("chtimes img2: %v", err)
	}

	// Touch img1 via cache hit so img1's mtime jumps to now and img2 becomes the LRU entry.
	if _, err := mgr.EnsureCachedImage(ctx, "http://upstream/img1.iso", "", ""); err != nil {
		t.Fatalf("cache hit img1: %v", err)
	}
	u3, err := mgr.EnsureCachedImage(ctx, "http://upstream/img3.iso", "", "")
	if err != nil {
		t.Fatalf("cache img3: %v", err)
	}

	if _, err := os.Stat(pathFor(u2)); !os.IsNotExist(err) {
		t.Fatalf("expected least-recently-used img2 to be evicted")
	}
	if _, err := os.Stat(pathFor(u1)); err != nil {
		t.Fatalf("expected recently-used img1 to remain cached: %v", err)
	}
	if _, err := os.Stat(pathFor(u3)); err != nil {
		t.Fatalf("expected newly-downloaded img3 to remain cached: %v", err)
	}
}
