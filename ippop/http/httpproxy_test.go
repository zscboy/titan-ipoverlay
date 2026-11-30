package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHttpProxyRejectsForbiddenTargets(t *testing.T) {
	proxy := NewHttProxy(nil)
	user := &User{username: "0716share"}

	targets := []string{
		"localhost:80",
		"localhost:443",
		"localhost:8888",
		"www.localhost:10003",
		"www.localhost:443",
		"localhostwp-content:80",
		"localhost.:80",
		"127.0.0.1:8080",
		"10.0.0.1:80",
		"[::1]:80",
		"[::1]",
		"[::ffff:127.0.0.1]:443",
	}

	for _, target := range targets {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
		req.Host = target
		proxy.handleHTTPS(rec, req, user)
		if rec.Code != http.StatusForbidden {
			t.Errorf("handleHTTPS(%q) status = %d, want %d", target, rec.Code, http.StatusForbidden)
		}

		recHTTP := httptest.NewRecorder()
		reqHTTP := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		reqHTTP.Host = target
		proxy.handleHTTP(recHTTP, reqHTTP, user)
		if recHTTP.Code != http.StatusForbidden {
			t.Errorf("handleHTTP(%q) status = %d, want %d", target, recHTTP.Code, http.StatusForbidden)
		}
	}
}

func TestParseHostPort(t *testing.T) {
	proxy := NewHttProxy(nil)

	tests := []struct {
		input       string
		defaultPort int
		wantHost    string
		wantPort    int
	}{
		{"example.com:443", 443, "example.com", 443},
		{"example.com", 80, "example.com", 80},
		{"[::1]:8080", 80, "::1", 8080},
		{"[::1]", 80, "::1", 80},
		{"[2606:4700:4700::1111]", 443, "2606:4700:4700::1111", 443},
	}

	for _, tc := range tests {
		gotHost, gotPort, err := proxy.parseHostPort(tc.input, tc.defaultPort)
		if err != nil {
			t.Fatalf("parseHostPort(%q) unexpected error: %v", tc.input, err)
		}
		if gotHost != tc.wantHost || gotPort != tc.wantPort {
			t.Errorf("parseHostPort(%q) = (%q, %d), want (%q, %d)", tc.input, gotHost, gotPort, tc.wantHost, tc.wantPort)
		}
	}
}

