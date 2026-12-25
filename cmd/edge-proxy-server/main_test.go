package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xywf221/edge-proxy"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newTestProxy starts a fake edge /any/ server and a local edge-proxy-server
// handler wired to it through edgeproxy.WithIPs.
func newTestProxy(t *testing.T, edge http.Handler, verbose bool) *httptest.Server {
	t.Helper()

	edgeSrv := httptest.NewServer(edge)
	t.Cleanup(edgeSrv.Close)

	port := strconv.Itoa(edgeSrv.Listener.Addr().(*net.TCPAddr).Port)
	rt, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithIPs("127.0.0.1:"+port),
	)
	if err != nil {
		t.Fatal(err)
	}

	proxySrv := httptest.NewServer(newProxyHandler(rt, log.New(io.Discard, "", 0), verbose))
	t.Cleanup(func() {
		proxySrv.Close()
		rt.CloseIdleConnections()
	})
	return proxySrv
}

func proxyClient(t *testing.T, proxySrv *httptest.Server) *http.Client {
	t.Helper()
	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy:              http.ProxyURL(proxyURL),
			DisableCompression: true,
		},
	}
}

func TestForwardHTTP(t *testing.T) {
	var mu sync.Mutex
	var gotHost, gotURI, gotMethod, gotHeader, gotBody string
	edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotHost = r.Host
		gotURI = r.RequestURI
		gotMethod = r.Method
		gotHeader = r.Header.Get("X-Test")
		gotBody = string(body)
		mu.Unlock()
		w.Header().Set("X-Edge", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("proxied"))
	})
	proxySrv := newTestProxy(t, edge, false)

	req, err := http.NewRequest(http.MethodPost, "http://target.example/path?q=1", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test", "kept")
	resp, err := proxyClient(t, proxySrv).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Edge"); got != "yes" {
		t.Errorf("X-Edge = %q, want yes", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "proxied" {
		t.Errorf("body = %q, want proxied", body)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHost != "proxy.esa.proce.top" {
		t.Errorf("edge Host = %q, want proxy.esa.proce.top", gotHost)
	}
	if gotURI != "/any/http://target.example/path?q=1" {
		t.Errorf("edge RequestURI = %q", gotURI)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("edge Method = %q, want POST", gotMethod)
	}
	if gotHeader != "kept" {
		t.Errorf("edge X-Test = %q, want kept", gotHeader)
	}
	if gotBody != "payload" {
		t.Errorf("edge body = %q, want payload", gotBody)
	}
}

func TestHopByHopHeadersFiltered(t *testing.T) {
	var mu sync.Mutex
	var got http.Header
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		got = r.Header.Clone()
		mu.Unlock()
		return &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Connection":       {"X-Edge-Hop"},
				"X-Edge-Hop":       {"secret"},
				"Proxy-Connection": {"keep-alive"},
				"Keep-Alive":       {"timeout=5"},
				"X-Keep":           {"yes"},
			},
			Body:    io.NopCloser(strings.NewReader("ok")),
			Request: r,
		}, nil
	})
	handler := newProxyHandler(rt, nil, false)

	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	req.Header.Set("Connection", "X-Hop")
	req.Header.Set("X-Hop", "secret")
	req.Header.Set("Proxy-Connection", "keep-alive")
	req.Header.Set("Proxy-Authorization", "Basic abc")
	req.Header.Set("X-Keep", "yes")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	res := rec.Result()
	defer res.Body.Close()

	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	if body, _ := io.ReadAll(res.Body); string(body) != "ok" {
		t.Errorf("body = %q, want ok", body)
	}

	for _, name := range []string{"Connection", "X-Hop", "Proxy-Connection", "Proxy-Authorization"} {
		if v := got.Get(name); v != "" {
			t.Errorf("request header %s = %q, want removed", name, v)
		}
	}
	if got.Get("X-Keep") != "yes" {
		t.Errorf("request X-Keep = %q, want yes", got.Get("X-Keep"))
	}
	for _, name := range []string{"Connection", "X-Edge-Hop", "Proxy-Connection", "Keep-Alive"} {
		if v := res.Header.Get(name); v != "" {
			t.Errorf("response header %s = %q, want removed", name, v)
		}
	}
	if res.Header.Get("X-Keep") != "yes" {
		t.Errorf("response X-Keep = %q, want yes", res.Header.Get("X-Keep"))
	}
}

func TestResponseStreaming(t *testing.T) {
	release := make(chan struct{})
	edge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("edge ResponseWriter is not a Flusher")
			return
		}
		_, _ = w.Write([]byte("first"))
		flusher.Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("second"))
	})
	proxySrv := newTestProxy(t, edge, false)

	resp, err := proxyClient(t, proxySrv).Get("http://example.com/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	buf := make([]byte, len("first"))
	readCh := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(resp.Body, buf)
		readCh <- err
	}()

	select {
	case err := <-readCh:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("first chunk not received while edge was still streaming (response appears buffered)")
	}
	if string(buf) != "first" {
		t.Fatalf("first chunk = %q, want first", buf)
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != "second" {
		t.Errorf("rest = %q, want second", rest)
	}
}

func TestCONNECTUnsupported(t *testing.T) {
	proxySrv := newTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("edge must not be called for CONNECT")
	}), false)

	conn, err := net.Dial("tcp", proxySrv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com:443\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501", resp.StatusCode)
	}
	if !strings.Contains(string(body), "CONNECT is not supported") {
		t.Errorf("body = %q, want CONNECT limitation", body)
	}
}

func TestLocalEndpoints(t *testing.T) {
	proxySrv := newTestProxy(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("edge must not be called for local endpoints")
	}), false)
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}

	tests := []struct {
		path       string
		wantStatus int
		wantBody   string
	}{
		{"/healthz", http.StatusOK, "ok\n"},
		{"/", http.StatusOK, "local HTTP forward proxy"},
		{"/missing", http.StatusBadRequest, "expected an absolute-form HTTP proxy request"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			resp, err := client.Get(proxySrv.URL + tt.path)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if !strings.Contains(string(body), tt.wantBody) {
				t.Errorf("body = %q, want it to contain %q", body, tt.wantBody)
			}
		})
	}
}

func TestUpstreamFailure(t *testing.T) {
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("boom")
	})
	handler := newProxyHandler(rt, nil, false)
	req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	res := rec.Result()
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", res.StatusCode)
	}
	if !strings.Contains(string(body), "upstream request failed") {
		t.Errorf("body = %q, want upstream failure message", body)
	}
}

func TestUnsupportedTargetScheme(t *testing.T) {
	rt := roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Error("transport must not be called for unsupported schemes")
		return nil, errors.New("unreachable")
	})
	handler := newProxyHandler(rt, nil, false)
	req := httptest.NewRequest(http.MethodGet, "ftp://example.com/file", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestRemoveHopByHopHeaders(t *testing.T) {
	h := http.Header{
		"Connection":          {"X-Hop, keep-alive"},
		"X-Hop":               {"secret"},
		"Keep-Alive":          {"timeout=5"},
		"Proxy-Connection":    {"keep-alive"},
		"Proxy-Authorization": {"Basic abc"},
		"X-Keep":              {"yes"},
	}
	removeHopByHopHeaders(h)
	for _, name := range []string{"Connection", "X-Hop", "Keep-Alive", "Proxy-Connection", "Proxy-Authorization"} {
		if v := h.Get(name); v != "" {
			t.Errorf("%s = %q, want removed", name, v)
		}
	}
	if h.Get("X-Keep") != "yes" {
		t.Errorf("X-Keep = %q, want yes", h.Get("X-Keep"))
	}
}
