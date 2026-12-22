package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRequestIDSanitization(t *testing.T) {
	handler := RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	cases := []struct {
		name     string
		incoming string
		wantKept bool
	}{
		{"absent generates fresh", "", false},
		{"simple id kept", "abc-123_XYZ.1", true},
		{"64 chars kept", strings.Repeat("a", 64), true},
		{"65 chars rejected", strings.Repeat("a", 65), false},
		{"newline rejected", "ok\ninjected-log-line", false},
		{"space rejected", "has space", false},
		{"unicode rejected", "héllo", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			if tc.incoming != "" {
				req.Header.Set("X-Request-ID", tc.incoming)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			got := rec.Header().Get("X-Request-ID")
			if tc.wantKept {
				if got != tc.incoming {
					t.Fatalf("valid incoming id rewritten: got %q want %q", got, tc.incoming)
				}
			} else {
				if got == tc.incoming && tc.incoming != "" {
					t.Fatalf("hostile incoming id echoed back: %q", got)
				}
				if got == "" {
					t.Fatal("no request id assigned")
				}
			}
		})
	}
}

func TestResponseWriterUnwrap(t *testing.T) {
	inner := httptest.NewRecorder()
	w := &responseWriter{ResponseWriter: inner, status: http.StatusOK}
	if w.Unwrap() != inner {
		t.Fatal("Unwrap did not return the underlying writer")
	}
	// http.ResponseController relies on Unwrap to reach Flush on the
	// underlying writer.
	if err := http.NewResponseController(w).Flush(); err != nil {
		t.Fatalf("flush through unwrap: %v", err)
	}
}
