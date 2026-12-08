package queue

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/claudegate/claudegate/internal/config"
	"github.com/claudegate/claudegate/internal/job"
)

func TestStripCodeFences(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "standard JSON fence",
			input: "```json\n{\"key\":\"value\"}\n```",
			want:  "{\"key\":\"value\"}",
		},
		{
			name:  "plain fence",
			input: "```\n{\"key\":\"value\"}\n```",
			want:  "{\"key\":\"value\"}",
		},
		{
			name:  "no fence unchanged",
			input: "{\"key\":\"value\"}",
			want:  "{\"key\":\"value\"}",
		},
		{
			name:  "only whitespace trimmed",
			input: "  {\"key\":\"value\"}  ",
			want:  "{\"key\":\"value\"}",
		},
		{
			name:  "trailing newline after closing fence",
			input: "```json\n{\"a\":1}\n```\n",
			want:  "{\"a\":1}",
		},
		{
			name:  "empty string",
			input: "",
			want:  "",
		},
		{
			name:  "only opening fence no newline",
			input: "```",
			// HasPrefix matches, no newline so opening fence is kept, but HasSuffix
			// also matches the same "```" so the closing fence removal strips it,
			// leaving an empty string after TrimSpace.
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := stripCodeFences(tt.input)
			if got != tt.want {
				t.Errorf("stripCodeFences(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// mockStore implements job.Store for testing.
type mockStore struct {
	mu   sync.Mutex
	jobs map[string]*job.Job
}

func newMockStore() *mockStore {
	return &mockStore{jobs: make(map[string]*job.Job)}
}

func (m *mockStore) Create(ctx context.Context, j *job.Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[j.ID] = j
	return nil
}

func (m *mockStore) Get(ctx context.Context, id string) (*job.Job, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok {
		return nil, job.ErrJobNotFound
	}
	return j, nil
}

func (m *mockStore) UpdateStatus(ctx context.Context, id string, status job.Status, result, errMsg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if j, ok := m.jobs[id]; ok {
		if j.Status.IsTerminal() {
			return job.ErrAlreadyTerminal
		}
		j.Status = status
		j.Result = result
		j.Error = errMsg
	}
	return nil
}

func (m *mockStore) MarkProcessing(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[id]
	if !ok || j.Status != job.StatusQueued {
		return job.ErrJobNotQueued
	}
	j.Status = job.StatusProcessing
	return nil
}

func (m *mockStore) Delete(ctx context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.jobs, id)
	return nil
}

func (m *mockStore) List(ctx context.Context, limit, offset int) ([]*job.Job, int, error) {
	return nil, 0, nil
}

func (m *mockStore) ResetProcessing(ctx context.Context) ([]string, error) {
	return nil, nil
}

func (m *mockStore) DeleteTerminalBefore(ctx context.Context, before time.Time) (int64, error) {
	return 0, nil
}

func testConfig(claudePath string) *config.Config {
	return &config.Config{
		ClaudePath:  claudePath,
		QueueSize:   10,
		Concurrency: 1,
	}
}

func TestNotify_NoRaceWithNotifyAndClose(t *testing.T) {
	t.Parallel()
	// Verify that concurrent notify + notifyAndClose do not panic.
	q := &Queue{
		subs: make(map[string][]chan SSEEvent),
		jobs: make(chan string, 10),
	}

	jobID := "race-test"
	ch := make(chan SSEEvent, 64)
	q.mu.Lock()
	q.subs[jobID] = []chan SSEEvent{ch}
	q.mu.Unlock()

	var wg sync.WaitGroup
	// Goroutine 1: spam notify
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			q.notify(jobID, SSEEvent{Event: "chunk", Data: `{"text":"hi"}`})
		}
	}()
	// Goroutine 2: call notifyAndClose once after a short delay
	wg.Add(1)
	go func() {
		defer wg.Done()
		time.Sleep(1 * time.Millisecond)
		q.notifyAndClose(jobID, SSEEvent{Event: "result", Data: `{"status":"completed"}`})
	}()

	wg.Wait()
	// If we get here without panic, the race is handled correctly.
}

func TestSubscribeUnsubscribe(t *testing.T) {
	t.Parallel()
	store := newMockStore()
	cfg := testConfig("")
	q := New(cfg, store)

	ch := q.Subscribe("job-1")
	if ch == nil {
		t.Fatal("Subscribe returned nil channel")
	}

	q.Unsubscribe("job-1", ch)

	q.mu.RLock()
	_, ok := q.subs["job-1"]
	q.mu.RUnlock()
	if ok {
		t.Error("expected subs[job-1] to be cleaned up after unsubscribe")
	}
}

func newSQLiteStore(t *testing.T) *job.SQLiteStore {
	t.Helper()
	store, err := job.NewSQLiteStore(":memory:")
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestFinalizeJob_PublishesStoredState(t *testing.T) {
	t.Parallel()
	type outcome struct {
		Status string `json:"status"`
		Result string `json:"result"`
		Error  string `json:"error"`
	}
	tests := []struct {
		name            string
		cancelledBefore bool
		want            outcome
	}{
		{"still processing → the run's outcome", false, outcome{"completed", "late result", ""}},
		{"cancelled meanwhile → the stored cancel", true, outcome{"cancelled", "", "job cancelled by user"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			store := newSQLiteStore(t)
			if err := store.Create(ctx, &job.Job{ID: "job-f", Prompt: "p", Model: "haiku", CreatedAt: time.Now()}); err != nil {
				t.Fatalf("Create: %v", err)
			}
			if tt.cancelledBefore {
				if err := store.UpdateStatus(ctx, "job-f", job.StatusCancelled, "", "job cancelled by user"); err != nil {
					t.Fatalf("UpdateStatus: %v", err)
				}
			}
			q := New(testConfig(""), store)
			events := q.Subscribe("job-f")

			q.finalizeJob(ctx, "job-f", job.StatusCompleted, "late result", "", "")

			event := <-events
			var got outcome
			if err := json.Unmarshal([]byte(event.Data), &got); err != nil {
				t.Fatalf("decode %q: %v", event.Data, err)
			}
			if event.Event != "result" || got != tt.want {
				t.Errorf("published %s %+v, want result %+v", event.Event, got, tt.want)
			}
		})
	}
}

// cancelAfterGetStore cancels the job right after the worker read it as queued.
type cancelAfterGetStore struct {
	*job.SQLiteStore
}

func (s cancelAfterGetStore) Get(ctx context.Context, id string) (*job.Job, error) {
	readAsQueued, err := s.SQLiteStore.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.UpdateStatus(ctx, id, job.StatusCancelled, "", "job cancelled by user"); err != nil {
		return nil, err
	}
	return readAsQueued, nil
}

func TestProcessJob_CancelledBeforeMarkProcessing_SkipsJob(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	cliStarted := filepath.Join(dir, "cli-started")
	fakeCLI := filepath.Join(dir, "fake-claude.sh")
	script := "#!/bin/bash\ntouch " + cliStarted + "\necho '{\"type\":\"result\",\"result\":\"ran anyway\"}'\n"
	if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	store := newSQLiteStore(t)
	if err := store.Create(ctx, &job.Job{ID: "job-c", Prompt: "p", Model: "haiku", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	q := New(testConfig(fakeCLI), cancelAfterGetStore{store})

	q.processJob(ctx, "job-c")

	got, err := store.Get(ctx, "job-c")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Status != job.StatusCancelled || got.StartedAt != nil {
		t.Errorf("job = {%q, started %v}, want cancelled and never started", got.Status, got.StartedAt)
	}
	if _, err := os.Stat(cliStarted); !os.IsNotExist(err) {
		t.Errorf("the CLI ran for a cancelled job (stat error = %v)", err)
	}
}

// receiveResult returns the next event, failing if the channel closes or stalls.
func receiveResult(t *testing.T, events chan SSEEvent) SSEEvent {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("subscriber channel closed without a result event")
		}
		return event
	case <-time.After(2 * time.Second):
		t.Fatal("no result event for the subscriber")
	}
	return SSEEvent{}
}

func requireClosed(t *testing.T, events chan SSEEvent) {
	t.Helper()
	select {
	case event, ok := <-events:
		if ok {
			t.Fatalf("unexpected extra event %+v", event)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscriber channel left open")
	}
}

func TestCancel_QueuedJob_PublishesResultOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newSQLiteStore(t)
	if err := store.Create(ctx, &job.Job{ID: "job-q", Prompt: "p", Model: "haiku", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	q := New(testConfig(""), store)
	events := q.Subscribe("job-q")

	if err := store.UpdateStatus(ctx, "job-q", job.StatusCancelled, "", "job cancelled by user"); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	q.Cancel("job-q")

	event := receiveResult(t, events)
	if event.Event != "result" || !strings.Contains(event.Data, `"status":"cancelled"`) {
		t.Errorf("published %s %s, want a cancelled result", event.Event, event.Data)
	}
	requireClosed(t, events)

	// The worker later dequeues the cancelled job: must not close or panic again.
	q.processJob(ctx, "job-q")
}

func TestProcessJob_SkippedCancelledJob_PublishesResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newSQLiteStore(t)
	if err := store.Create(ctx, &job.Job{ID: "job-s", Prompt: "p", Model: "haiku", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := store.UpdateStatus(ctx, "job-s", job.StatusCancelled, "", "job cancelled by user"); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	q := New(testConfig(""), store)
	events := q.Subscribe("job-s")

	q.processJob(ctx, "job-s")

	event := receiveResult(t, events)
	if event.Event != "result" || !strings.Contains(event.Data, `"status":"cancelled"`) {
		t.Errorf("published %s %s, want a cancelled result", event.Event, event.Data)
	}
	requireClosed(t, events)
}

// cancelAfterMarkStore cancels the job right after the worker marked it processing.
type cancelAfterMarkStore struct {
	*job.SQLiteStore
}

func (s cancelAfterMarkStore) MarkProcessing(ctx context.Context, id string) error {
	if err := s.SQLiteStore.MarkProcessing(ctx, id); err != nil {
		return err
	}
	return s.UpdateStatus(ctx, id, job.StatusCancelled, "", "job cancelled by user")
}

func TestProcessJob_CancelledBeforeCancelFuncRegistered_StopsRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	cliStarted := filepath.Join(dir, "cli-started")
	fakeCLI := filepath.Join(dir, "fake-claude.sh")
	script := "#!/bin/bash\ntouch " + cliStarted + "\necho '{\"type\":\"result\",\"result\":\"ran anyway\"}'\n"
	if err := os.WriteFile(fakeCLI, []byte(script), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	store := newSQLiteStore(t)
	if err := store.Create(ctx, &job.Job{ID: "job-w", Prompt: "p", Model: "haiku", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	q := New(testConfig(fakeCLI), cancelAfterMarkStore{store})

	q.processJob(ctx, "job-w")

	if _, err := os.Stat(cliStarted); !os.IsNotExist(err) {
		t.Errorf("the CLI ran for a job cancelled before its cancel func existed (stat error = %v)", err)
	}
}
