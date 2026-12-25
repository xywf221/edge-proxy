package edgeproxy_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xywf221/edge-proxy"
)

func serverPort(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	addr, ok := srv.Listener.Addr().(*net.TCPAddr)
	if !ok {
		t.Fatalf("unexpected listener address %T", srv.Listener.Addr())
	}
	return strconv.Itoa(addr.Port)
}

func closedPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func TestRoundTripRewritesToAny(t *testing.T) {
	var mu sync.Mutex
	var gotHost, gotRequestURI, gotMethod, gotHeader, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotHost = r.Host
		gotRequestURI = r.RequestURI
		gotMethod = r.Method
		gotHeader = r.Header.Get("X-Test")
		gotBody = string(body)
		mu.Unlock()
		w.Header().Set("X-From-Edge", "yes")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("edge-response"))
	}))
	defer srv.Close()

	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
	)
	if err != nil {
		t.Fatal(err)
	}

	req, err := http.NewRequest(http.MethodPost, "https://example.com/a%20b/c?x=1&y=%2B#frag", strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test", "kept")
	req.Host = "should-be-overridden"

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("status = %d, want 201", resp.StatusCode)
	}
	if got := resp.Header.Get("X-From-Edge"); got != "yes" {
		t.Fatalf("response header X-From-Edge = %q", got)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "edge-response" {
		t.Fatalf("body = %q", body)
	}
	if resp.Request != req {
		t.Fatalf("resp.Request should be the original request")
	}

	mu.Lock()
	defer mu.Unlock()
	if gotHost != "proxy.esa.proce.top" {
		t.Errorf("Host = %q, want proxy.esa.proce.top", gotHost)
	}
	if gotRequestURI != "/any/https://example.com/a%20b/c?x=1&y=%2B" {
		t.Errorf("RequestURI = %q", gotRequestURI)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("Method = %q", gotMethod)
	}
	if gotHeader != "kept" {
		t.Errorf("X-Test = %q", gotHeader)
	}
	if gotBody != "payload" {
		t.Errorf("body = %q", gotBody)
	}
}

func TestTargetURLEncoding(t *testing.T) {
	tests := []struct {
		target string
		want   string
	}{
		{"https://example.com/", "/any/https://example.com/"},
		{"https://example.com", "/any/https://example.com"},
		{"https://example.com/path?q=1", "/any/https://example.com/path?q=1"},
		{"https://example.com/a%20b?x=%2B", "/any/https://example.com/a%20b?x=%2B"},
		{"http://example.com/a%2Fb", "/any/http://example.com/a%2Fb"},
		{"https://example.com/a//b", "/any/https://example.com/a//b"},
		{"https://example.com/path#frag", "/any/https://example.com/path"},
		{"HTTPS://example.com/upper", "/any/https://example.com/upper"},
	}

	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			var gotURI string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotURI = r.RequestURI
				_, _ = w.Write([]byte("ok"))
			}))
			defer srv.Close()

			tr, err := edgeproxy.New("edge://proxy.test?scheme=http",
				edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
			)
			if err != nil {
				t.Fatal(err)
			}
			req, err := http.NewRequest(http.MethodGet, tt.target, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if gotURI != tt.want {
				t.Errorf("RequestURI = %q, want %q", gotURI, tt.want)
			}
		})
	}
}

func TestNoIPsUsesNormalDial(t *testing.T) {
	var gotHost, gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotURI = r.RequestURI
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	host := srv.Listener.Addr().String()
	tr, err := edgeproxy.New("edge://" + host + "?scheme=http")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if gotHost != host {
		t.Errorf("Host = %q, want %q", gotHost, host)
	}
	if gotURI != "/any/https://example.com/" {
		t.Errorf("RequestURI = %q", gotURI)
	}
}

func TestHTTPSKeepsSNIAndHost(t *testing.T) {
	sniCh := make(chan string, 4)
	var gotHost, gotURI string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotURI = r.RequestURI
		_, _ = w.Write([]byte("tls-ok"))
	})

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case sniCh <- chi.ServerName:
			default:
			}
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithScheme("https"),
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
		edgeproxy.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "tls-ok" {
		t.Fatalf("body = %q", body)
	}
	if gotHost != "proxy.esa.proce.top" {
		t.Errorf("Host = %q", gotHost)
	}
	if gotURI != "/any/https://example.com/" {
		t.Errorf("RequestURI = %q", gotURI)
	}
	select {
	case sni := <-sniCh:
		if sni != "proxy.esa.proce.top" {
			t.Errorf("SNI = %q, want proxy.esa.proce.top", sni)
		}
	default:
		t.Error("no ClientHello captured")
	}
}

func TestCustomPrefix(t *testing.T) {
	var gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tr, err := edgeproxy.New("edge://proxy.test?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
		edgeproxy.WithPrefix("proxy/any"),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if gotURI != "/proxy/any/https://example.com/" {
		t.Errorf("RequestURI = %q", gotURI)
	}
}

func TestResponseStreaming(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("ResponseWriter is not a Flusher")
			return
		}
		_, _ = w.Write([]byte("first"))
		flusher.Flush()
		<-release
		_, _ = w.Write([]byte("second"))
	}))
	defer srv.Close()

	tr, err := edgeproxy.New("edge://stream.test?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/stream")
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
		t.Fatal("first chunk not received while upstream was still streaming (response appears buffered)")
	}
	if string(buf) != "first" {
		t.Fatalf("first chunk = %q", buf)
	}
	close(release)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != "second" {
		t.Fatalf("rest = %q", rest)
	}
}

func TestClientFollowsRedirectsThroughEdge(t *testing.T) {
	var mu sync.Mutex
	var uris []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		uris = append(uris, r.RequestURI)
		mu.Unlock()
		if r.RequestURI == "/any/https://example.com/start" {
			http.Redirect(w, r, "https://example.com/next?q=1", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("done"))
	}))
	defer srv.Close()

	client, err := edgeproxy.NewClient("edge://proxy.test?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get("https://example.com/start")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "done" {
		t.Fatalf("body = %q", body)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/any/https://example.com/start", "/any/https://example.com/next?q=1"}
	if len(uris) != len(want) {
		t.Fatalf("requests = %v, want %v", uris, want)
	}
	for i := range want {
		if uris[i] != want[i] {
			t.Errorf("request %d = %q, want %q", i, uris[i], want[i])
		}
	}
}

func TestConcurrentRequests(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(r.RequestURI))
	}))
	defer srv.Close()

	tr, err := edgeproxy.New("edge://proxy.test?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
	)
	if err != nil {
		t.Fatal(err)
	}
	client := tr.Client()
	defer tr.CloseIdleConnections()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			target := "https://example.com/item/" + strconv.Itoa(i)
			resp, err := client.Get(target)
			if err != nil {
				t.Errorf("request %d: %v", i, err)
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if string(body) != "/any/"+target {
				t.Errorf("request %d body = %q", i, body)
			}
		}(i)
	}
	wg.Wait()
	if got := hits.Load(); got != 16 {
		t.Errorf("hits = %d, want 16", got)
	}
}

func TestProxySpecForms(t *testing.T) {
	tests := []struct {
		name     string
		spec     func(port string) string
		wantHost string
		wantURI  string
	}{
		{
			name:     "edge host with ip query",
			spec:     func(port string) string { return "edge://proxy.esa.proce.top?ip=127.0.0.1:" + port + "&scheme=http" },
			wantHost: "proxy.esa.proce.top",
			wantURI:  "/any/https://example.com/",
		},
		{
			name: "edge ip with host query",
			spec: func(port string) string {
				return "edge://127.0.0.1:" + port + "?host=proxy.esa.proce.top&scheme=http"
			},
			wantHost: "proxy.esa.proce.top",
			wantURI:  "/any/https://example.com/",
		},
		{
			name: "path prefix",
			spec: func(port string) string {
				return "edge://127.0.0.1:" + port + "/custom/any?host=proxy.esa.proce.top&scheme=http"
			},
			wantHost: "proxy.esa.proce.top",
			wantURI:  "/custom/any/https://example.com/",
		},
		{
			name: "prefix query",
			spec: func(port string) string {
				return "edge://proxy.esa.proce.top?ip=127.0.0.1:" + port + "&prefix=proxy/any&scheme=http"
			},
			wantHost: "proxy.esa.proce.top",
			wantURI:  "/proxy/any/https://example.com/",
		},
		{
			name: "escaped path prefix",
			spec: func(port string) string {
				return "edge://127.0.0.1:" + port + "/my%20any/?host=proxy.esa.proce.top&scheme=http"
			},
			wantHost: "proxy.esa.proce.top",
			wantURI:  "/my%20any/https://example.com/",
		},
		{
			name:     "scheme uppercase http",
			spec:     func(port string) string { return "edge://proxy.esa.proce.top?ip=127.0.0.1:" + port + "&scheme=HTTP" },
			wantHost: "proxy.esa.proce.top",
			wantURI:  "/any/https://example.com/",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotHost, gotURI string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHost = r.Host
				gotURI = r.RequestURI
				_, _ = w.Write([]byte("ok"))
			}))
			defer srv.Close()

			tr, err := edgeproxy.New(tt.spec(serverPort(t, srv)))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := tr.Client().Get("https://example.com/")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != "ok" {
				t.Fatalf("body = %q", body)
			}
			if gotHost != tt.wantHost {
				t.Errorf("Host = %q, want %q", gotHost, tt.wantHost)
			}
			if gotURI != tt.wantURI {
				t.Errorf("RequestURI = %q, want %q", gotURI, tt.wantURI)
			}
		})
	}
}

func TestProxySpecHTTPS(t *testing.T) {
	sniCh := make(chan string, 4)
	var gotHost, gotURI string
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotURI = r.RequestURI
		_, _ = w.Write([]byte("tls-ok"))
	})

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		GetConfigForClient: func(chi *tls.ClientHelloInfo) (*tls.Config, error) {
			select {
			case sniCh <- chi.ServerName:
			default:
			}
			return nil, nil
		},
	}
	srv.StartTLS()
	defer srv.Close()

	spec := "edge://127.0.0.1:" + serverPort(t, srv) + "/any?host=proxy.esa.proce.top"
	tr, err := edgeproxy.New(spec, edgeproxy.WithTLSConfig(&tls.Config{InsecureSkipVerify: true}))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "tls-ok" {
		t.Fatalf("body = %q", body)
	}
	if gotHost != "proxy.esa.proce.top" {
		t.Errorf("Host = %q", gotHost)
	}
	if gotURI != "/any/https://example.com/" {
		t.Errorf("RequestURI = %q", gotURI)
	}
	select {
	case sni := <-sniCh:
		if sni != "proxy.esa.proce.top" {
			t.Errorf("SNI = %q, want proxy.esa.proce.top", sni)
		}
	default:
		t.Error("no ClientHello captured")
	}
}

func TestWithDialContext(t *testing.T) {
	var gotHost, gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotURI = r.RequestURI
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	port := serverPort(t, srv)

	var mu sync.Mutex
	var dialed []string
	base := &net.Dialer{Timeout: 2 * time.Second}
	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?ip=127.0.0.1:"+port+"&scheme=http",
		edgeproxy.WithDialContext(func(ctx context.Context, network, addr string) (net.Conn, error) {
			mu.Lock()
			dialed = append(dialed, addr)
			mu.Unlock()
			return base.DialContext(ctx, network, addr)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 1 || dialed[0] != "127.0.0.1:"+port {
		t.Errorf("dialed = %v, want [127.0.0.1:%s]", dialed, port)
	}
	if gotHost != "proxy.esa.proce.top" || gotURI != "/any/https://example.com/" {
		t.Errorf("Host = %q, RequestURI = %q", gotHost, gotURI)
	}
}

func TestWithDialer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	d := &net.Dialer{Timeout: 2 * time.Second}
	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
		edgeproxy.WithDialer(d),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if d.Timeout != 2*time.Second {
		t.Errorf("WithDialer mutated caller's dialer timeout: %v", d.Timeout)
	}
}

func TestWithPortEndToEnd(t *testing.T) {
	var gotHost, gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotURI = r.RequestURI
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	portStr := serverPort(t, srv)
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := edgeproxy.New("edge://127.0.0.1?scheme=http", edgeproxy.WithPort(port))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if gotHost != "127.0.0.1:"+portStr {
		t.Errorf("Host = %q, want 127.0.0.1:%s", gotHost, portStr)
	}
	if gotURI != "/any/https://example.com/" {
		t.Errorf("RequestURI = %q", gotURI)
	}
}

func TestRoundTripDoesNotMutateRequest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
	)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodGet, "https://example.com/path?q=1#frag", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "original.host"
	beforeURL := req.URL.String()
	beforeHeader := req.Header.Clone()

	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if req.URL.String() != beforeURL {
		t.Errorf("req.URL mutated: %q, want %q", req.URL.String(), beforeURL)
	}
	if req.Host != "original.host" {
		t.Errorf("req.Host mutated: %q", req.Host)
	}
	if len(req.Header) != len(beforeHeader) {
		t.Errorf("req.Header mutated: %v, want %v", req.Header, beforeHeader)
	}
}

func TestNoAutomaticCompression(t *testing.T) {
	var gotAcceptEncoding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAcceptEncoding = r.Header.Get("Accept-Encoding")
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+serverPort(t, srv)),
	)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.Client().Get("https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if gotAcceptEncoding != "" {
		t.Errorf("Accept-Encoding = %q, want empty (transport must not add compression)", gotAcceptEncoding)
	}
}

func TestIPDialFailure(t *testing.T) {
	dead := closedPort(t)
	tr, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http",
		edgeproxy.WithIP("127.0.0.1:"+dead),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tr.Client().Get("https://example.com/")
	if err == nil {
		t.Fatal("expected dial error")
	}
	msg := err.Error()
	for _, want := range []string{"edgeproxy: dial", "127.0.0.1:" + dead} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to contain %q", msg, want)
		}
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewWithReplacedDefaultTransport(t *testing.T) {
	old := http.DefaultTransport
	http.DefaultTransport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("default transport must not be used")
	})
	defer func() { http.DefaultTransport = old }()

	tr, err := edgeproxy.New("edge://proxy.test?scheme=http")
	if err != nil {
		t.Fatal(err)
	}
	tr.CloseIdleConnections()
}

func TestZeroValueTransport(t *testing.T) {
	var tr edgeproxy.Transport
	tr.CloseIdleConnections()

	req, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); err == nil {
		t.Error("zero-value Transport RoundTrip: expected error")
	}
	if _, err := tr.Client().Get("https://example.com/"); err == nil {
		t.Error("zero-value Transport client: expected error")
	}

	var nilTr *edgeproxy.Transport
	nilTr.CloseIdleConnections()
	if _, err := nilTr.RoundTrip(req); err == nil {
		t.Error("nil Transport RoundTrip: expected error")
	}
}

func TestValidation(t *testing.T) {
	newTests := []struct {
		name string
		run  func() error
	}{
		{"empty host", func() error { _, err := edgeproxy.New(""); return err }},
		{"legacy bare host", func() error { _, err := edgeproxy.New("proxy.test"); return err }},
		{"legacy host with path", func() error { _, err := edgeproxy.New("proxy.test/any"); return err }},
		{"plain http url", func() error { _, err := edgeproxy.New("http://proxy.esa.proce.top"); return err }},
		{"plain https url", func() error { _, err := edgeproxy.New("https://proxy.esa.proce.top/any/"); return err }},
		{"edge+http legacy", func() error {
			_, err := edgeproxy.New("edge+http://43.174.241.77/any?host=proxy.labs.l.cd")
			return err
		}},
		{"edgeone legacy", func() error { _, err := edgeproxy.New("edgeone://proxy.esa.proce.top"); return err }},
		{"edge without slashes", func() error { _, err := edgeproxy.New("edge:proxy.test"); return err }},
		{"spec unsupported scheme", func() error { _, err := edgeproxy.New("socks5://127.0.0.1:1080"); return err }},
		{"spec edge+ftp", func() error { _, err := edgeproxy.New("edge+ftp://127.0.0.1"); return err }},
		{"spec missing host", func() error { _, err := edgeproxy.New("edge://"); return err }},
		{"spec userinfo", func() error { _, err := edgeproxy.New("edge://user:pass@proxy.test"); return err }},
		{"spec bad ip", func() error { _, err := edgeproxy.New("edge://proxy.test?ip=1.2.3.4:abc"); return err }},
		{"spec bad host param", func() error { _, err := edgeproxy.New("edge://127.0.0.1?host=a/b"); return err }},
		{"spec bad scheme", func() error { _, err := edgeproxy.New("edge://proxy.test?scheme=ftp"); return err }},
		{"spec unknown query param", func() error { _, err := edgeproxy.New("edge://proxy.test?protocal=http"); return err }},
		{"spec duplicate host param", func() error {
			_, err := edgeproxy.New("edge://proxy.test?host=a.test&host=b.test")
			return err
		}},
		{"spec duplicate prefix param", func() error {
			_, err := edgeproxy.New("edge://proxy.test?prefix=/a/&prefix=/b/")
			return err
		}},
		{"spec duplicate scheme param", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http&scheme=https")
			return err
		}},
		{"spec duplicate ip param", func() error {
			_, err := edgeproxy.New("edge://proxy.test?ip=163.181.78.165&ip=163.181.78.166")
			return err
		}},
		{"spec authority ip and ip param", func() error {
			_, err := edgeproxy.New("edge://163.181.78.165?host=proxy.test&ip=163.181.78.166")
			return err
		}},
		{"spec comma-separated ip param", func() error {
			_, err := edgeproxy.New("edge://proxy.test?ip=163.181.78.165,163.181.78.166")
			return err
		}},
		{"spec empty host param", func() error { _, err := edgeproxy.New("edge://proxy.test?host="); return err }},
		{"spec empty prefix param", func() error { _, err := edgeproxy.New("edge://proxy.test?prefix="); return err }},
		{"spec empty scheme param", func() error { _, err := edgeproxy.New("edge://proxy.test?scheme="); return err }},
		{"spec empty ip param", func() error { _, err := edgeproxy.New("edge://proxy.test?ip="); return err }},
		{"spec invalid query escape", func() error { _, err := edgeproxy.New("edge://proxy.test?host=%zz"); return err }},
		{"spec fragment", func() error { _, err := edgeproxy.New("edge://proxy.test#frag"); return err }},
		{"spec host with scheme", func() error { _, err := edgeproxy.New("edge://127.0.0.1?host=http://proxy.test"); return err }},
		{"spec host percent", func() error { _, err := edgeproxy.New("edge://proxy%2etest"); return err }},
		{"spec prefix whitespace", func() error { _, err := edgeproxy.New("edge://proxy.test?prefix=/a%20b/"); return err }},
		{"bad scheme", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithScheme("ftp"))
			return err
		}},
		{"port conflict", func() error { _, err := edgeproxy.New("edge://proxy.test:80", edgeproxy.WithPort(8080)); return err }},
		{"port conflict with spec", func() error {
			_, err := edgeproxy.New("edge://proxy.test:8080?host=proxy.test:8080", edgeproxy.WithPort(9090))
			return err
		}},
		{"port conflict with authority port", func() error {
			_, err := edgeproxy.New("edge://163.181.78.165:8443?host=proxy.test", edgeproxy.WithPort(9090))
			return err
		}},
		{"port conflict with ip param port", func() error {
			_, err := edgeproxy.New("edge://proxy.test?ip=163.181.78.165:8443", edgeproxy.WithPort(9090))
			return err
		}},
		{"WithIP port conflict with WithPort", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http",
				edgeproxy.WithIP("163.181.78.165:8443"),
				edgeproxy.WithPort(9090),
			)
			return err
		}},
		{"WithPort conflict with WithIP port", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http",
				edgeproxy.WithPort(9090),
				edgeproxy.WithIP("163.181.78.165:8443"),
			)
			return err
		}},
		{"WithIP duplicate option", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http",
				edgeproxy.WithIP("163.181.78.165"),
				edgeproxy.WithIP("163.181.78.166"),
			)
			return err
		}},
		{"WithIP when spec has ip", func() error {
			_, err := edgeproxy.New("edge://proxy.test?ip=163.181.78.165",
				edgeproxy.WithIP("163.181.78.166"),
			)
			return err
		}},
		{"WithIP when spec authority is endpoint", func() error {
			_, err := edgeproxy.New("edge://163.181.78.165?host=proxy.test",
				edgeproxy.WithIP("163.181.78.166"),
			)
			return err
		}},
		{"WithIP comma-separated", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http",
				edgeproxy.WithIP("163.181.78.165,163.181.78.166"),
			)
			return err
		}},
		{"port too large", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPort(70000))
			return err
		}},
		{"port zero", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPort(0))
			return err
		}},
		{"port negative", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPort(-1))
			return err
		}},
		{"bad ip port", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("1.2.3.4:99999"))
			return err
		}},
		{"bad ip text", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("1.2.3.4:abc"))
			return err
		}},
		{"empty ip", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP(" "))
			return err
		}},
		{"ip with scheme", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("http://1.2.3.4"))
			return err
		}},
		{"empty prefix", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPrefix(""))
			return err
		}},
		{"bad prefix", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPrefix("?x=1"))
			return err
		}},
		{"bad spec prefix", func() error { _, err := edgeproxy.New("edge://proxy.test?prefix=a?b"); return err }},
		{"nil dialer", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithDialer(nil))
			return err
		}},
		{"nil dial func", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithDialContext(nil))
			return err
		}},
		{"negative connect timeout", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithConnectTimeout(-time.Second))
			return err
		}},
		{"negative response timeout", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithResponseHeaderTimeout(-time.Second))
			return err
		}},
	}
	for _, tt := range newTests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(); err == nil {
				t.Fatalf("expected error")
			}
		})
	}

	okTests := []struct {
		name string
		run  func() error
	}{
		{"uppercase scheme", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithScheme("HTTPS"))
			return err
		}},
		{"ipv4", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("163.181.78.165"))
			return err
		}},
		{"ipv4 with port", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("163.181.78.165:8080"))
			return err
		}},
		{"ipv6", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("[2001:db8::1]:443"))
			return err
		}},
		{"ipv6 bare", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithIP("2001:db8::1"))
			return err
		}},
		{"with ip option", func() error {
			_, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http", edgeproxy.WithIP("163.181.78.165"))
			return err
		}},
		{"ipv6 host", func() error { _, err := edgeproxy.New("edge://[2001:db8::1]:8080"); return err }},
		{"prefix normalized", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPrefix("custom"))
			return err
		}},
		{"prefix root", func() error {
			_, err := edgeproxy.New("edge://proxy.test?scheme=http", edgeproxy.WithPrefix("/"))
			return err
		}},
		{"edge spec", func() error { _, err := edgeproxy.New("edge://proxy.esa.proce.top"); return err }},
		{"edge spec with single ip", func() error {
			_, err := edgeproxy.New("edge://proxy.esa.proce.top?ip=163.181.78.165")
			return err
		}},
		{"edge spec ip with host", func() error {
			_, err := edgeproxy.New("edge://163.181.78.165?host=proxy.esa.proce.top")
			return err
		}},
		{"edge spec path prefix", func() error {
			_, err := edgeproxy.New("edge://proxy.esa.proce.top/custom/any/")
			return err
		}},
		{"scheme http", func() error { _, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=http"); return err }},
		{"scheme https", func() error { _, err := edgeproxy.New("edge://proxy.esa.proce.top?scheme=https"); return err }},
		{"escaped path prefix", func() error {
			_, err := edgeproxy.New("edge://proxy.esa.proce.top/my%20any/")
			return err
		}},
	}
	for _, tt := range okTests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.run(); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestRoundTripValidation(t *testing.T) {
	tr, err := edgeproxy.New("edge://proxy.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(nil); err == nil {
		t.Error("nil request: expected error")
	}
	ftpReq, _ := http.NewRequest(http.MethodGet, "ftp://example.com/file", nil)
	if _, err := tr.RoundTrip(ftpReq); err == nil {
		t.Error("ftp target: expected error")
	}
	noHost := &http.Request{URL: &url.URL{Scheme: "https"}, Method: http.MethodGet}
	if _, err := tr.RoundTrip(noHost); err == nil {
		t.Error("missing host: expected error")
	}
}
