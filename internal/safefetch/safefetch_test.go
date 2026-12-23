// SPDX-License-Identifier: Apache-2.0

package safefetch

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSafeTransportEgressKillSwitch verifies the Tor-Space anti-leak chokepoint
// (audit H3/M7): when clearnet egress is blocked, every non-allowlisted host is
// refused with ErrBlockedAddress BEFORE any DNS/dial, while allowlisted loopback
// services still connect (so a local Meili/Ollama keeps working).
func TestSafeTransportEgressKillSwitch(t *testing.T) {
	SetBlockClearnetEgress(true)
	defer SetBlockClearnetEgress(false)
	tr := SafeTransport(TransportOptions{AllowHosts: []string{"127.0.0.1"}})

	// A public host must be refused with the block error, and no network touched.
	if _, err := tr.DialContext(context.Background(), "tcp", "example.com:443"); !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("blocked egress: want ErrBlockedAddress for public host, got %v", err)
	}
	// An allowlisted loopback host bypasses the kill-switch (it will fail to
	// connect to a closed port, but NOT with the block error).
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:1"); errors.Is(err, ErrBlockedAddress) {
		t.Fatal("allowlisted loopback must bypass the egress kill-switch")
	}
}

func TestIsPrivateOrReservedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "::1", "10.0.0.1", "192.168.1.1", "172.16.0.1",
		"169.254.169.254", "100.100.100.200", "0.0.0.0", "224.0.0.1",
		"fe80::1", "fc00::1", "fd12:3456::1",
		"100.64.0.1", "192.0.0.1", "198.18.0.1", "240.0.0.1",
		"0.0.0.1", "0.1.2.3", "0.255.255.255",
		"::ffff:0.0.0.1", "::ffff:127.0.0.1",
		"64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe", "64:ff9b:1::7f00:1",
		"2002:7f00:1::1", "2002:a00:1::1", "2001::1", "::127.0.0.1",
		"fec0::1", "2001:db8::1", "100::1", "3fff::1", "5f00::1",
		"100:0:0:1::1", "ff02::1", "192.0.2.1", "198.51.100.1",
		"203.0.113.1", "192.88.99.1",
	}
	for _, s := range blocked {
		if !isPrivateOrReservedIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be blocked", s)
		}
	}
	allowed := []string{
		"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:2800:220:1::1",
		"::ffff:8.8.8.8",
		// Public IPv4 embedded in a well-known NAT64 or 6to4 prefix is not a
		// private destination and must remain reachable on a NAT64/6to4 host.
		"64:ff9b::808:808", "2002:808:808::1",
	}
	for _, s := range allowed {
		if isPrivateOrReservedIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be allowed", s)
		}
	}
	if !isPrivateOrReservedIP(nil) {
		t.Error("nil IP must be treated as blocked")
	}
	if !isPrivateOrReservedIP(net.IP{0, 0, 0, 1}) {
		t.Error("a 4-byte 0.0.0.1 address must be blocked")
	}
	if isPrivateOrReservedIP(net.IP{8, 8, 8, 8}) {
		t.Error("a 4-byte public address must be allowed")
	}
	if !isPrivateOrReservedIP(net.IP{1, 2, 3}) {
		t.Error("a malformed IP must be treated as blocked")
	}
}

func TestGetAllowsPublicServer(t *testing.T) {
	// httptest binds to loopback; to exercise the happy path we point the
	// client's dialer at the test server directly, bypassing the IP guard, so
	// we can still verify body/size/Content-Type handling end to end.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte("hello world"))
	}))
	defer srv.Close()

	c := New(Options{})
	c.httpc.Transport = srv.Client().Transport // loopback transport for the test
	c.hostGuard = nil                          // bypass the host barrier for the loopback server

	res, err := c.Get(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(res.Body) != "hello world" {
		t.Errorf("body = %q", res.Body)
	}
	if !strings.HasPrefix(res.ContentType, "text/plain") {
		t.Errorf("content-type = %q", res.ContentType)
	}
}

func TestGetRejectsPrivateHost(t *testing.T) {
	// The real guarded transport must refuse a loopback target.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	c := New(Options{})
	_, err := c.Get(context.Background(), srv.URL) // 127.0.0.1 — must be blocked
	if err == nil {
		t.Fatal("expected SSRF block for loopback host, got nil")
	}
}

func TestZeroNetworkIsRefusedBeforeReachingLoopback(t *testing.T) {
	var accepted atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("loopback reached"))
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			accepted.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tr := SafeTransport(TransportOptions{DialTimeout: 2 * time.Second})
	for _, host := range []string{"0.0.0.1", "0.1.2.3", "::ffff:127.0.0.1"} {
		_, err := tr.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("dial %s: err = %v, want ErrBlockedAddress", host, err)
		}
	}

	c := New(Options{Timeout: 2 * time.Second})
	for _, u := range []string{
		"http://0.0.0.1:" + strconv.Itoa(port) + "/",
		"http://0.1.2.3:" + strconv.Itoa(port) + "/",
		"http://[::ffff:127.0.0.1]:" + strconv.Itoa(port) + "/",
	} {
		if _, err := c.Get(ctx, u); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("Get(%q): err = %v, want ErrBlockedAddress", u, err)
		}
	}
	if n := accepted.Load(); n != 0 {
		t.Fatalf("the loopback listener accepted %d connection(s); the guard let a zero-network address through", n)
	}
}

func TestGetRejectsDisallowedScheme(t *testing.T) {
	c := New(Options{})
	_, err := c.Get(context.Background(), "file:///etc/passwd")
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress, got %v", err)
	}
	_, err = c.Get(context.Background(), "gopher://example.com")
	if !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("expected ErrBlockedAddress for gopher, got %v", err)
	}
}

func TestGetEnforcesSizeCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 2048))
	}))
	defer srv.Close()

	c := New(Options{MaxBytes: 1024})
	c.httpc.Transport = srv.Client().Transport // loopback for the test
	c.hostGuard = nil                          // bypass the host barrier for the loopback server

	_, err := c.Get(context.Background(), srv.URL)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("expected ErrTooLarge, got %v", err)
	}
}

func TestGetSizeCapBoundary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(make([]byte, 1024))
	}))
	defer srv.Close()

	c := New(Options{MaxBytes: 1024})
	c.httpc.Transport = srv.Client().Transport
	c.hostGuard = nil // bypass the host barrier for the loopback server

	res, err := c.Get(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("exactly-at-cap should succeed, got %v", err)
	}
	if len(res.Body) != 1024 {
		t.Errorf("body len = %d, want 1024", len(res.Body))
	}
}

func TestIsLoopbackHostAndClearnetBlocked(t *testing.T) {
	for _, h := range []string{"localhost", "127.0.0.1", "::1", "127.0.0.53"} {
		if !IsLoopbackHost(h) {
			t.Errorf("%q should be loopback", h)
		}
	}
	for _, h := range []string{"smtp.sendgrid.net", "8.8.8.8", "example.com", ""} {
		if IsLoopbackHost(h) {
			t.Errorf("%q should not be loopback", h)
		}
	}
	SetBlockClearnetEgress(true)
	if !ClearnetBlocked() {
		t.Error("ClearnetBlocked should be true after SetBlockClearnetEgress(true)")
	}
	SetBlockClearnetEgress(false)
	if ClearnetBlocked() {
		t.Error("ClearnetBlocked should be false after reset")
	}
}

func TestGuardedDefaultTransportCountsAndBlocks(t *testing.T) {
	SetBlockClearnetEgress(true)
	t.Cleanup(func() { SetBlockClearnetEgress(false) })
	before := BlockedClearnetCount()

	tr := GuardedDefaultTransport()
	_, err := tr.DialContext(context.Background(), "tcp", "api.openai.com:443")
	if err == nil {
		t.Fatal("clearnet dial must be refused in Tor mode")
	}
	if BlockedClearnetCount() != before+1 {
		t.Fatalf("blocked-attempt counter did not increment: before=%d after=%d", before, BlockedClearnetCount())
	}
	// Loopback still passes the guard (it will fail to connect, but not with the
	// clearnet-blocked error).
	if _, err := tr.DialContext(context.Background(), "tcp", "127.0.0.1:1"); err != nil && strings.Contains(err.Error(), "Tor mode") {
		t.Fatalf("loopback must not be blocked by the Tor guard: %v", err)
	}
}

// In Tor mode the host guard must refuse BEFORE any DNS lookup, so resolving a
// clearnet host never leaks the query to the system resolver (ADR-0141).
func TestHostGuardRefusesBeforeDNSInTorMode(t *testing.T) {
	SetBlockClearnetEgress(true)
	t.Cleanup(func() { SetBlockClearnetEgress(false) })
	before := BlockedClearnetCount()
	err := validatePublicHost(context.Background(), "example.com")
	if err == nil || !errors.Is(err, ErrBlockedAddress) {
		t.Fatalf("Tor mode must refuse the host, got %v", err)
	}
	if BlockedClearnetCount() != before+1 {
		t.Fatal("host-guard refusal should increment the tripwire counter")
	}
}

// With an opt-in Tor egress dialer installed, a clearnet dial in Tor mode is
// ROUTED through it (not blocked) and the SSRF pre-flight allows the host
// without a local DNS lookup (ADR-0143).
func TestTorEgressRoutesInsteadOfBlocking(t *testing.T) {
	SetBlockClearnetEgress(true)
	var routed string
	SetTorEgressDialer(func(_ context.Context, _, addr string) (net.Conn, error) {
		routed = addr
		return nil, nil // pretend the SOCKS dial succeeded
	})
	t.Cleanup(func() { SetBlockClearnetEgress(false); SetTorEgressDialer(nil) })

	if !TorEgressActive() {
		t.Fatal("TorEgressActive should be true when blocked + dialer set")
	}
	before := BlockedClearnetCount()
	tr := GuardedDefaultTransport()
	if _, err := tr.DialContext(context.Background(), "tcp", "api.openai.com:443"); err != nil {
		t.Fatalf("clearnet dial should route over Tor, got %v", err)
	}
	if routed != "api.openai.com:443" {
		t.Fatalf("dial should be routed through the Tor egress dialer, got %q", routed)
	}
	if BlockedClearnetCount() != before {
		t.Fatal("a routed dial must NOT increment the blocked-attempt counter")
	}
	// Pre-flight allows the host without resolving locally.
	if err := validatePublicHost(context.Background(), "api.openai.com"); err != nil {
		t.Fatalf("host guard should allow (route over Tor), got %v", err)
	}
}

// Post is under Get's guards: a private host is refused before any
// connection, and a scheme off the list is too.
func TestPostIsGuardedLikeGet(t *testing.T) {
	c := New(Options{})
	for _, u := range []string{"http://127.0.0.1/unsubscribe", "http://0.0.0.1/x", "http://10.0.0.1/x", "file:///etc/passwd"} {
		if _, err := c.Post(context.Background(), u, "application/x-www-form-urlencoded", []byte("a=b")); !errors.Is(err, ErrBlockedAddress) {
			t.Errorf("Post(%q): %v, want ErrBlockedAddress", u, err)
		}
	}
}
