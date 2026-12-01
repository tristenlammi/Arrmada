package dav

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// A read of several ranges keeps TorBox's multipart/byteranges type (its boundary).
func TestMultipleRangesKeepTheirType(t *testing.T) {
	f := newFixture(t)
	resp := f.req(t, http.MethodGet, bbb, map[string]string{"Range": "bytes=0-9,100-109"}, "")
	if resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Type"), "multipart/byteranges") {
		t.Fatalf("%d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

// countingSource counts listings and has a generation.
type countingSource struct {
	*source
	lists atomic.Int32
	gen   atomic.Uint64
}

func (c *countingSource) DAVFiles(ctx context.Context) ([]debrid.DAVFile, error) {
	c.lists.Add(1)
	return c.source.DAVFiles(ctx)
}
func (c *countingSource) DAVGen() uint64 { return c.gen.Load() }

// The listing is reused for a few seconds, and read again at once when the source says it
// changed.
func TestListingIsCached(t *testing.T) {
	f := newFixture(t)
	cs := &countingSource{source: f.src}
	f.h.Source = cs
	for i := 0; i < 3; i++ {
		propfind(t, f, "/dav/debrid/", "1")
	}
	if n := cs.lists.Load(); n != 1 {
		t.Fatalf("%d listings for three PROPFINDs, want 1", n)
	}
	cs.gen.Add(1)
	propfind(t, f, "/dav/debrid/", "1")
	if n := cs.lists.Load(); n != 2 {
		t.Fatalf("after a change: %d listings, want 2", n)
	}
	f.now = f.now.Add(TreeTTL + time.Second)
	propfind(t, f, "/dav/debrid/", "1")
	if n := cs.lists.Load(); n != 3 {
		t.Fatalf("after the TTL: %d listings, want 3", n)
	}
}
