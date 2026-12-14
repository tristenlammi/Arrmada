package dav

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/tristenlammi/arrmada/internal/debrid"
)

// stallSource serves one file from an upstream that misbehaves as the test says.
type stallSource struct{ url string }

func (s *stallSource) Active(context.Context) bool               { return true }
func (s *stallSource) DAVLogin(context.Context) (string, string) { return "arrmada", "pw" }
func (s *stallSource) DAVLink(context.Context, string, string) (debrid.SecretURL, error) {
	return debrid.NewSecretURL(s.url + "/dl"), nil
}
func (s *stallSource) DAVFiles(context.Context) ([]debrid.DAVFile, error) {
	return []debrid.DAVFile{{Key: 1, Path: "1/Hope.mkv", Size: 1 << 30, ModTime: time.Unix(1_800_000_000, 0), ItemID: "1", FileID: "0"}}, nil
}

// stallUpstream sends the headers and first bytes, then calls body until the test ends.
func stallUpstream(t *testing.T, body func(w http.ResponseWriter, done <-chan struct{})) string {
	t.Helper()
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(1<<30))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 4096))
		w.(http.Flusher).Flush()
		body(w, done)
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(done) }) // runs first: lets the handler return
	return srv.URL
}

func stallHandler(t *testing.T, upstream string) (*Handler, *httptest.Server) {
	t.Helper()
	h := &Handler{Source: &stallSource{url: upstream}, Prefix: "/dav/debrid/", Idle: 300 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, srv
}

// readAll reads the WebDAV file and reports how long until the read ended, and whether it
// ended in an error (a read cut short) rather than a clean, complete body.
func readAll(t *testing.T, url string) (time.Duration, int, error) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url+"/dav/debrid/1/Hope.mkv", nil)
	req.SetBasicAuth("arrmada", "pw")
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return time.Since(start), 0, err
	}
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, resp.Body)
	return time.Since(start), int(n), err
}

// TorBox sends the start of the file and then nothing: the read is ended with an error
// rclone retries, within moments of the idle limit, instead of hanging for ever (which is
// what leaves a reader in uninterruptible sleep on the FUSE mount).
func TestStalledUpstreamEndsTheRead(t *testing.T) {
	up := stallUpstream(t, func(_ http.ResponseWriter, done <-chan struct{}) { <-done })
	_, srv := stallHandler(t, up)
	took, n, err := readAll(t, srv.URL)
	if err == nil {
		t.Fatalf("a stalled read ended cleanly after %d bytes", n)
	}
	if n < 4096 {
		t.Fatalf("got %d bytes, want the 4096 sent before the stall", n)
	}
	if took > 10*time.Second {
		t.Fatalf("the stalled read took %v to end, idle limit 300ms", took)
	}
}

// A slow but moving upstream is never cut off: only silence counts.
func TestSlowUpstreamIsNotCutOff(t *testing.T) {
	up := stallUpstream(t, func(w http.ResponseWriter, done <-chan struct{}) {
		for range 10 {
			select {
			case <-done:
				return
			case <-time.After(100 * time.Millisecond):
			}
			_, _ = w.Write(make([]byte, 1024))
			w.(http.Flusher).Flush()
		}
		// then hang up early: the client sees a short body, not a stall
	})
	h, srv := stallHandler(t, up)
	h.Idle = time.Second
	_, n, _ := readAll(t, srv.URL)
	if n != 4096+10*1024 {
		t.Fatalf("got %d bytes, want every byte the slow upstream sent", n)
	}
}

// Shutdown (Close) ends a read in flight at once, even one that is moving, and later
// reads are refused.
func TestCloseEndsReadsInFlight(t *testing.T) {
	up := stallUpstream(t, func(w http.ResponseWriter, done <-chan struct{}) {
		for {
			select {
			case <-done:
				return
			case <-time.After(20 * time.Millisecond):
			}
			if _, err := w.Write(make([]byte, 512)); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	})
	h, srv := stallHandler(t, up)
	h.Idle = time.Minute
	type res struct {
		took time.Duration
		err  error
	}
	ch := make(chan res, 1)
	go func() {
		took, _, err := readAll(t, srv.URL)
		ch <- res{took, err}
	}()
	time.Sleep(300 * time.Millisecond)
	closedAt := time.Now()
	h.Close()
	select {
	case r := <-ch:
		if r.err == nil {
			t.Fatal("a read cut off by Close ended cleanly")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close didn't end the read in flight")
	}
	if since := time.Since(closedAt); since > 5*time.Second {
		t.Fatalf("the read ended %v after Close", since)
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/dav/debrid/1/Hope.mkv", nil)
	req.SetBasicAuth("arrmada", "pw")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a read after Close: HTTP %d, want 503", resp.StatusCode)
	}
}

// The client to TorBox bounds the connect, the TLS handshake and the wait for the first
// byte, so a TorBox that never answers can't hold a read either.
func TestDefaultClientIsBounded(t *testing.T) {
	tr, ok := defaultClient.Transport.(*http.Transport)
	if !ok {
		t.Fatal("not an *http.Transport")
	}
	if tr.ResponseHeaderTimeout <= 0 || tr.ResponseHeaderTimeout > time.Minute || tr.TLSHandshakeTimeout <= 0 || tr.DialContext == nil {
		t.Fatalf("unbounded TorBox client: header %v, TLS %v", tr.ResponseHeaderTimeout, tr.TLSHandshakeTimeout)
	}
}
