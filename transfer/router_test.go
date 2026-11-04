package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRouterProtocolPools(t *testing.T) {
	socks := BackendInfo{Type: "socks5", Addr: "localhost:1080"}
	a := BackendInfo{Type: "http", Addr: "localhost:8080"}
	b := BackendInfo{Type: "http", Addr: "localhost:8081"}
	router := NewRouter([]BackendInfo{socks, a, b}, time.Hour, defaultRouterCleanupInterval)
	defer router.Close()
	for _, want := range []BackendInfo{a, b, a, b} {
		got, err := router.SelectBackendForProtocol("", "", "http")
		if err != nil || got != want {
			t.Fatalf("HTTP round-robin got %+v, err=%v, want %+v", got, err, want)
		}
		// Legacy callers retain their own pool and counter.
		if _, err := router.SelectBackend("", ""); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if _, err := router.SelectBackend("", ""); err != nil {
			t.Fatal(err)
		}
	}
	legacy, err := router.SelectBackend("user-session-one", "one")
	if err != nil {
		t.Fatal(err)
	}
	if legacy != socks {
		t.Fatalf("expected a SOCKS5 mapping to exercise protocol isolation, got %+v", legacy)
	}
	first, err := router.SelectBackendForProtocol("user-session-one", "one", "http")
	if err != nil || first != a {
		t.Fatalf("unexpected initial HTTP selection: %+v, err=%v", first, err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := router.SelectBackendForProtocol("user-session-one", "one", "http")
			if err != nil || got != first {
				t.Errorf("session mapping changed: %+v, err=%v", got, err)
			}
		}()
	}
	wg.Wait()
	if got, err := router.SelectBackend("user-session-one", "one"); err != nil || got != legacy {
		t.Fatalf("HTTP selection changed legacy session mapping: %+v, err=%v", got, err)
	}
	if got, err := router.SelectBackendForProtocol("other-session-one", "one", "http"); err != nil || got != b {
		t.Fatalf("users share a session mapping: %+v, err=%v", got, err)
	}
	if _, err := router.SelectBackendForProtocol("", "", "unknown"); err == nil {
		t.Fatal("missing protocol should fail without falling back to another pool")
	}
	router.mu.Lock()
	for _, entry := range router.cache {
		atomic.StoreInt64(&entry.LastActive, time.Now().Add(-2*time.Hour).Unix())
	}
	router.mu.Unlock()
	router.cleanupExpired()
	if len(router.cache) != 0 {
		t.Fatal("expired protocol session mappings were not cleaned up")
	}
}

func TestRouterUsesCleanupInterval(t *testing.T) {
	router := NewRouter([]BackendInfo{{Type: "http", Addr: "localhost:8080"}}, time.Hour, 10*time.Millisecond)
	defer router.Close()
	if _, err := router.SelectBackendForProtocol("user-session-one", "one", "http"); err != nil {
		t.Fatal(err)
	}
	router.mu.Lock()
	for _, entry := range router.cache {
		atomic.StoreInt64(&entry.LastActive, time.Now().Add(-2*time.Hour).Unix())
	}
	router.mu.Unlock()
	deadline := time.After(2 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline:
			t.Fatal("janitor did not remove expired entries using the configured interval")
		case <-ticker.C:
			router.mu.RLock()
			empty := len(router.cache) == 0
			router.mu.RUnlock()
			if empty {
				return
			}
		}
	}
}

func TestRouterRegionBackends(t *testing.T) {
	defaultHttp := BackendInfo{Type: "http", Addr: "127.0.0.1:8080"}
	regionHttp1 := BackendInfo{Type: "http", Addr: "10.0.0.1:8080"}
	regionHttp2 := BackendInfo{Type: "http", Addr: "10.0.0.2:8080"}
	regionSocks := BackendInfo{Type: "socks5", Addr: "10.0.0.1:1080"}

	router := NewRouter(
		[]BackendInfo{defaultHttp},
		time.Hour,
		defaultRouterCleanupInterval,
		[]BackendInfo{regionHttp1, regionHttp2, regionSocks},
	)
	defer router.Close()

	if !router.HasBackendProtocol("http") {
		t.Fatal("expected http to be available in default backends")
	}
	if router.HasBackendProtocol("socks5") {
		t.Fatal("expected socks5 to be false since default pool only has http")
	}

	// 1. Without session, region request round-robins between region backends
	got1, err := router.SelectBackendForProtocol("user-region-us", "", "http")
	if err != nil || got1 != regionHttp1 {
		t.Fatalf("expected regionHttp1, got %+v, err=%v", got1, err)
	}
	got2, err := router.SelectBackendForProtocol("user-region-us", "", "http")
	if err != nil || got2 != regionHttp2 {
		t.Fatalf("expected regionHttp2, got %+v, err=%v", got2, err)
	}

	// 2. Without region, request uses default pool
	gotDefault, err := router.SelectBackendForProtocol("user", "", "http")
	if err != nil || gotDefault != defaultHttp {
		t.Fatalf("expected defaultHttp, got %+v, err=%v", gotDefault, err)
	}

	// 3. With session + region, maintains exit IP across concurrent calls without wasting counter
	beforeIdx := router.regionPools["http"].rrIndex
	var wg sync.WaitGroup
	var results [20]BackendInfo
	for i := 0; i < 20; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := router.SelectBackendForProtocol("user-region-us-session-abc", "abc", "http")
			if err != nil {
				t.Errorf("failed select: %v", err)
				return
			}
			results[idx] = got
		}()
	}
	wg.Wait()
	for i := 1; i < 20; i++ {
		if results[i] != results[0] {
			t.Fatalf("session exit IP changed! got %+v, want %+v", results[i], results[0])
		}
	}
	afterIdx := router.regionPools["http"].rrIndex
	if afterIdx != beforeIdx+1 {
		t.Fatalf("expected rrIndex to increment by exactly 1, before=%d, after=%d", beforeIdx, afterIdx)
	}

	// 3.1 Next different session must get the next consecutive backend without being skipped
	nextSessionBackend, err := router.SelectBackendForProtocol("user-region-us-session-def", "def", "http")
	if err != nil {
		t.Fatal(err)
	}
	if nextSessionBackend == results[0] {
		t.Fatalf("expected next session to get alternate backend, but got same: %+v", nextSessionBackend)
	}

	// 4. Fallback: request socks5 without region should fallback to regionPool if default has none
	// or fail if missing. Here default has no socks5, but without region should fail gracefully:
	if _, err := router.SelectBackendForProtocol("user", "", "socks5"); err == nil {
		t.Fatal("expected error when default pool has no socks5 and no region provided")
	}
	// With region, socks5 is found:
	socksGot, err := router.SelectBackendForProtocol("user-region-us", "", "socks5")
	if err != nil || socksGot != regionSocks {
		t.Fatalf("expected regionSocks, got %+v, err=%v", socksGot, err)
	}
}

