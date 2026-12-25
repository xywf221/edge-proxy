// Command edge-proxy-server is a local HTTP forward proxy backed by an edge
// /any/ endpoint through github.com/xywf221/edge-proxy.
//
// Plain HTTP requests in absolute-form are forwarded through the edge proxy.
// CONNECT is not supported because the edge /any/ endpoint is an
// application-level HTTP reverse proxy, not a TCP tunnel.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/xywf221/edge-proxy"
)

const (
	defaultListen    = "127.0.0.1:8080"
	defaultProxySpec = "edge://proxy.esa.proce.top"

	connectUnsupported = "edge-proxy-server: CONNECT is not supported; " +
		"the edge /any/ endpoint is an HTTP reverse proxy, not a TCP tunnel"
)

var hopByHopHeaders = [...]string{
	"Connection",
	"Proxy-Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

const usageText = `edge-proxy-server: local HTTP forward proxy backed by an edge /any/ endpoint.

Configure clients to use this address as their HTTP proxy for plain http:// URLs:
  curl -x http://127.0.0.1:8080 http://example.com/
  HTTP_PROXY=http://127.0.0.1:8080 curl http://example.com/

HTTPS through CONNECT is not supported: the edge /any/ endpoint is an HTTP
reverse proxy, not a TCP tunnel.
`

func main() {
	listen := flag.String("listen", defaultListen, "local address for the HTTP proxy to listen on")
	proxySpec := flag.String("proxy", defaultProxySpec, "edge:// proxy spec passed to edgeproxy.New")
	insecure := flag.Bool("insecure", false, "skip TLS certificate verification when connecting to the edge with https")
	verbose := flag.Bool("v", false, "log every proxied request")
	flag.Parse()

	logger := log.New(os.Stderr, "edge-proxy-server: ", log.LstdFlags)

	var opts []edgeproxy.Option
	if *insecure {
		opts = append(opts, edgeproxy.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
	}
	rt, err := edgeproxy.New(*proxySpec, opts...)
	if err != nil {
		logger.Fatalf("invalid -proxy %q: %v", *proxySpec, err)
	}
	defer rt.CloseIdleConnections()

	srv := &http.Server{
		Addr:              *listen,
		Handler:           newProxyHandler(rt, logger, *verbose),
		ReadHeaderTimeout: 10 * time.Second,
		// No ReadTimeout/WriteTimeout: request and response bodies may stream
		// for a long time.
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	logger.Printf("listening on http://%s (edge proxy %s)", *listen, *proxySpec)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Fatalf("serve: %v", err)
		}
	case <-ctx.Done():
		stop()
		logger.Printf("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Printf("graceful shutdown: %v", err)
			_ = srv.Close()
		}
	}
}

type proxyHandler struct {
	transport http.RoundTripper
	logger    *log.Logger
	verbose   bool
}

func newProxyHandler(transport http.RoundTripper, logger *log.Logger, verbose bool) http.Handler {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &proxyHandler{transport: transport, logger: logger, verbose: verbose}
}

func (h *proxyHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		http.Error(w, connectUnsupported, http.StatusNotImplemented)
		return
	}
	if r.URL == nil || r.URL.Scheme == "" || r.URL.Host == "" {
		h.serveLocal(w, r)
		return
	}
	switch strings.ToLower(r.URL.Scheme) {
	case "http", "https":
	default:
		http.Error(w, fmt.Sprintf("edge-proxy-server: unsupported target scheme %q", r.URL.Scheme), http.StatusBadRequest)
		return
	}
	h.forward(w, r)
}

// serveLocal handles direct (origin-form) browser/health requests that are
// not proxy requests.
func (h *proxyHandler) serveLocal(w http.ResponseWriter, r *http.Request) {
	path := ""
	if r.URL != nil {
		path = r.URL.Path
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		switch path {
		case "/healthz":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "ok\n")
			}
			return
		case "/":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, usageText)
			}
			return
		}
	}
	http.Error(w, "edge-proxy-server: expected an absolute-form HTTP proxy request (or CONNECT)", http.StatusBadRequest)
}

func (h *proxyHandler) forward(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	target := r.URL.Redacted()

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.TransferEncoding = nil
	outReq.Trailer = nil
	outReq.Close = false
	if outReq.Header == nil {
		outReq.Header = make(http.Header)
	}
	removeHopByHopHeaders(outReq.Header)

	resp, err := h.transport.RoundTrip(outReq)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		h.logger.Printf("%s %s: %v", r.Method, target, err)
		http.Error(w, "edge-proxy-server: upstream request failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	dst := w.Header()
	for name, values := range resp.Header {
		for _, value := range values {
			dst.Add(name, value)
		}
	}
	removeHopByHopHeaders(dst)
	w.WriteHeader(resp.StatusCode)

	rc := http.NewResponseController(w)
	if _, err := io.Copy(flushWriter{w: w, rc: rc}, resp.Body); err != nil && r.Context().Err() == nil {
		h.logger.Printf("%s %s: stream response: %v", r.Method, target, err)
	}
	if h.verbose {
		h.logger.Printf("%s %s -> %d (%s)", r.Method, target, resp.StatusCode, time.Since(start).Round(time.Millisecond))
	}
}

type flushWriter struct {
	w  io.Writer
	rc *http.ResponseController
}

func (fw flushWriter) Write(p []byte) (int, error) {
	n, err := fw.w.Write(p)
	if n > 0 {
		_ = fw.rc.Flush()
	}
	return n, err
}

func removeHopByHopHeaders(h http.Header) {
	for _, value := range h.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if name := strings.TrimSpace(token); name != "" {
				h.Del(name)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		h.Del(name)
	}
}
