package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// maxOutputBytes caps the total stdout read from the Claude CLI per job (10 MB).
// Prevents a runaway/verbose LLM response from filling RAM.
const maxOutputBytes = 10 * 1024 * 1024

// initialLineBuffer is the scanner's starting buffer; it grows up to maxOutputBytes
// because a single stream-json line (a long result) can exceed bufio's 64 KB default.
const initialLineBuffer = 64 * 1024

// killWaitDelay bounds how long Wait blocks on stdout after the CLI is killed,
// so grandchildren holding the pipe cannot hang a cancelled job.
const killWaitDelay = 2 * time.Second

// ChunkWriter receives text chunks as they stream from the CLI.
type ChunkWriter interface {
	WriteChunk(text string)
}

// Run executes the Claude CLI and returns the complete result.
func Run(ctx context.Context, claudePath, model, prompt, systemPrompt string, w ChunkWriter) (string, error) {
	args := []string{
		"--print",
		"--verbose",
		"--model", model,
		"--output-format", "stream-json",
		"--dangerously-skip-permissions",
	}
	if systemPrompt != "" {
		args = append(args, "--system-prompt", systemPrompt)
	}
	// "--" stops a prompt like "--version" from being parsed as a CLI flag.
	args = append(args, "--", prompt)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(runCtx, claudePath, args...)
	cmd.Env = filteredEnv()
	cmd.WaitDelay = killWaitDelay

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("stdout pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("start claude: %w", err)
	}

	var finalResult string
	// One byte over the cap: N reaches zero only when the output really exceeds it.
	limited := &io.LimitedReader{R: stdout, N: maxOutputBytes + 1}
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, initialLineBuffer), maxOutputBytes)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}

		text, result, ok := parseLine(line)
		if !ok {
			continue
		}
		if result != "" {
			finalResult = result
		}
		if text != "" && w != nil {
			w.WriteChunk(text)
		}
	}

	readErr := scanner.Err()
	overLimit := limited.N == 0
	if readErr != nil || overLimit {
		// Stop the CLI: with nobody reading, it would block on a full pipe.
		cancel()
		_ = cmd.Wait()
		// A cancelled job surfaces here as a closed-pipe read error.
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if overLimit {
			return "", fmt.Errorf("claude output exceeds %d bytes", maxOutputBytes)
		}
		return "", fmt.Errorf("read claude output: %w", readErr)
	}

	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// The CLI often reports errors in stdout (JSON stream) rather than stderr.
		// Prefer finalResult when available as it contains the actual error message.
		detail := stderr.String()
		if detail == "" && finalResult != "" {
			detail = finalResult
		}
		return "", fmt.Errorf("claude exited: %w — %s", err, detail)
	}

	return finalResult, nil
}

// filteredEnv returns os.Environ() without variables starting with CLAUDE.
func filteredEnv() []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "CLAUDE") {
			filtered = append(filtered, kv)
		}
	}
	return filtered
}

// parseLine extracts the assistant text and/or final result from a JSON line.
func parseLine(line []byte) (text, result string, ok bool) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(line, &raw); err != nil {
		return "", "", false
	}

	var msgType string
	if err := json.Unmarshal(raw["type"], &msgType); err != nil {
		return "", "", false
	}

	switch msgType {
	case "assistant":
		// The CLI wraps content under message.content, not at the top level.
		var msg struct {
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(raw["message"], &msg); err != nil {
			return "", "", false
		}
		text = extractAssistantText(msg.Content)
		return text, "", true

	case "result":
		if err := json.Unmarshal(raw["result"], &result); err != nil {
			return "", "", false
		}
		return "", result, true
	}

	return "", "", false
}

// extractAssistantText iterates the content array and concatenates all "text" blocks.
func extractAssistantText(raw json.RawMessage) string {
	if raw == nil {
		return ""
	}

	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return ""
	}

	var sb strings.Builder
	for _, b := range blocks {
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	return sb.String()
}
