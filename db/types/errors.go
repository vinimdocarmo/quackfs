package types

import (
	"errors"
	"fmt"
)

var ErrNotFound = errors.New("not found")

// ReadOnlyError reports that an operation was rejected because the file's
// head pins it to one publication, making the file read-only until the head
// is removed.
type ReadOnlyError struct {
	// Filename is the read-only file, when known.
	Filename string
	// Head is the version tag the head points at, when known.
	Head string
}

// Error implements the error interface.
func (e *ReadOnlyError) Error() string {
	if e.Filename != "" {
		return fmt.Sprintf("%s is in read-only mode because a head is set", e.Filename)
	}
	if e.Head != "" {
		return fmt.Sprintf("file with head %q is in read-only mode because a head is set", e.Head)
	}
	return "file is in read-only mode because a head is set"
}
