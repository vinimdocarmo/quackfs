package types

import (
	"errors"
	"fmt"
)

var ErrNotFound = errors.New("not found")

// ReadOnlyError reports that an operation was rejected because the Database
// File's Head pins it to one Snapshot, making the file read-only until the
// Head is removed.
type ReadOnlyError struct {
	// Filename is the read-only file, when known.
	Filename string
	// Head is the Version Tag of the Snapshot the Head points at, when known.
	Head string
}

// Error implements the error interface.
func (e *ReadOnlyError) Error() string {
	if e.Filename != "" {
		return fmt.Sprintf("%s is in read-only mode because a Head is set", e.Filename)
	}
	if e.Head != "" {
		return fmt.Sprintf("file with Head %q is in read-only mode because a Head is set", e.Head)
	}
	return "file is in read-only mode because a Head is set"
}
