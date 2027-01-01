package dao

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Laisky/errors/v2"

	"go.mongodb.org/mongo-driver/bson"
)

const (
	uploadReceiptFileID = "file_id"
	uploadReceiptSize   = "file_size"
)

// UploadFileMetadata is the existing post-success upload receipt, not a
// billing receipt or the uploaded content. Every successful Telegram upload
// may create its own receipt, including repeated Arweave transaction IDs.
type UploadFileMetadata struct {
	CreatedAt   time.Time
	FileID      string
	Size        int
	TelegramUID int64
}

func (m UploadFileMetadata) mongoDocument() bson.M {
	return bson.M{fieldCreatedAt: m.CreatedAt, uploadReceiptFileID: m.FileID, uploadReceiptSize: m.Size, fieldTelegramUid: m.TelegramUID}
}

// UploadMetadataWriter persists one append-only receipt after the paid upload.
type UploadMetadataWriter interface {
	Append(context.Context, UploadFileMetadata) error
}

// ErrUploadMetadataAdmissionClosed is returned before charging a new Telegram
// upload when its receipt writer is draining.
var ErrUploadMetadataAdmissionClosed = errors.New("Telegram uploads are temporarily unavailable")

// uploadMetadataGate tracks the full paid operation and detached receipt write.
// The zero value is open. No new admission is allowed after drain begins.
type uploadMetadataGate struct {
	mu       sync.Mutex
	closed   bool
	active   int
	idle     chan struct{}
	failures atomic.Uint64
}

func (g *uploadMetadataGate) enter() (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, ErrUploadMetadataAdmissionClosed
	}
	if g.active == 0 {
		g.idle = make(chan struct{})
	}
	g.active++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.active--
			if g.active == 0 {
				close(g.idle)
			}
		})
	}, nil
}

func (g *uploadMetadataGate) drain(ctx context.Context) (uint64, error) {
	g.mu.Lock()
	g.closed = true
	idle := g.idle
	if g.active == 0 {
		g.mu.Unlock()
		return g.failures.Load(), nil
	}
	g.mu.Unlock()
	select {
	case <-idle:
		return g.failures.Load(), nil
	case <-ctx.Done():
		return g.failures.Load(), ctx.Err()
	}
}

// DrainUploadMetadata stops new paid Telegram uploads and waits for accepted
// operations and their receipts. It never blocks unbilled/direct API uploads.
// Any nonzero failure count requires operator reconciliation before migration.
func (d *Upload) DrainUploadMetadata(ctx context.Context) (uint64, error) {
	return d.metadataGate.drain(ctx)
}
