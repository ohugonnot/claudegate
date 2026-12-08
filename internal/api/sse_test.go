package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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

	store, err := job.NewSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	cfg := testConfig()
	h := NewHandler(store, queue.New(cfg, store), cfg)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	const writeTimeout = 300 * time.Millisecond
	srv := httptest.NewUnstartedServer(Auth(cfg.APIKeys)(mux))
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
