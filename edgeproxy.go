// Package edgeproxy routes HTTP requests through an edge reverse proxy that
// exposes the `/any/<target-url>` endpoint (such as the ESA / EdgeOne
// edge-function proxy in github.com/xywf221/esa-proxy).
//
// It is an http.RoundTripper: outgoing requests to target URLs are rewritten
// to `http(s)://<proxy-host>/any/<target-url>` while the Host header and TLS
// SNI stay on the proxy host. The proxy is configured with an edge:// URL:
//
//	rt, err := edgeproxy.New("edge://proxy.esa.proce.top?ip=163.181.78.165")
//	client := &http.Client{Transport: rt}
//
// Pinning connections to a chosen edge IP (优选 IP) is done with the `ip`
// query parameter or WithIP, without changing the proxy hostname. Only one
// edge endpoint is supported; callers that want to pool multiple edge IPs
// should build their own pool of Transports.
//
// Note that the edge /any/ endpoint is an application-level HTTP reverse
// proxy, not a TCP tunnel (CONNECT/SOCKS5), so it cannot be plugged into
// http.Transport.Dial or http.Transport.Proxy; use this RoundTripper instead.
package edgeproxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultPrefix is the proxy path placed in front of the target URL.
const DefaultPrefix = "/any/"

type endpoint struct {
	host string
	port string
}

// Option configures a Transport created by New.
type Option func(*Transport) error

// DialContextFunc dials a TCP connection to the edge.
type DialContextFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Transport implements http.RoundTripper through an edge /any/ proxy.
// It is safe for concurrent use once created. Use New to create it.
type Transport struct {
	hostname   string
	port       string
	portInSpec bool
	hostHeader string
	scheme     string
	prefix     string
	endpoint   *endpoint
	base       url.URL

	dialer                *net.Dialer
	dialFunc              DialContextFunc
	responseHeaderTimeout time.Duration
	tlsConfig             *tls.Config
	tr                    *http.Transport
}

// New creates a Transport from an edge:// proxy spec.
//
// A proxy spec is a single URL string with the edge:// scheme:
//
//	edge://proxy.esa.proce.top                                       // proxy host via DNS, HTTPS
//	edge://proxy.esa.proce.top?ip=163.181.78.165                    // proxy host, pinned edge IP
//	edge://163.181.78.165/any?host=proxy.esa.proce.top&scheme=http  // edge IP, HTTP to edge
//	edge://proxy.esa.proce.top/custom/any                           // custom path prefix
//
// Supported query parameters: host overrides the Host header/SNI hostname
// (useful when the URL host is an edge IP), ip pins a single edge endpoint
// (IP or host, optional :port), prefix overrides the proxy path prefix, and
// scheme sets the scheme used to connect to the edge: "https" (the default)
// or "http". A URL path other than "/" is also used as the prefix. Unknown,
// duplicate, empty, or malformed parameters are rejected, and at most one
// edge endpoint may be specified (URL authority override or ip=).
//
// New requires the edge:// scheme; legacy/bare host formats are rejected.
// WithScheme overrides the scheme, and WithIP pins an edge endpoint when the
// spec does not already include one.
func New(raw string, opts ...Option) (*Transport, error) {
	spec, err := parseProxySpec(raw)
	if err != nil {
		return nil, err
	}

	t := &Transport{
		hostname:   spec.hostname,
		port:       spec.port,
		portInSpec: spec.hasPort,
		scheme:     spec.scheme,
		prefix:     spec.prefix,
		endpoint:   spec.endpoint,
		dialer: &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		},
	}

	for _, opt := range opts {
		if opt == nil {
			continue
		}
		if err := opt(t); err != nil {
			return nil, err
		}
	}

	if t.scheme != "http" && t.scheme != "https" {
		return nil, fmt.Errorf("edgeproxy: unsupported edge scheme %q (want http or https)", t.scheme)
	}
	t.hostHeader = joinHost(t.hostname, t.port)
	t.base = url.URL{Scheme: t.scheme, Host: t.hostHeader}

	tr := newBaseTransport()
	tr.Proxy = nil
	tr.DialContext = t.dialContext
	tr.DialTLSContext = nil
	tr.DisableCompression = true
	if t.responseHeaderTimeout > 0 {
		tr.ResponseHeaderTimeout = t.responseHeaderTimeout
	}
	if t.tlsConfig != nil {
		tr.TLSClientConfig = t.tlsConfig.Clone()
	}
	t.tr = tr

	return t, nil
}

// newBaseTransport returns an http.Transport seeded with the standard
// library defaults, without panicking if http.DefaultTransport was replaced
// by a non-*http.Transport value.
func newBaseTransport() *http.Transport {
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		return base.Clone()
	}
	return &http.Transport{
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// NewClient is shorthand for New followed by Transport.Client.
func NewClient(raw string, opts ...Option) (*http.Client, error) {
	t, err := New(raw, opts...)
	if err != nil {
		return nil, err
	}
	return t.Client(), nil
}

// Client returns an *http.Client whose Transport is t.
func (t *Transport) Client() *http.Client {
	return &http.Client{Transport: t}
}

// CloseIdleConnections closes idle connections held by the underlying
// transport. It is a no-op on a zero-value Transport.
func (t *Transport) CloseIdleConnections() {
	if t == nil || t.tr == nil {
		return
	}
	t.tr.CloseIdleConnections()
}

// WithScheme sets the scheme used to connect to the edge, overriding the
// proxy spec's scheme parameter: "https" (default) or "http". With "https"
// the proxy hostname is used for TLS SNI and certificate verification.
func WithScheme(scheme string) Option {
	return func(t *Transport) error {
		s := strings.ToLower(strings.TrimSpace(scheme))
		if s != "http" && s != "https" {
			return fmt.Errorf("edgeproxy: unsupported edge scheme %q (want http or https)", scheme)
		}
		t.scheme = s
		return nil
	}
}

// WithPort sets the port used to connect to the edge. It cannot be combined
// with a proxy spec that already contains a port (in the URL authority, the
// host parameter, or the ip endpoint) or with an endpoint that has a port.
func WithPort(port int) Option {
	return func(t *Transport) error {
		if t.portInSpec || (t.endpoint != nil && t.endpoint.port != "") {
			return errors.New("edgeproxy: WithPort cannot be used when a port is already specified")
		}
		if port < 1 || port > 65535 {
			return fmt.Errorf("edgeproxy: invalid port %d", port)
		}
		t.port = strconv.Itoa(port)
		return nil
	}
}

// WithIP pins connections to a single edge endpoint: an IP or host with an
// optional port, e.g. "163.181.78.165", "163.181.78.165:80",
// "2001:db8::1" or "[2001:db8::1]:443". When no port is given the port from
// the edge URL is used.
//
// WithIP errors if the proxy spec already specifies an edge endpoint (URL
// authority different from the Host hostname, or ip=) or if another WithIP
// was already applied. Multiple edge IPs are intentionally not supported;
// build a pool of Transports on the caller side.
//
// Without WithIP or a spec endpoint, the proxy host is resolved with normal DNS.
func WithIP(ip string) Option {
	return func(t *Transport) error {
		if t.endpoint != nil {
			return errors.New("edgeproxy: WithIP cannot be used when an edge endpoint is already specified")
		}
		ep, err := parseEndpoint(ip)
		if err != nil {
			return err
		}
		if ep.port != "" && t.port != "" {
			return errors.New("edgeproxy: WithIP with a port cannot be combined with another edge port")
		}
		t.endpoint = &ep
		return nil
	}
}

// WithPrefix overrides the proxy path prefix (default "/any/"). Leading and
// trailing slashes are added when missing; "/" is allowed as-is.
func WithPrefix(prefix string) Option {
	return func(t *Transport) error {
		p, err := normalizePrefix(prefix)
		if err != nil {
			return err
		}
		t.prefix = p
		return nil
	}
}

// WithConnectTimeout sets the per-attempt TCP connect timeout (default 5s).
func WithConnectTimeout(d time.Duration) Option {
	return func(t *Transport) error {
		if d < 0 {
			return errors.New("edgeproxy: connect timeout must not be negative")
		}
		t.dialer.Timeout = d
		return nil
	}
}

// WithDialer replaces the net.Dialer used to connect to the edge. The dialer
// is copied so later option changes do not mutate the caller's value.
func WithDialer(d *net.Dialer) Option {
	return func(t *Transport) error {
		if d == nil {
			return errors.New("edgeproxy: nil dialer")
		}
		dd := *d
		t.dialer = &dd
		return nil
	}
}

// WithDialContext replaces the dial function used to connect to the edge. It
// receives the final endpoint address, e.g. "163.181.78.165:80" when an edge
// IP is pinned, or the proxy host address otherwise. WithConnectTimeout and
// WithDialer do not apply once a dial function is set.
func WithDialContext(fn DialContextFunc) Option {
	return func(t *Transport) error {
		if fn == nil {
			return errors.New("edgeproxy: nil dial function")
		}
		t.dialFunc = fn
		return nil
	}
}

// WithResponseHeaderTimeout bounds the wait for the edge response headers.
// Zero (the default) means no limit.
func WithResponseHeaderTimeout(d time.Duration) Option {
	return func(t *Transport) error {
		if d < 0 {
			return errors.New("edgeproxy: response header timeout must not be negative")
		}
		t.responseHeaderTimeout = d
		return nil
	}
}

// WithTLSConfig replaces the TLS config used for HTTPS edge connections.
// The proxy hostname is still used for SNI when ServerName is empty.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(t *Transport) error {
		t.tlsConfig = cfg
		return nil
	}
}

// RoundTrip implements http.RoundTripper. It rewrites req to the edge /any/
// URL, keeping method, headers, body and context, and streams the response
// back without buffering.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t == nil || t.tr == nil {
		return nil, errors.New("edgeproxy: Transport must be created with New")
	}
	if req == nil || req.URL == nil {
		return nil, errors.New("edgeproxy: nil request or URL")
	}
	if req.URL.Host == "" {
		return nil, errors.New("edgeproxy: target URL has no host")
	}

	target := *req.URL
	target.Scheme = strings.ToLower(target.Scheme)
	if target.Scheme != "http" && target.Scheme != "https" {
		return nil, fmt.Errorf("edgeproxy: unsupported target scheme %q (only http and https)", req.URL.Scheme)
	}
	target.Fragment = ""

	edgeURL, err := url.Parse(t.base.String() + t.prefix + target.String())
	if err != nil {
		return nil, fmt.Errorf("edgeproxy: build edge URL for %s: %w", target.String(), err)
	}

	outReq := req.Clone(req.Context())
	outReq.URL = edgeURL
	outReq.Host = t.hostHeader
	outReq.RequestURI = ""

	resp, err := t.tr.RoundTrip(outReq)
	if err != nil {
		return nil, fmt.Errorf("edgeproxy: %s %s: %w", req.Method, target.String(), err)
	}
	// Report the original target URL so redirects and cookie jars work
	// against the real upstream instead of the edge URL.
	resp.Request = req
	return resp, nil
}

func (t *Transport) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if t.endpoint == nil {
		return t.dialOne(ctx, network, addr)
	}

	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = t.port
		if port == "" {
			if t.scheme == "https" {
				port = "443"
			} else {
				port = "80"
			}
		}
	}
	p := t.endpoint.port
	if p == "" {
		p = port
	}
	dest := net.JoinHostPort(t.endpoint.host, p)
	conn, err := t.dialOne(ctx, network, dest)
	if err != nil {
		return nil, fmt.Errorf("edgeproxy: dial %s: %w", dest, err)
	}
	return conn, nil
}

func (t *Transport) dialOne(ctx context.Context, network, addr string) (net.Conn, error) {
	if t.dialFunc != nil {
		return t.dialFunc(ctx, network, addr)
	}
	return t.dialer.DialContext(ctx, network, addr)
}

type parsedSpec struct {
	hostname string
	port     string
	hasPort  bool
	scheme   string
	prefix   string
	endpoint *endpoint
}

// parseProxySpec parses an edge:// URL spec (see New). It returns the
// Host/SNI host, path prefix and optional pinned edge endpoint.
func parseProxySpec(raw string) (parsedSpec, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedSpec{}, errors.New("edgeproxy: proxy spec is empty")
	}

	u, err := url.Parse(s)
	if err != nil {
		return parsedSpec{}, fmt.Errorf("edgeproxy: invalid proxy spec %q: %w", raw, err)
	}
	if !strings.EqualFold(u.Scheme, "edge") {
		return parsedSpec{}, fmt.Errorf("edgeproxy: proxy spec %q must use the edge:// scheme", raw)
	}
	if u.Opaque != "" || u.Host == "" {
		return parsedSpec{}, fmt.Errorf("edgeproxy: proxy spec %q must have the form edge://host[:port]", raw)
	}
	if u.User != nil {
		return parsedSpec{}, fmt.Errorf("edgeproxy: proxy spec %q must not contain userinfo", raw)
	}
	if u.Fragment != "" {
		return parsedSpec{}, fmt.Errorf("edgeproxy: proxy spec %q must not contain a fragment", raw)
	}

	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return parsedSpec{}, fmt.Errorf("edgeproxy: invalid query in proxy spec %q: %w", raw, err)
	}
	for key, values := range query {
		switch key {
		case "host", "ip", "prefix", "scheme":
			if len(values) != 1 {
				return parsedSpec{}, fmt.Errorf("edgeproxy: proxy spec parameter %q must appear once", key)
			}
		default:
			return parsedSpec{}, fmt.Errorf("edgeproxy: unknown proxy spec parameter %q", key)
		}
	}
	single := func(key string) (string, bool, error) {
		values, ok := query[key]
		if !ok {
			return "", false, nil
		}
		v := strings.TrimSpace(values[0])
		if v == "" {
			return "", false, fmt.Errorf("edgeproxy: proxy spec parameter %q must not be empty", key)
		}
		return v, true, nil
	}

	endpointHost, endpointPort, err := splitHost(u.Host)
	if err != nil {
		return parsedSpec{}, fmt.Errorf("edgeproxy: invalid proxy endpoint %q: %w", u.Host, err)
	}

	hostRaw, hasHost, err := single("host")
	if err != nil {
		return parsedSpec{}, err
	}
	if !hasHost {
		hostRaw = u.Host
	}
	hostname, port, err := splitHost(hostRaw)
	if err != nil {
		return parsedSpec{}, fmt.Errorf("edgeproxy: invalid host %q: %w", hostRaw, err)
	}

	prefix := DefaultPrefix
	prefixRaw, hasPrefix, err := single("prefix")
	if err != nil {
		return parsedSpec{}, err
	}
	if hasPrefix {
		prefix, err = normalizePrefix(prefixRaw)
		if err != nil {
			return parsedSpec{}, err
		}
	} else if pathPrefix := u.EscapedPath(); pathPrefix != "" && pathPrefix != "/" {
		prefix, err = normalizePrefix(pathPrefix)
		if err != nil {
			return parsedSpec{}, err
		}
	}

	scheme := "https"
	schemeRaw, hasScheme, err := single("scheme")
	if err != nil {
		return parsedSpec{}, err
	}
	if hasScheme {
		switch strings.ToLower(schemeRaw) {
		case "http":
			scheme = "http"
		case "https":
			scheme = "https"
		default:
			return parsedSpec{}, fmt.Errorf("edgeproxy: unsupported scheme %q (want http or https)", schemeRaw)
		}
	}

	// The URL authority is an edge endpoint override when it differs from the
	// Host header hostname (typically an IP literal paired with ?host=).
	var pinned *endpoint
	if !strings.EqualFold(endpointHost, hostname) {
		pinned = &endpoint{host: endpointHost, port: endpointPort}
	}
	ipRaw, hasIP, err := single("ip")
	if err != nil {
		return parsedSpec{}, err
	}
	if hasIP {
		if pinned != nil {
			return parsedSpec{}, errors.New("edgeproxy: proxy spec specifies more than one edge endpoint (URL host and ip=)")
		}
		ep, err := parseEndpoint(ipRaw)
		if err != nil {
			return parsedSpec{}, err
		}
		pinned = &ep
	}

	hasPort := port != ""
	if pinned != nil && pinned.port != "" {
		hasPort = true
	}
	return parsedSpec{
		hostname: hostname,
		port:     port,
		hasPort:  hasPort,
		scheme:   scheme,
		prefix:   prefix,
		endpoint: pinned,
	}, nil
}

func normalizePrefix(prefix string) (string, error) {
	p := strings.TrimSpace(prefix)
	if p == "" {
		return "", errors.New("edgeproxy: prefix must not be empty")
	}
	if strings.ContainsAny(p, "?#") {
		return "", fmt.Errorf("edgeproxy: invalid prefix %q", prefix)
	}
	if strings.IndexFunc(p, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return "", fmt.Errorf("edgeproxy: invalid prefix %q", prefix)
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if p != "/" && !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p, nil
}

func splitHost(raw string) (hostname, port string, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", errors.New("host is empty")
	}
	if strings.Contains(s, "://") {
		return "", "", fmt.Errorf("host %q must be host[:port] without a scheme", raw)
	}
	if strings.ContainsAny(s, "/?#@%\\,") ||
		strings.IndexFunc(s, func(r rune) bool { return r <= ' ' || r == 0x7f }) >= 0 {
		return "", "", fmt.Errorf("invalid host %q", raw)
	}

	if h, p, splitErr := net.SplitHostPort(s); splitErr == nil {
		if h == "" {
			return "", "", fmt.Errorf("missing host in %q", raw)
		}
		if err := validatePort(p); err != nil {
			return "", "", err
		}
		return h, p, nil
	}
	// Bracketed IPv6 without a port, e.g. "[::1]".
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		h := s[1 : len(s)-1]
		if net.ParseIP(h) == nil {
			return "", "", fmt.Errorf("invalid IP literal %q", raw)
		}
		return h, "", nil
	}
	// Bare IPv6, e.g. "2001:db8::1".
	if strings.Contains(s, ":") {
		if ip := net.ParseIP(s); ip != nil {
			return s, "", nil
		}
		return "", "", fmt.Errorf("invalid host %q (use [addr]:port for IPv6 with a port)", raw)
	}
	return s, "", nil
}

func parseEndpoint(raw string) (endpoint, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return endpoint{}, errors.New("edgeproxy: edge endpoint is empty")
	}
	if strings.Contains(s, "://") || strings.ContainsAny(s, "/?#@%\\,") {
		return endpoint{}, fmt.Errorf("edgeproxy: invalid edge endpoint %q (want ip or host[:port])", raw)
	}
	h, p, err := splitHost(s)
	if err != nil {
		return endpoint{}, fmt.Errorf("edgeproxy: invalid edge endpoint %q: %w", raw, err)
	}
	return endpoint{host: h, port: p}, nil
}

func joinHost(hostname, port string) string {
	h := hostname
	if strings.Contains(h, ":") {
		h = "[" + strings.Trim(h, "[]") + "]"
	}
	if port != "" {
		return h + ":" + port
	}
	return h
}

func validatePort(p string) error {
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("invalid port %q", p)
	}
	return nil
}
