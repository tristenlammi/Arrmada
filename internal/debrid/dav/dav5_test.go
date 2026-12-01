package dav

import (
	"net/http"
	"sync/atomic"
	"testing"
)

// rfSource is the fake source that also listens for failed reads (the debrid service
// starts its keeper on one).
type rfSource struct {
	*source
	failed atomic.Int32
}

func (s *rfSource) ReadFailed() { s.failed.Add(1) }

// A read TorBox can't serve tells the source (Phase 5: the keeper looks soon); a read that
// works doesn't.
func TestFailedReadTellsTheSource(t *testing.T) {
	f := newFixture(t)
	src := &rfSource{source: f.src}
	f.h.Source = src
	if resp := f.req(t, "GET", "/dav/debrid/159523006/Big%20Buck%20Bunny/Big%20Buck%20Bunny.mp4", map[string]string{"Range": "bytes=0-99"}, ""); resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("read: HTTP %d", resp.StatusCode)
	}
	if src.failed.Load() != 0 {
		t.Fatal("a good read was reported as failed")
	}
	f.src.up.srv.Close() // TorBox's CDN is gone
	if resp := f.req(t, "GET", "/dav/debrid/500/Show.S01E01.mkv", nil, ""); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("read from a dead CDN: HTTP %d", resp.StatusCode)
	}
	if src.failed.Load() == 0 {
		t.Fatal("a failed read wasn't reported")
	}
}
