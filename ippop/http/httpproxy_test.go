package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"titan-ipoverlay/ippop/socks5"
)

func TestHttpProxyRejectsForbiddenTargets(t *testing.T) {
	proxy := NewHttProxy(nil, false, nil)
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

func TestHttpProxyPortRestriction(t *testing.T) {
	user := &User{username: "0716share"}

	// Default (allowAllPorts=false): non-80/443 ports are rejected with 403.
	restricted := NewHttProxy(nil, false, nil)
	for _, target := range []string{"example.com:22", "example.com:25", "example.com:8080", "example.com:8443"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
		req.Host = target
		restricted.handleHTTPS(rec, req, user)
		if rec.Code != http.StatusForbidden {
			t.Errorf("restricted handleHTTPS(%q) status = %d, want %d", target, rec.Code, http.StatusForbidden)
		}

		recHTTP := httptest.NewRecorder()
		reqHTTP := httptest.NewRequest(http.MethodGet, "http://"+target+"/", nil)
		reqHTTP.Host = target
		restricted.handleHTTP(recHTTP, reqHTTP, user)
		if recHTTP.Code != http.StatusForbidden {
			t.Errorf("restricted handleHTTP(%q) status = %d, want %d", target, recHTTP.Code, http.StatusForbidden)
		}
	}

	// Default allows 80 and 443 past validation (httptest.ResponseRecorder returns 500 on Hijack).
	for _, target := range []string{"example.com:80", "example.com:443", "example.com"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
		req.Host = target
		restricted.handleHTTPS(rec, req, user)
		if rec.Code == http.StatusForbidden {
			t.Errorf("restricted handleHTTPS(%q) unexpectedly got 403 Forbidden", target)
		}

		recHTTP := httptest.NewRecorder()
		reqHTTP := httptest.NewRequest(http.MethodGet, "http://"+target+"/", nil)
		reqHTTP.Host = target
		restricted.handleHTTP(recHTTP, reqHTTP, user)
		if recHTTP.Code == http.StatusForbidden {
			t.Errorf("restricted handleHTTP(%q) unexpectedly got 403 Forbidden", target)
		}
	}

	// With allowAllPorts=true, non-80/443 ports pass validation.
	open := NewHttProxy(nil, true, nil)
	for _, target := range []string{"example.com:8080", "example.com:8443"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
		req.Host = target
		open.handleHTTPS(rec, req, user)
		if rec.Code == http.StatusForbidden {
			t.Errorf("open handleHTTPS(%q) unexpectedly got 403 Forbidden", target)
		}

		recHTTP := httptest.NewRecorder()
		reqHTTP := httptest.NewRequest(http.MethodGet, "http://"+target+"/", nil)
		reqHTTP.Host = target
		open.handleHTTP(recHTTP, reqHTTP, user)
		if recHTTP.Code == http.StatusForbidden {
			t.Errorf("open handleHTTP(%q) unexpectedly got 403 Forbidden", target)
		}
	}
}

func TestHttpProxyTargetAllowlist(t *testing.T) {
	user := &User{username: "0716share"}
	al, err := socks5.NewTargetAllowlist([]string{"*.youtube.com", "1.1.1.1"})
	if err != nil {
		t.Fatalf("NewTargetAllowlist error: %v", err)
	}
	proxy := NewHttProxy(nil, false, al)

	for _, target := range []string{"google.com:443", "8.8.8.8:80", "evil-youtube.com:443"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
		req.Host = target
		proxy.handleHTTPS(rec, req, user)
		if rec.Code != http.StatusForbidden {
			t.Errorf("handleHTTPS(%q) status = %d, want %d", target, rec.Code, http.StatusForbidden)
		}

		recHTTP := httptest.NewRecorder()
		reqHTTP := httptest.NewRequest(http.MethodGet, "http://"+target+"/", nil)
		reqHTTP.Host = target
		proxy.handleHTTP(recHTTP, reqHTTP, user)
		if recHTTP.Code != http.StatusForbidden {
			t.Errorf("handleHTTP(%q) status = %d, want %d", target, recHTTP.Code, http.StatusForbidden)
		}
	}

	for _, target := range []string{"www.youtube.com:443", "1.1.1.1:80"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodConnect, "http://"+target, nil)
		req.Host = target
		proxy.handleHTTPS(rec, req, user)
		if rec.Code == http.StatusForbidden {
			t.Errorf("handleHTTPS(%q) unexpectedly got 403 Forbidden", target)
		}

		recHTTP := httptest.NewRecorder()
		reqHTTP := httptest.NewRequest(http.MethodGet, "http://"+target+"/", nil)
		reqHTTP.Host = target
		proxy.handleHTTP(recHTTP, reqHTTP, user)
		if recHTTP.Code == http.StatusForbidden {
			t.Errorf("handleHTTP(%q) unexpectedly got 403 Forbidden", target)
		}
	}
}

func TestParseHostPort(t *testing.T) {
	proxy := NewHttProxy(nil, false, nil)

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

