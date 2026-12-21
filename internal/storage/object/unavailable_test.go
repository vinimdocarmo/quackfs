package objectstore

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnavailableRejectsPutAndGet(t *testing.T) {
	store := NewUnavailable()
	ctx := context.Background()

	err := store.PutObject(ctx, "any-key", []byte("data"))
	require.ErrorIs(t, err, ErrUnavailable)
	require.EqualError(t, err, "object storage is not configured for this process")

	_, err = store.GetObject(ctx, "any-key", [2]uint64{0, 4})
	require.ErrorIs(t, err, ErrUnavailable)
	require.EqualError(t, err, "object storage is not configured for this process")
}
