// SPDX-License-Identifier: Apache-2.0

// Package safefetch is the single, SSRF-hardened HTTP fetcher used for every
// server-side outbound request that carries an operator- or author-influenced
// URL (embed resolution, remote-image import, oEmbed/OpenGraph metadata).
//
// It consolidates the SSRF guard previously expressed only as a transport in
// cmd/vayupress/middleware.go (ADR-0009) and adds the protections rich-media
// fetching needs (ADR-0070): a scheme allowlist, a hard response-size cap, a
// total-time budget, and per-redirect-hop re-validation so a public URL cannot
// redirect into the private network.
//
// The guard works by resolving the host and dialing a *validated* IP directly,
// which closes the DNS-rebinding / TOCTOU window between "resolve" and
// "connect" that a re-resolving dialer leaves open.
package safefetch

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Default limits. Callers may override via Options.
const (
	defaultMaxBytes = 16 << 20 // 16 MiB — generous for images, tiny for JSON.
	defaultTimeout  = 10 * time.Second
	maxRedirects    = 5
)

// ErrTooLarge is returned when a response body exceeds the configured cap.
var ErrTooLarge = errors.New("safefetch: response exceeds maximum size")

// ErrBlockedAddress is returned when a host resolves only to private/reserved
// addresses, or a redirect targets a disallowed scheme.
var ErrBlockedAddress = errors.New("safefetch: refusing to connect to blocked address")

// Options configures a Client. The zero value is usable via New(Options{}).
type Options struct {
	MaxBytes       int64         // hard cap on bytes read from the body (default 16 MiB)
	Timeout        time.Duration // total time budget for the request (default 10s)
	AllowedSchemes []string      // permitted URL schemes (default {"https","http"})
	UserAgent      string        // User-Agent header (default a VayuPress identifier)
}

// Client performs SSRF-safe HTTP GETs. It is safe for concurrent use.
type Client struct {
	httpc    *http.Client
	maxBytes int64
	schemes  map[string]bool
	ua       string
	// hostGuard is the pre-flight SSRF barrier applied to every request host.
	// It defaults to validatePublicHost. Tests that intentionally target a
	// loopback httptest server (to exercise body/size handling) set it to nil
	// alongside swapping httpc.Transport, the same way the dial-time guard is
	// bypassed. Production callers never touch it.
	hostGuard func(context.Context, string) error
}

// Result is a fetched response with its body already read (and size-capped).
type Result struct {
	Body        []byte
	ContentType string // raw Content-Type header value
	FinalURL    string // URL after any redirects
	Status      int
}

// New builds a Client from Options, applying defaults for any zero field.
func New(opts Options) *Client {
	if opts.MaxBytes <= 0 {
		opts.MaxBytes = defaultMaxBytes
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	if len(opts.AllowedSchemes) == 0 {
		opts.AllowedSchemes = []string{"https", "http"}
	}
	if opts.UserAgent == "" {
		opts.UserAgent = "VayuPress/safefetch (+https://vayupress.com)"
	}
	schemes := make(map[string]bool, len(opts.AllowedSchemes))
	for _, s := range opts.AllowedSchemes {
		schemes[strings.ToLower(s)] = true
	}

	c := &Client{maxBytes: opts.MaxBytes, schemes: schemes, ua: opts.UserAgent, hostGuard: validatePublicHost}
	c.httpc = &http.Client{
		Timeout:   opts.Timeout,
		Transport: c.transport(),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("safefetch: stopped after %d redirects", maxRedirects)
			}
			if !c.schemes[strings.ToLower(req.URL.Scheme)] {
				return fmt.Errorf("%w: redirect to disallowed scheme %q", ErrBlockedAddress, req.URL.Scheme)
			}
			return nil
		},
	}
	return c
}

// transport returns the SSRF-safe transport used by the GET Client. It is the
// strictest configuration (no allow-listed internal hosts): the pre-flight
// validatePublicHost guard already rejects loopback/private hosts before any
// connection, and the dialer re-enforces that against the pinned IP on every
// redirect hop.
func (c *Client) transport() *http.Transport {
	return SafeTransport(TransportOptions{})
}

// blockClearnetEgress, when true, makes every SafeTransport dial refuse any
// non-allowlisted (public) destination. This is the fail-closed anti-leak rule
// for a Tor Space (ADR-0141): safefetch is the DIRECT clearnet dialer (Proxy=nil,
// dials the resolved public IP), so in OnionMode a direct dial to any public host
// is a deanonymising leak — a webhook, image import, or embed unfurl would open a
// clearnet connection from the onion server's real IP. Loopback AllowHosts
// (a local Ollama, say) still work; anything that legitimately needs onion egress
// must use the Tor transport instead. This one flag centrally closes every
// current and future safefetch clearnet callsite in a Tor Space.
var blockClearnetEgress atomic.Bool

// SetBlockClearnetEgress toggles the Tor-Space anti-leak guard. The app sets it
// once at boot from config.Cfg.OnionMode.
func SetBlockClearnetEgress(block bool) { blockClearnetEgress.Store(block) }

// ClearnetBlocked reports whether the Tor-Space anti-leak guard is engaged, so
// non-HTTP callers that cannot use SafeTransport (e.g. the external SMTP relay)
// can refuse a clearnet connection themselves rather than leak the onion
// server's real IP (ADR-0141).
func ClearnetBlocked() bool { return blockClearnetEgress.Load() }

// blockedClearnetAttempts counts dials refused by the Tor-Space guard — a
// tripwire: in a correctly-behaving Tor Space it should stay at or near zero, so
// a rising count means some code path is trying to reach clearnet and being
// stopped (surfaced in the anonymity self-audit).
var blockedClearnetAttempts atomic.Int64

// BlockedClearnetCount returns how many clearnet dials the guard has refused.
func BlockedClearnetCount() int64 { return blockedClearnetAttempts.Load() }

// noteBlockedClearnet records one refused clearnet dial.
func noteBlockedClearnet() { blockedClearnetAttempts.Add(1) }

// torEgressDialer, when set, turns the Tor-Space guard from "refuse clearnet"
// into "route clearnet through Tor": an opt-in mode where outbound connections
// ride the operator's Tor SOCKS proxy instead of being blocked, so features keep
// working while the real IP stays hidden (ADR-0143). nil (the default) keeps the
// safe refuse-everything behaviour. The dialer MUST resolve remotely (SOCKS5
// remote DNS) so no lookup leaks locally.
var (
	torEgressMu     sync.RWMutex
	torEgressDialer func(ctx context.Context, network, addr string) (net.Conn, error)
)

// SetTorEgressDialer installs (or clears, with nil) the opt-in Tor egress route.
func SetTorEgressDialer(d func(ctx context.Context, network, addr string) (net.Conn, error)) {
	torEgressMu.Lock()
	torEgressDialer = d
	torEgressMu.Unlock()
}

// torEgress returns the installed Tor egress dialer, or nil.
func torEgress() func(ctx context.Context, network, addr string) (net.Conn, error) {
	torEgressMu.RLock()
	defer torEgressMu.RUnlock()
	return torEgressDialer
}

// TorEgressActive reports whether outbound clearnet is being ROUTED over Tor
// (opt-in) rather than blocked — surfaced in the anonymity self-audit.
func TorEgressActive() bool { return blockClearnetEgress.Load() && torEgress() != nil }

// GuardedDefaultTransport returns a clone of http.DefaultTransport whose dials
// refuse clearnet while the Tor-Space guard is engaged. The app installs it as
// http.DefaultTransport in OnionMode (belt-and-suspenders): even a caller that
// bypasses SafeTransport — http.DefaultClient, or a third-party library — then
// cannot dial a clearnet host from the onion server's real IP. Loopback passes.
func GuardedDefaultTransport() *http.Transport {
	base := http.DefaultTransport.(*http.Transport).Clone()
	inner := base.DialContext
	if inner == nil {
		d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		inner = d.DialContext
	}
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if blockClearnetEgress.Load() && !IsLoopbackHost(hostOnly(addr)) {
			if td := torEgress(); td != nil {
				return td(ctx, network, addr)
			}
			noteBlockedClearnet()
			return nil, fmt.Errorf("%w: clearnet egress is disabled in Tor mode", ErrBlockedAddress)
		}
		return inner(ctx, network, addr)
	}
	return base
}

// hostOnly returns the host part of a "host:port" (or the input unchanged).
func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// IsLoopbackHost reports whether host is a loopback destination (localhost or a
// loopback IP literal) that is safe to reach even in a Tor Space.
func IsLoopbackHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// TransportOptions configures SafeTransport.
type TransportOptions struct {
	// AllowHosts lists hostnames / IP literals that may resolve to a private or
	// reserved address. Use it only for trusted, operator-configured internal
	// services — e.g. a loopback Ollama endpoint. Matching is
	// exact and case-insensitive on the request host. Leave empty for the
	// strictest behaviour (refuse every private/reserved destination).
	AllowHosts []string
	// DialTimeout overrides the per-connection dial timeout (default 5s).
	DialTimeout time.Duration
	// EnableDoH turns on the last-resort DNS-over-HTTPS re-resolution. When
	// EVERY address the resolver offered fails to connect — the signature of a
	// provider blackholing one of GitHub's edges — the host is re-resolved
	// through a public DoH endpoint and those (equally validated) addresses are
	// raced. It is opt-in per transport: update checks and downloads opt in,
	// embed/webhook fetches keep the narrower behaviour. Never active in a Tor
	// Space (the DoH query itself is clearnet) and refused when the operator
	// set VAYU_DNS_FALLBACK=off.
	EnableDoH bool
}

// SafeTransport returns an *http.Transport suitable for an arbitrary-method
// http.Client (POST webhooks, update downloads, internal service calls) that
// still enforces the SSRF guard: it resolves the host, refuses
// private/reserved destinations (except AllowHosts), pins the validated IP at
// dial time to close the DNS-rebinding / TOCTOU window, and never honours an
// environment proxy.
//
// This is the single source of truth for the server-side outbound dialer — it
// replaces the weaker, re-resolving transport that previously lived in
// cmd/vayupress/middleware.go (ADR-0009).
func SafeTransport(opts TransportOptions) *http.Transport {
	allow := make(map[string]bool, len(opts.AllowHosts))
	for _, h := range opts.AllowHosts {
		allow[strings.ToLower(strings.TrimSpace(h))] = true
	}
	dt := opts.DialTimeout
	if dt <= 0 {
		dt = 5 * time.Second
	}
	base := &net.Dialer{Timeout: dt, KeepAlive: 30 * time.Second}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		// Trusted internal service (e.g. localhost Ollama): dial as
		// given, without the public-IP requirement.
		if allow[strings.ToLower(host)] {
			return base.DialContext(ctx, network, addr)
		}
		// Tor-Space anti-leak (ADR-0141): a direct dial to any non-allowlisted host
		// leaks the onion server's real IP. Route it over Tor when opt-in egress is
		// on (ADR-0143), else fail closed and record the tripwire.
		if blockClearnetEgress.Load() {
			if td := torEgress(); td != nil {
				return td(ctx, network, addr)
			}
			noteBlockedClearnet()
			return nil, fmt.Errorf("%w: clearnet egress is disabled in Tor mode", ErrBlockedAddress)
		}
		ips, err := resolveIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		// Race every public address the resolver offered (Happy-Eyeballs style,
		// v6 first per RFC 8305) instead of only the first one. A provider or
		// GitHub edge blackholing ONE address used to fail the whole request —
		// the reported "dial tcp 140.82.x.x:443: i/o timeout" class.
		conn, derr := dialRacing(ctx, base, publicIPs(ips), port)
		if derr == nil {
			return conn, nil
		}
		// Last resort for opted-in transports (update checks/downloads): the
		// system resolver's answer may itself be the problem — a stale or
		// region-poisoned record pinning every lookup to a dead edge. Re-resolve
		// through a public DoH endpoint and race those addresses through the
		// same validation. Everything below stays fail-closed: the Tor guard and
		// the operator's VAYU_DNS_FALLBACK=off both refuse here, and whatever
		// comes back is still private-range-checked and pinned at dial time.
		if opts.EnableDoH && dohPermitted() {
			if alt, lerr := dohLookupIPs(ctx, host); lerr == nil && len(alt) > 0 {
				if c2, e2 := dialRacing(ctx, base, alt, port); e2 == nil {
					noteDoHDial(host)
					return c2, nil
				}
			}
		}
		return nil, derr
	}
	return &http.Transport{
		Proxy:                 nil, // never honour a proxy for guarded fetches
		DialContext:           dial,
		DialTLSContext:        nil,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

// IsPrivateOrReservedIP reports whether ip must never be the target of a
// server-side outbound connection: loopback, link-local, multicast, unspecified,
// RFC1918/ULA private, 0.0.0.0/8, cloud metadata endpoints, CGNAT, documentation
// and benchmarking ranges, Class-E and other special-purpose ranges. IPv4
// addresses embedded in IPv4-mapped, NAT64 or 6to4 IPv6 forms take the IPv4
// decision. Exported so callers share one definition rather than maintaining
// drift-prone copies. A nil IP is treated as blocked.
func IsPrivateOrReservedIP(ip net.IP) bool { return isPrivateOrReservedIP(ip) }

// Get fetches rawURL with the SSRF guard, scheme allowlist, size cap, and time
// budget applied. The returned Result.Body is at most MaxBytes long.
func (c *Client) Get(ctx context.Context, rawURL string) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return c.do(req)
}

// Post sends body to rawURL as contentType, under every guard Get has: the
// scheme allowlist, the public-host pre-flight, the pinned dial and the size
// cap on the answer. A redirect is followed as net/http follows one (a GET
// after 301/302/303, the same POST after 307/308), and every hop is dialled
// through the same guarded transport.
func (c *Client) Post(ctx context.Context, rawURL, contentType string, body []byte) (*Result, error) {
	return c.PostWith(ctx, rawURL, contentType, body, nil)
}

// PostWith is Post with extra request headers (a signature over the body).
func (c *Client) PostWith(ctx context.Context, rawURL, contentType string, body []byte, header http.Header) (*Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for k, vs := range header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("Content-Type", contentType)
	return c.do(req)
}

func (c *Client) do(req *http.Request) (*Result, error) {
	if !c.schemes[strings.ToLower(req.URL.Scheme)] {
		return nil, fmt.Errorf("%w: scheme %q not allowed", ErrBlockedAddress, req.URL.Scheme)
	}
	// Pre-flight SSRF barrier: resolve the request host and reject it unless it
	// has at least one public address (and no IP-literal host that is itself
	// private/reserved). This fails fast — before any connection is opened — and
	// is the validation the dial-time guard then re-enforces against the *pinned*
	// IP on every redirect hop (closing the DNS-rebind window). Validating here
	// makes the host an allow-checked value rather than raw, untrusted input.
	if c.hostGuard != nil {
		if err := c.hostGuard(req.Context(), req.URL.Hostname()); err != nil {
			return nil, err
		}
	}
	req.Header.Set("User-Agent", c.ua)
	req.Header.Set("Accept-Encoding", "identity") // size cap must apply to real bytes

	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	// Read one byte past the cap so we can distinguish "exactly at cap" from
	// "over cap" and reject the latter rather than silently truncating.
	limited := io.LimitReader(resp.Body, c.maxBytes+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > c.maxBytes {
		return nil, ErrTooLarge
	}
	return &Result{
		Body:        body,
		ContentType: resp.Header.Get("Content-Type"),
		FinalURL:    resp.Request.URL.String(),
		Status:      resp.StatusCode,
	}, nil
}

// validatePublicHost resolves host and returns nil only when it maps to at
// least one public, non-reserved address. An empty host, an IP-literal host
// that is private/reserved, a resolution failure, or a host that resolves to
// only private/reserved addresses all return ErrBlockedAddress. This is a
// fail-fast pre-flight guard; the authoritative, rebind-safe check still runs
// in the transport dialer against the pinned IP.
func validatePublicHost(ctx context.Context, host string) error {
	if host == "" {
		return fmt.Errorf("%w: empty host", ErrBlockedAddress)
	}
	// Tor Space: do not resolve a clearnet host locally. Blocking-mode refuses
	// BEFORE any DNS lookup, so the query — and the intent to contact the host —
	// never leaks to the system resolver (ADR-0141, DNS-leak). Opt-in Tor-egress
	// mode instead ALLOWS the host without local resolution: Tor resolves it
	// remotely (no leak), and a Tor exit cannot reach our LAN, so the SSRF check
	// this pre-flight performs is unnecessary there (ADR-0143). Loopback needs no
	// resolution either way.
	if blockClearnetEgress.Load() && !IsLoopbackHost(host) {
		if torEgress() != nil {
			return nil
		}
		noteBlockedClearnet()
		return fmt.Errorf("%w: clearnet egress is disabled in Tor mode", ErrBlockedAddress)
	}
	// IP-literal host: validate directly without a DNS lookup.
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateOrReservedIP(ip) {
			return fmt.Errorf("%w: host %q is private/reserved", ErrBlockedAddress, host)
		}
		return nil
	}
	ips, err := resolveIPAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("%w: cannot resolve host %q: %v", ErrBlockedAddress, host, err)
	}
	for _, ipa := range ips {
		if !isPrivateOrReservedIP(ipa.IP) {
			return nil // at least one public address — allowed
		}
	}
	return fmt.Errorf("%w: host %q has no public address", ErrBlockedAddress, host)
}

// blockedV4 is the complete IPv4 side of the policy rather than a supplement to
// net.IP's convenience methods. Those methods miss 0.0.0.0/8 ("this network",
// RFC 1122) entirely: 0.0.0.1 and 0.1.2.3 pass IsLoopback and IsPrivate, yet on
// Linux connect to the local host. The table also covers documentation ranges
// that have no public destination, so a URL cannot use one as a scanner target.
var blockedV4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // "this network" (RFC 1122)
	netip.MustParsePrefix("10.0.0.0/8"),      // private-use (RFC 1918)
	netip.MustParsePrefix("100.64.0.0/10"),   // shared address space; includes 100.100.100.200 metadata
	netip.MustParsePrefix("127.0.0.0/8"),     // loopback (RFC 1122)
	netip.MustParsePrefix("169.254.0.0/16"),  // link-local; includes 169.254.169.254 metadata
	netip.MustParsePrefix("172.16.0.0/12"),   // private-use (RFC 1918)
	netip.MustParsePrefix("192.0.0.0/24"),    // IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // documentation (TEST-NET-1)
	netip.MustParsePrefix("192.88.99.0/24"),  // deprecated 6to4 relay anycast
	netip.MustParsePrefix("192.168.0.0/16"),  // private-use (RFC 1918)
	netip.MustParsePrefix("198.18.0.0/15"),   // benchmarking (RFC 2544)
	netip.MustParsePrefix("198.51.100.0/24"), // documentation (TEST-NET-2)
	netip.MustParsePrefix("203.0.113.0/24"),  // documentation (TEST-NET-3)
	netip.MustParsePrefix("224.0.0.0/4"),     // multicast
	netip.MustParsePrefix("240.0.0.0/4"),     // reserved / Class E
}

// blockedV6 holds non-public IPv6 ranges with no ordinary web role. IPv4-mapped
// addresses are unmapped first; NAT64 and 6to4 are checked below because their
// decision depends on the IPv4 address they embed.
var blockedV6 = []netip.Prefix{
	netip.MustParsePrefix("::/96"),          // deprecated IPv4-compatible
	netip.MustParsePrefix("64:ff9b:1::/48"), // local-use IPv4 translation (RFC 8215)
	netip.MustParsePrefix("100::/64"),       // discard-only (RFC 6666)
	netip.MustParsePrefix("100:0:0:1::/64"), // dummy prefix (RFC 9780)
	netip.MustParsePrefix("2001::/23"),      // IETF protocol assignments, incl. Teredo
	netip.MustParsePrefix("2001:db8::/32"),  // documentation
	netip.MustParsePrefix("3fff::/20"),      // documentation (RFC 9637)
	netip.MustParsePrefix("5f00::/16"),      // SRv6 SIDs (RFC 9602)
	netip.MustParsePrefix("fc00::/7"),       // unique-local
	netip.MustParsePrefix("fe80::/10"),      // link-local
	netip.MustParsePrefix("fec0::/10"),      // deprecated site-local
	netip.MustParsePrefix("ff00::/8"),       // multicast
}

var nat64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
var sixToFour = netip.MustParsePrefix("2002::/16")

// isPrivateOrReservedIP reports whether ip is one we must never connect to from
// a guarded fetch. A nil or malformed IP is blocked. IPv4-mapped addresses take
// the IPv4 decision; NAT64 and 6to4 take the decision of the IPv4 they embed.
func isPrivateOrReservedIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return blockedAddr(addr)
}

func blockedAddr(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return inPrefixes(blockedV4, addr)
	}
	if inPrefixes(blockedV6, addr) {
		return true
	}
	a := addr.As16()
	switch {
	case nat64WellKnown.Contains(addr):
		// NAT64 (RFC 6052): the final four bytes are the IPv4 destination.
		return blockedAddr(netip.AddrFrom4([4]byte{a[12], a[13], a[14], a[15]}))
	case sixToFour.Contains(addr):
		// 6to4 (RFC 3056): bytes 2..5 carry the IPv4 destination.
		return blockedAddr(netip.AddrFrom4([4]byte{a[2], a[3], a[4], a[5]}))
	}
	return false
}

func inPrefixes(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}
