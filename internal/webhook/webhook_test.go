package webhook

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestValidateURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		url     string
		wantErr bool
	}{
		{
			name:    "valid public IP",
			url:     "http://93.184.216.34/hook",
			wantErr: false,
		},
		{
			name:    "invalid scheme ftp",
			url:     "ftp://example.com/hook",
			wantErr: true,
		},
		{
			name:    "loopback IP blocked",
			url:     "http://127.0.0.1/hook",
			wantErr: true,
		},
		{
			name:    "private IP blocked",
			url:     "http://192.168.1.1/hook",
			wantErr: true,
		},
		{
			name:    "link-local IP blocked (AWS metadata)",
			url:     "http://169.254.169.254/hook",
			wantErr: true,
		},
		{
			name:    "garbled URL",
			url:     "://not a valid url%%",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateURL(tt.url)
			if (err != nil) != tt.wantErr {
				t.Errorf("validateURL(%q) error = %v, wantErr %v", tt.url, err, tt.wantErr)
			}
		})
	}
}

func TestPost_LoopbackTarget_RefusedAtDial(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()

	err := post(context.Background(), newClient(isBlockedIP), srv.URL, []byte(`{}`))
	if err == nil {
		t.Fatal("expected the loopback dial to be refused")
	}
	if hits.Load() != 0 {
		t.Errorf("target received %d requests, want 0", hits.Load())
	}
}

func TestPost_Redirect_NotFollowed(t *testing.T) {
	t.Parallel()
	var internalHits atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { internalHits.Add(1) }))
	defer internal.Close()
	redirector := httptest.NewServer(http.RedirectHandler(internal.URL, http.StatusFound))
	defer redirector.Close()

	// Allow loopback so only the redirect policy is under test.
	allowAll := func(net.IP) bool { return false }
	err := post(context.Background(), newClient(allowAll), redirector.URL, []byte(`{}`))
	if err == nil {
		t.Error("expected the 302 to be reported as a non-2xx failure")
	}
	if internalHits.Load() != 0 {
		t.Errorf("redirect target received %d requests, want 0", internalHits.Load())
	}
}

func TestIsBlockedIP(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ip   string
		want bool
	}{
		{"loopback v4 → blocked", "127.0.0.1", true},
		{"loopback v6 → blocked", "::1", true},
		{"loopback v4-mapped → blocked", "::ffff:127.0.0.1", true},
		{"private 10/8 → blocked", "10.0.0.1", true},
		{"private 172.16/12 → blocked", "172.16.0.1", true},
		{"private 192.168/16 → blocked", "192.168.1.1", true},
		{"unique local v6 → blocked", "fd00::1", true},
		{"link-local metadata → blocked", "169.254.169.254", true},
		{"link-local v6 → blocked", "fe80::1", true},
		{"unspecified v4 → blocked", "0.0.0.0", true},
		{"unspecified v6 → blocked", "::", true},
		{"CGNAT first → blocked", "100.64.0.0", true},
		{"CGNAT cloud metadata → blocked", "100.100.100.200", true},
		{"CGNAT v4-mapped → blocked", "::ffff:100.100.100.200", true},
		{"CGNAT last → blocked", "100.127.255.255", true},
		{"IETF protocol assignments → blocked", "192.0.0.1", true},
		{"benchmarking first → blocked", "198.18.0.1", true},
		{"benchmarking last → blocked", "198.19.255.255", true},
		{"reserved 240/4 → blocked", "240.0.0.1", true},
		{"broadcast → blocked", "255.255.255.255", true},
		{"NAT64 of loopback → blocked", "64:ff9b::7f00:1", true},
		{"local-use NAT64 of loopback → blocked", "64:ff9b:1::7f00:1", true},
		{"local-use NAT64 last → blocked", "64:ff9b:1:ffff:ffff:ffff:ffff:ffff", true},
		{"NAT64 of metadata → blocked", "64:ff9b::a9fe:a9fe", true},
		{"6to4 of loopback → blocked", "2002:7f00:1::1", true},
		{"IPv4-compatible loopback → blocked", "::7f00:1", true},
		{"link-local multicast v4 → blocked", "224.0.0.1", true},
		{"site multicast v4 → blocked", "239.255.255.250", true},
		{"link-local multicast v6 → blocked", "ff02::1", true},
		{"global multicast v6 → blocked", "ff0e::1", true},
		{"public v4 → allowed", "93.184.216.34", false},
		{"public v6 → allowed", "2001:4860:4860::8888", false},
		{"just below CGNAT → allowed", "100.63.255.255", false},
		{"just above CGNAT → allowed", "100.128.0.0", false},
		{"just above 192.0.0.0/24 → allowed", "192.0.1.1", false},
		{"just below benchmarking → allowed", "198.17.255.255", false},
		{"just above benchmarking → allowed", "198.20.0.1", false},
		{"just below multicast → allowed", "223.255.255.255", false},
		{"just above 6to4 → allowed", "2003::1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ip := net.ParseIP(tt.ip)
			if ip == nil {
				t.Fatalf("ParseIP(%q) = nil", tt.ip)
			}
			if got := isBlockedIP(ip); got != tt.want {
				t.Errorf("isBlockedIP(%s) = %v, want %v", tt.ip, got, tt.want)
			}
		})
	}
}

// With a proxy the dial check would only ever see the proxy address, never the target.
func TestPost_ProxyEnv_Ignored(t *testing.T) {
	// Not parallel: t.Setenv, and net/http reads the proxy variables once per process,
	// so this must run before any other request of the package.
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxyHits.Add(1) }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	// Refusing every non-loopback dial keeps the test off the network.
	var dialed []string
	onlyLoopback := func(ip net.IP) bool {
		dialed = append(dialed, ip.String())
		return !ip.IsLoopback()
	}
	err := post(context.Background(), newClient(onlyLoopback), "http://93.184.216.34/hook", []byte(`{}`))
	if err == nil {
		t.Error("expected the direct dial to the target to be refused")
	}
	if proxyHits.Load() != 0 {
		t.Errorf("proxy received %d requests, want 0", proxyHits.Load())
	}
	if len(dialed) != 1 || dialed[0] != "93.184.216.34" {
		t.Errorf("dial check saw %v, want only the target 93.184.216.34", dialed)
	}
}

func TestSend_Redirect_NotRetried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Redirect(w, r, "http://93.184.216.34/elsewhere", http.StatusFound)
	}))
	defer redirector.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	allowAll := func(net.IP) bool { return false }
	gaveUp := make(chan struct{})
	go func() {
		defer close(gaveUp)
		send(ctx, newClient(allowAll), redirector.URL, []byte(`{}`))
	}()

	// The first backoff alone can last up to 2 s, so a retrying send is still running.
	const bound = time.Second
	select {
	case <-gaveUp:
	case <-time.After(bound):
		t.Fatalf("send still retrying %v after a redirect", bound)
	}
	if hits.Load() != 1 {
		t.Errorf("redirector received %d requests, want 1", hits.Load())
	}
}

func TestSend_ServerError_Retried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer failing.Close()

	allowAll := func(net.IP) bool { return false }
	send(context.Background(), newClient(allowAll), failing.URL, []byte(`{}`))

	if hits.Load() != 2 {
		t.Errorf("target received %d requests, want 2 (one failure, one retry)", hits.Load())
	}
}

func TestSend_BlockedIP_NotRetried(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gaveUp := make(chan struct{})
	go func() {
		defer close(gaveUp)
		send(ctx, newClient(isBlockedIP), srv.URL, []byte(`{}`))
	}()

	// A retrying send sleeps up to 2 s after the first attempt, then keeps going.
	const bound = time.Second
	select {
	case <-gaveUp:
	case <-time.After(bound):
		t.Fatalf("send still retrying %v after a blocked IP", bound)
	}
	if hits.Load() != 0 {
		t.Errorf("target received %d requests, want 0", hits.Load())
	}
}
