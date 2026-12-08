package job

import (
	"context"
	"time"
)

// Store persists and retrieves jobs.
type Store interface {
	Create(ctx context.Context, j *Job) error
	Get(ctx context.Context, id string) (*Job, error)
	// UpdateStatus returns ErrAlreadyTerminal, leaving the job untouched, when it already reached a final state.
	UpdateStatus(ctx context.Context, id string, status Status, result, errMsg string) error
	// MarkProcessing returns ErrJobNotQueued, leaving the job untouched, unless it is still queued.
	MarkProcessing(ctx context.Context, id string) error
	Delete(ctx context.Context, id string) error
	// ResetProcessing moves all "processing" jobs back to "queued" and returns their IDs.
	// Called at startup to recover jobs that were interrupted by a crash.
	ResetProcessing(ctx context.Context) ([]string, error)
	// List returns a page of jobs ordered by created_at DESC, plus the total count.
	List(ctx context.Context, limit, offset int) ([]*Job, int, error)
	// DeleteTerminalBefore deletes terminal jobs (completed, failed, cancelled) older than the given time.
	// Returns the number of deleted rows.
	DeleteTerminalBefore(ctx context.Context, before time.Time) (int64, error)
}
