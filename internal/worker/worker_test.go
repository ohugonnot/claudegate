package worker

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// mockClaudePath returns the absolute path to the mock-claude.sh script
// in the testdata directory at the root of the repository.
func mockClaudePath(t *testing.T) string {
	t.Helper()
	// __file__ of this test is internal/worker/worker_test.go
	// testdata/ is two levels up (../../testdata).
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "testdata", "mock-claude.sh")
}

type testChunkWriter struct {
	chunks []string
}

func (w *testChunkWriter) WriteChunk(text string) {
	w.chunks = append(w.chunks, text)
}

func TestRun_MockClaude_ReturnsResult(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	claudePath := mockClaudePath(t)

	cw := &testChunkWriter{}

	result, err := Run(ctx, claudePath, "haiku", "say hello", "", cw)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	const want = "Hello from mock Claude!"
	if result != want {
		t.Errorf("result = %q, want %q", result, want)
	}

	// The mock emits one assistant chunk.
	if len(cw.chunks) == 0 {
		t.Error("expected at least one chunk, got none")
	}
}

func TestRun_ContextCancelled_ReturnsError(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	// Cancel immediately before Run starts.
	cancel()

	claudePath := mockClaudePath(t)

	_, err := Run(ctx, claudePath, "haiku", "say hello", "", nil)
	if err == nil {
		t.Fatal("expected error when context is cancelled, got nil")
	}
}

func TestRun_CLIError_ReturnsError(t *testing.T) {
	t.Parallel()
	// Use a script that exits non-zero to simulate CLI failure.
	tmpDir := t.TempDir()
	script := filepath.Join(tmpDir, "fail-claude.sh")
	content := "#!/bin/bash\necho '{\"type\":\"result\",\"result\":\"auth failed\",\"model\":\"haiku\",\"stop_reason\":\"end_turn\"}'\nexit 1\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx := context.Background()
	_, err := Run(ctx, script, "haiku", "hello", "", nil)
	if err == nil {
		t.Fatal("expected error from non-zero exit, got nil")
	}
}

func TestRun_LargeOutput_HandledGracefully(t *testing.T) {
	t.Parallel()
	// Script that emits many chunks — verifies we handle large output without panicking.
	tmpDir := t.TempDir()
	script := filepath.Join(tmpDir, "large-claude.sh")
	// Write 100 assistant lines + result.
	var sb strings.Builder
	sb.WriteString("#!/bin/bash\n")
	for i := 0; i < 100; i++ {
		sb.WriteString(`echo '{"type":"assistant","message":{"content":[{"type":"text","text":"chunk"}]}}'` + "\n")
	}
	sb.WriteString(`echo '{"type":"result","result":"done","model":"haiku","stop_reason":"end_turn"}'` + "\n")
	if err := os.WriteFile(script, []byte(sb.String()), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	ctx := context.Background()
	cw := &testChunkWriter{}
	result, err := Run(ctx, script, "haiku", "hello", "", cw)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result != "done" {
		t.Errorf("result = %q, want %q", result, "done")
	}
	if len(cw.chunks) != 100 {
		t.Errorf("chunks = %d, want 100", len(cw.chunks))
	}
}

func TestRun_PromptStartingWithDash_PassedAfterDoubleDash(t *testing.T) {
	t.Parallel()
	for _, prompt := range []string{"--version", "- list"} {
		t.Run(prompt, func(t *testing.T) {
			dir := t.TempDir()
			argvFile := filepath.Join(dir, "argv")
			script := filepath.Join(dir, "fake-claude.sh")
			body := "#!/bin/bash\nprintf '%s\\n' \"$@\" > " + argvFile + "\n" +
				`echo '{"type":"result","result":"ok"}'` + "\n"
			if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			if _, err := Run(context.Background(), script, "haiku", prompt, "sys", nil); err != nil {
				t.Fatalf("Run: %v", err)
			}

			raw, err := os.ReadFile(argvFile)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			argv := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
			sep := slices.Index(argv, "--")
			if sep < 0 || sep != len(argv)-2 || argv[len(argv)-1] != prompt {
				t.Errorf("argv = %q, want prompt %q as last arg right after \"--\"", argv, prompt)
			}
		})
	}
}

func writeScript(t *testing.T, body string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-claude.sh")
	if err := os.WriteFile(script, []byte("#!/bin/bash\n"+body), 0o755); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return script
}

func TestRun_LongResultLine_ReturnsFullResult(t *testing.T) {
	t.Parallel()
	const resultSize = 200 * 1024
	script := writeScript(t, `printf '{"type":"result","result":"'
head -c 204800 /dev/zero | tr '\0' a
printf '"}\n'
`)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := Run(ctx, script, "haiku", "hello", "", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(result) != resultSize {
		t.Errorf("len(result) = %d, want %d", len(result), resultSize)
	}
}

func TestRun_LineOverLimit_ReturnsError(t *testing.T) {
	t.Parallel()
	script := writeScript(t, `head -c 11534336 /dev/zero | tr '\0' a
`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	_, err := Run(ctx, script, "haiku", "hello", "", nil)
	if err == nil {
		t.Fatal("expected an error for a line over the output limit")
	}
	if ctx.Err() != nil {
		t.Fatalf("Run hung until the deadline: %v", err)
	}
}

// The CLI stays blocked on a full pipe once the reader stops at the limit: Run must not wait for it.
func TestRun_OutputOverLimitAcrossLines_ReturnsErrorPromptly(t *testing.T) {
	t.Parallel()
	// 120000 lines of 100 bytes (12 MB), built with builtins so the kill leaves no child holding stdout.
	script := writeScript(t, `filler=$(printf '%055d' 0)
for ((i = 0; i < 120000; i++)); do
  printf '{"type":"system","subtype":"noise","pad":"%s"}\n' "$filler"
done
printf '{"type":"result","result":"never read"}\n'
`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := Run(ctx, script, "haiku", "hello", "", nil)
	if err == nil || !strings.Contains(err.Error(), "output exceeds") {
		t.Fatalf("Run error = %v, want an \"output exceeds\" error", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("Run hung until the deadline: %v", err)
	}
}

func TestRun_OutputExactlyAtLimit_ReturnsResult(t *testing.T) {
	t.Parallel()
	// Blank lines pad the 34-byte result line up to maxOutputBytes exactly.
	script := writeScript(t, `head -c 10485726 /dev/zero | tr '\0' '\n'
printf '{"type":"result","result":"done"}\n'
`)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	result, err := Run(ctx, script, "haiku", "hello", "", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result != "done" {
		t.Errorf("result = %q, want %q", result, "done")
	}
}

// The background sleep outlives the killed shell and keeps stdout open.
func TestRun_CancelledWhileChildHoldsStdout_ReturnsContextError(t *testing.T) {
	t.Parallel()
	script := writeScript(t, "sleep 20 &\nsleep 20\n")

	tests := []struct {
		name       string
		newContext func() (context.Context, context.CancelFunc)
		want       error
	}{
		{"cancel → context.Canceled", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(300*time.Millisecond, cancel)
			return ctx, cancel
		}, context.Canceled},
		{"timeout → context.DeadlineExceeded", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 300*time.Millisecond)
		}, context.DeadlineExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := tt.newContext()
			defer cancel()

			_, err := Run(ctx, script, "haiku", "hello", "", nil)
			if !errors.Is(err, tt.want) {
				t.Fatalf("Run error = %v, want %v", err, tt.want)
			}
		})
	}
}
