package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/claudegate/claudegate/internal/job"
)

// sseHeartbeat is the interval between ": ping" comments that keep idle streams alive.
var sseHeartbeat = 15 * time.Second

// sseWriteTimeout bounds each write, so a client that stops reading cannot pin the handler.
var sseWriteTimeout = 30 * time.Second

// StreamSSE handles GET /api/v1/jobs/{id}/sse.
// It streams server-sent events for the job until it completes or the client disconnects.
func (h *Handler) StreamSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming not supported")
		return
	}

	id := r.PathValue("id")

	j, err := h.store.Get(r.Context(), id)
	if errors.Is(err, job.ErrJobNotFound) {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get job")
		return
	}

	stream := sseStream{w: w, flusher: flusher, deadlines: http.NewResponseController(w)}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// If already terminal, send the result event and close immediately.
	if j.Status.IsTerminal() {
		_ = stream.writeEvent("result", j) // the stream ends here either way
		return
	}

	ch := h.queue.Subscribe(id)
	defer h.queue.Unsubscribe(id, ch)

	// A cancel or completion between the first read and the subscription had no subscriber to notify.
	j, err = h.store.Get(r.Context(), id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to get job")
		return
	}
	if j.Status.IsTerminal() {
		_ = stream.writeEvent("result", j) // the stream ends here either way
		return
	}

	// Send the current status so the client has an initial state.
	if err := stream.writeEvent("status", j); err != nil {
		return
	}

	heartbeat := time.NewTicker(sseHeartbeat)
	defer heartbeat.Stop()

	for {
		select {
		case <-heartbeat.C:
			if err := stream.write(": ping\n\n"); err != nil {
				return
			}
		case event, open := <-ch:
			if !open {
				return
			}
			if err := stream.write(fmt.Sprintf("event: %s\ndata: %s\n\n", event.Event, event.Data)); err != nil {
				return
			}
		case <-r.Context().Done():
			return
		}
	}
}

type sseStream struct {
	w         http.ResponseWriter
	flusher   http.Flusher
	deadlines *http.ResponseController
}

// writeEvent serialises data as JSON and writes a single SSE event frame.
func (s sseStream) writeEvent(event string, data any) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", event, err)
	}
	return s.write(fmt.Sprintf("event: %s\ndata: %s\n\n", event, payload))
}

// write pushes the deadline before each frame: the server's WriteTimeout, counted
// from the request start, would otherwise cut the stream of a long job.
func (s sseStream) write(frame string) error {
	if err := s.deadlines.SetWriteDeadline(time.Now().Add(sseWriteTimeout)); err != nil {
		slog.Warn("sse: cannot extend write deadline, server WriteTimeout applies", "error", err)
	}
	if _, err := io.WriteString(s.w, frame); err != nil {
		return fmt.Errorf("write sse frame: %w", err)
	}
	s.flusher.Flush()
	return nil
}
