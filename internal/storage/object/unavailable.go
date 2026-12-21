package objectstore

import (
	"context"
	"errors"
)

// ErrUnavailable is returned by every operation on Unavailable. It signals
// that this process was wired without object storage (see wiring.OpenMetadata)
// and reached a code path that needs it.
var ErrUnavailable = errors.New("object storage is not configured for this process")

// Unavailable is the object store for processes wired for metadata only. Every
// PutObject and GetObject fails loudly with ErrUnavailable so misuse is caught
// at the first data access instead of panicking or silently dropping data.
type Unavailable struct{}

// NewUnavailable returns the object store used by metadata-only wiring.
func NewUnavailable() *Unavailable { return &Unavailable{} }

// PutObject implements the object store interface by failing with
// ErrUnavailable: metadata-only wiring must never write object data.
func (Unavailable) PutObject(ctx context.Context, key string, data []byte) error {
	return ErrUnavailable
}

// GetObject implements the object store interface by failing with
// ErrUnavailable: metadata-only wiring must never read object data.
func (Unavailable) GetObject(ctx context.Context, key string, dataRange [2]uint64) ([]byte, error) {
	return nil, ErrUnavailable
}
