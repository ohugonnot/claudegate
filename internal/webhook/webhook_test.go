package webhook

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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
