package httpapi

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// securityHeaders sets the response headers that defend the UI: no MIME sniffing,
// no framing, no referrer leakage, and none of the powerful device features the
// page doesn't use.
func TestSecurityHeaders(t *testing.T) {
	a := &api{}
	h := a.securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/v1/books/1", nil)
	h.ServeHTTP(rec, r)

	want := map[string]string{
		"X-Content-Type-Options":    "nosniff",
		"X-Frame-Options":           "SAMEORIGIN",
		"Referrer-Policy":           "strict-origin-when-cross-origin",
		"Cross-Origin-Opener-Policy": "same-origin-allow-popups",
		"Permissions-Policy":        `accelerometer=(), camera=(), geolocation=(), gyroscope=(), magnetometer=(), microphone=(), payment=(), usb=()`,
	}
	for k, v := range want {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("securityHeaders: %s = %q, want %q", k, got, v)
		}
	}
	// HSTS only applies over HTTPS; a plain-HTTP request must not carry it.
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Errorf("securityHeaders set HSTS over plain HTTP")
	}
}

// The request log names the route, not the path: /api/v1/books/12/audiobook says which
// book was downloaded.
func TestRequestLogUsesRoutePattern(t *testing.T) {
	var buf bytes.Buffer
	srv := New(Deps{Log: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))})

	// The discover row has no digit to redact, so only the matched pattern turns
	// "trending" into {kind}: it proves r.Pattern reaches the logger.
	for _, path := range []string{"/api/v1/books/12/audiobook", "/api/v1/discover/rows/trending", "/api/v1/no/such/thing/34"} {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "192.168.1.20:5000"
		srv.Handler.ServeHTTP(httptest.NewRecorder(), r) // anonymous: answered by the scope check
	}

	logged := buf.String()
	if !strings.Contains(logged, "GET /api/v1/books/{id}/audiobook") {
		t.Errorf("no route pattern in the log:\n%s", logged)
	}
	if !strings.Contains(logged, "GET /api/v1/discover/rows/{kind}") {
		t.Errorf("the matched pattern didn't reach the request log:\n%s", logged)
	}
	if !strings.Contains(logged, "GET /api/v1/no/such/thing/{id}") {
		t.Errorf("an unmatched path wasn't logged redacted:\n%s", logged)
	}
	if strings.Contains(logged, "/12/") || strings.Contains(logged, "/34") {
		t.Errorf("the log carries an id from the path:\n%s", logged)
	}
	if !strings.Contains(logged, "status=401") {
		t.Errorf("status missing:\n%s", logged)
	}
}
