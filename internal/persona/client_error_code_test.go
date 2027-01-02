// Author: xiaolicheng
package persona

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestClientTimeoutAndAllowlistedHubErrorCodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/assistant/conversations":
			switch r.Header.Get("X-Test-Case") {
			case "in_doubt":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"assistant_in_doubt","error":"raw secret stack trace should never leak"}`))
			case "offline":
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":"assistant_offline","error":"upstream private detail"}`))
			default:
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":"custom_unlisted_secret_code","error":"raw internal panic"}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "tok")
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTP.Timeout < 60*time.Second {
		t.Fatalf("expected HTTP timeout >= 60s to avoid racing Hub 30s RPC deadline, got %v", c.HTTP.Timeout)
	}

	// 1. assistant_in_doubt preserved as allowlisted code; raw error text never leaked.
	reqInDoubt := func(caseName string) error {
		origTransport := c.HTTP.Transport
		c.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			req = req.Clone(req.Context())
			req.Header.Set("X-Test-Case", caseName)
			return origTransport.RoundTrip(req)
		})
		defer func() { c.HTTP.Transport = origTransport }()
		_, _, err := c.StartConversation(context.Background(), "hi", "pls-1")
		return err
	}

	errInDoubt := reqInDoubt("in_doubt")
	if ErrorCode(errInDoubt) != "assistant_in_doubt" {
		t.Fatalf("expected ErrorCode=assistant_in_doubt, got %q (err=%v)", ErrorCode(errInDoubt), errInDoubt)
	}
	if strings.Contains(errInDoubt.Error(), "stack trace") {
		t.Fatalf("upstream free text leaked into APIError.Error(): %q", errInDoubt.Error())
	}

	// 2. assistant_offline preserved as allowlisted code.
	errOffline := reqInDoubt("offline")
	if ErrorCode(errOffline) != "assistant_offline" {
		t.Fatalf("expected ErrorCode=assistant_offline, got %q (err=%v)", ErrorCode(errOffline), errOffline)
	}
	if strings.Contains(errOffline.Error(), "private detail") {
		t.Fatalf("upstream free text leaked into APIError.Error(): %q", errOffline.Error())
	}

	// 3. Unlisted code stripped to empty string; Error() keeps standard sanitized HTTP 502 message.
	errOther := reqInDoubt("other")
	if ErrorCode(errOther) != "" {
		t.Fatalf("unlisted hub code MUST be dropped, got %q", ErrorCode(errOther))
	}
	if strings.Contains(errOther.Error(), "custom_unlisted") || strings.Contains(errOther.Error(), "raw internal panic") {
		t.Fatalf("unlisted code or raw text leaked into Error(): %q", errOther.Error())
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }
