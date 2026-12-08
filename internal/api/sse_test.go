package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/claudegate/claudegate/internal/job"
	"github.com/claudegate/claudegate/internal/queue"
)

// The queue is never started, so the created job stays queued and the stream stays open.
func TestStreamSSE_LongJob_SurvivesWriteTimeoutWithHeartbeat(t *testing.T) {
	// Not parallel: it overrides the package-level heartbeat interval.
	oldHeartbeat := sseHeartbeat
	sseHeartbeat = 50 * time.Millisecond
	t.Cleanup(func() { sseHeartbeat = oldHeartbeat })

	const writeTimeout = 300 * time.Millisecond
	srv := httptest.NewUnstartedServer(productionChain(t, newMemoryStore(t)))
	srv.Config.WriteTimeout = writeTimeout
	srv.Start()
	defer srv.Close()

	body, _ := json.Marshal(map[string]string{"prompt": "long job"})
	createResp := doRequest(t, srv, http.MethodPost, "/api/v1/jobs", body, true)
	var created map[string]any
	if err := json.NewDecoder(createResp.Body).Decode(&created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	createResp.Body.Close()

	// The deadline unblocks the read below if no heartbeat ever arrives.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/jobs/"+created["job_id"].(string)+"/sse", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("X-API-Key", apiKey())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	start := time.Now()
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		if strings.HasPrefix(scanner.Text(), ": ping") && time.Since(start) > 2*writeTimeout {
			return
		}
	}
	t.Fatalf("no heartbeat after %v (stream closed by write timeout?): %v", time.Since(start), scanner.Err())
}

// A client that stops reading must not pin the handler: the per-write deadline frees it.
func TestStreamSSE_ClientNeverReads_HandlerReturns(t *testing.T) {
	// Not parallel: it overrides the package-level write timeout.
	oldWriteTimeout := sseWriteTimeout
	sseWriteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { sseWriteTimeout = oldWriteTimeout })

	// Larger than the loopback socket buffers, so the first event blocks in the kernel.
	const promptBytes = 32 << 20
	store := newMemoryStore(t)
	stalled := &job.Job{ID: "stalled", Prompt: strings.Repeat("x", promptBytes), Model: "haiku", CreatedAt: time.Now()}
	if err := store.Create(context.Background(), stalled); err != nil {
		t.Fatalf("Create: %v", err)
	}

	chain := productionChain(t, store)
	handlerReturned := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer once.Do(func() { close(handlerReturned) })
		chain.ServeHTTP(w, r)
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	// Closed before srv.Close, which would otherwise wait on a handler still blocked in a write.
	defer conn.Close()
	request := "GET /api/v1/jobs/stalled/sse HTTP/1.1\r\nHost: claudegate\r\nX-API-Key: " + apiKey() + "\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("Write request: %v", err)
	}

	const bound = 5 * time.Second
	select {
	case <-handlerReturned:
	case <-time.After(bound):
		t.Fatalf("handler still blocked %v after the client stopped reading (write timeout %v)", bound, sseWriteTimeout)
	}
}

func newMemoryStore(t *testing.T) *job.SQLiteStore {
	t.Helper()
	store, err := job.NewSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	return store
}

// productionChain wires the handler behind the same middleware chain as cmd/claudegate.
func productionChain(t *testing.T, store *job.SQLiteStore) http.Handler {
	t.Helper()
	cfg := testConfig()
	mux := http.NewServeMux()
	NewHandler(store, queue.New(cfg, store), cfg).RegisterRoutes(mux)
	return Chain(mux,
		CORS(cfg.CORSOrigins),
		RequestID,
		Logging,
		Auth(cfg.APIKeys),
		RateLimit(cfg.RateLimit),
	)
}
