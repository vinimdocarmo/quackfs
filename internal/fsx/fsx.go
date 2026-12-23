package fsx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
	"time"

	"bazil.org/fuse"
	"bazil.org/fuse/fs"
	"github.com/charmbracelet/log"
	"github.com/vinimdocarmo/quackfs/db/sqlc"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
)

// fileStore is what fsx needs to assemble and manage Database Files.
type fileStore interface {
	SizeOf(ctx context.Context, filename string) (uint64, error)
	InsertDatabaseFile(ctx context.Context, name string) (uint64, error)
	GetAllDatabaseFiles(ctx context.Context) ([]sqlc.DatabaseFile, error)
	ReadFile(ctx context.Context, filename string, offset uint64, size uint64) ([]byte, error)
	WriteFile(ctx context.Context, filename string, data []byte, offset uint64) error
}

// walStore is what fsx needs to manage WAL Files.
type walStore interface {
	CheckWritable(ctx context.Context, filename string) error
	Create(ctx context.Context, filename string) error
	Exists(filename string) (bool, error)
	GetFileSize(filename string) (uint64, error)
	GetModTime(filename string) (time.Time, error)
	ListWALFiles() ([]string, error)
	Remove(ctx context.Context, filename string) error
	Read(filename string, offset uint64, size uint64) ([]byte, error)
	Sync(filename string) error
	Write(ctx context.Context, filename string, data []byte, offset uint64) (int, error)
}

// FS implements the FUSE filesystem.
type FS struct {
	sm  *storage.Manager
	log *log.Logger
	wm  *wal.WALManager
}

// Check interface satisfied
var _ fs.FS = (*FS)(nil)

// NewFS returns a FUSE filesystem over already-constructed storage and WAL
// managers: it is a thin FUSE layer, with the composition of its dependencies
// owned by the caller (see the wiring package). The logger is prefixed for
// fsx so its output is distinguishable from other components.
func NewFS(sm *storage.Manager, wm *wal.WALManager, log *log.Logger) *FS {
	l := log.With()
	l.SetPrefix("📄 fsx")

	return &FS{
		sm:  sm,
		log: l,
		wm:  wm,
	}
}

func (fs *FS) Root() (fs.Node, error) {
	return Dir{
		sm:  fs.sm,
		log: fs.log,
		wm:  fs.wm,
	}, nil
}

type Dir struct {
	sm  fileStore
	log *log.Logger
	wm  walStore
}

var _ fs.Node = (*Dir)(nil)
var _ fs.NodeRequestLookuper = (*Dir)(nil)
var _ fs.HandleReadDirAller = (*Dir)(nil)
var _ fs.NodeCreater = (*Dir)(nil)
var _ fs.NodeRemover = (*Dir)(nil)

func (dir Dir) Attr(ctx context.Context, a *fuse.Attr) error {
	dir.log.Debug("Getting directory attributes")
	now := time.Now()
	a.Mode = os.ModeDir | 0755
	a.Atime = now
	a.Mtime = now
	a.Ctime = now
	a.Valid = 1 * time.Second
	return nil
}

func (dir Dir) Lookup(ctx context.Context, req *fuse.LookupRequest, resp *fuse.LookupResponse) (fs.Node, error) {
	name := req.Name
	dir.log.Debug("Looking up file", "name", name)

	if !checkValidExtension(name) {
		dir.log.Error("File has invalid extension", "name", name)
		return nil, syscall.ENOENT
	}

	if wal.IsWALFile(name) {
		if err := checkWALVisible(ctx, dir.wm, name); err != nil {
			return nil, err
		}

		exists, err := dir.wm.Exists(name)
		if err != nil {
			dir.log.Error("Failed to check if WAL File exists", "name", name, "error", err)
			return nil, err
		}

		if !exists {
			return nil, syscall.ENOENT
		}

		// The size itself is not used — Attr fetches it fresh — but the
		// probe is kept as an additional existence/error check.
		if _, err := dir.wm.GetFileSize(name); err != nil {
			dir.log.Error("Failed to get WAL File size", "name", name, "error", err)
			return nil, err
		}

		modTime, err := dir.wm.GetModTime(name)
		if err != nil {
			dir.log.Error("Failed to get WAL File mod time", "name", name, "error", err)
			return nil, err
		}

		now := time.Now()
		file := &walFile{
			name:     name,
			created:  modTime,
			modified: modTime,
			accessed: now,
			wm:       dir.wm,
			log:      dir.log,
		}

		resp.EntryValid = 0
		return file, nil
	}

	_, err := dir.sm.SizeOf(ctx, name)
	if err != nil {
		if err == types.ErrNotFound {
			return nil, syscall.ENOENT
		}
		return nil, err
	}

	now := time.Now()
	file := &dbFile{
		name:     name,
		created:  now,
		modified: now,
		accessed: now,
		sm:       dir.sm,
		log:      dir.log,
	}

	return file, nil
}

func (dir Dir) ReadDirAll(ctx context.Context) ([]fuse.Dirent, error) {
	dir.log.Debug("Reading directory contents")
	all := []fuse.Dirent{}

	files, err := dir.sm.GetAllDatabaseFiles(ctx)
	if err != nil {
		dir.log.Error("Failed to read directory from database", "error", err)
		return nil, err
	}

	for _, file := range files {
		if wal.IsWALFile(file.Name) {
			continue
		}
		all = append(all, fuse.Dirent{Name: file.Name, Type: fuse.DT_File})
	}

	walFiles, err := dir.wm.ListWALFiles()
	if err != nil {
		dir.log.Error("Failed to list WAL Files", "error", err)
		return nil, err
	}

	for _, walName := range walFiles {
		if err := checkWALVisible(ctx, dir.wm, walName); err != nil {
			if err == syscall.ENOENT {
				continue
			}
			return nil, err
		}
		all = append(all, fuse.Dirent{Name: walName, Type: fuse.DT_File})
	}

	dir.log.Debug("Directory read complete", "totalFiles", len(all))
	return all, nil
}

func (dir Dir) Remove(ctx context.Context, req *fuse.RemoveRequest) error {
	dir.log.Debug("Directory received remove request", "name", req.Name)

	// For directories, we would check req.Dir, but we don't support directory removal yet
	if req.Dir {
		dir.log.Warn("Directory removal not supported", "name", req.Name)
		return syscall.ENOSYS // Operation not supported
	}

	if !checkValidExtension(req.Name) {
		dir.log.Error("File has invalid extension", "name", req.Name)
		return syscall.EINVAL
	}

	if !wal.IsWALFile(req.Name) {
		dir.log.Error("File removal is only supported for WAL Files for now", "name", req.Name)
		return syscall.ENOSYS
	}

	err := dir.wm.Remove(ctx, req.Name)
	if err != nil {
		dir.log.Error("Failed to remove WAL File", "name", req.Name, "error", err)
		return mutationError(ctx, err)
	}

	dir.log.Info("WAL File removed successfully", "name", req.Name)
	return nil
}

func (dir Dir) Create(ctx context.Context, req *fuse.CreateRequest, resp *fuse.CreateResponse) (fs.Node, fs.Handle, error) {
	dir.log.Info("Creating file", "filename", req.Name, "flags", req.Flags, "mode", req.Mode)

	if !checkValidExtension(req.Name) {
		dir.log.Info("Rejecting file with invalid extension", "filename", req.Name)
		return nil, nil, syscall.EINVAL
	}

	if wal.IsWALFile(req.Name) {
		dir.log.Info("Creating WAL File", "filename", req.Name)

		err := dir.wm.Create(ctx, req.Name)
		if err != nil {
			dir.log.Error("Failed to create WAL File", "name", req.Name, "error", err)
			return nil, nil, mutationError(ctx, err)
		}

		now := time.Now()
		file := &walFile{
			name:     req.Name,
			created:  now,
			modified: now,
			accessed: now,
			wm:       dir.wm,
			log:      dir.log,
		}

		resp.EntryValid = 0
		resp.Flags |= fuse.OpenDirectIO
		dir.log.Debug("WAL File created successfully", "filename", req.Name)
		return file, file, nil
	}

	_, err := dir.sm.InsertDatabaseFile(ctx, req.Name)
	if err != nil {
		dir.log.Error("Failed to insert file into database", "name", req.Name, "error", err)
		return nil, nil, err
	}

	now := time.Now()
	file := &dbFile{
		name:     req.Name,
		created:  now,
		modified: now,
		accessed: now,
		sm:       dir.sm,
		log:      dir.log,
	}

	resp.Flags |= fuse.OpenDirectIO
	dir.log.Debug("File created successfully", "filename", req.Name)
	return file, file, nil
}

// checkValidExtension checks if the file has a valid extension (.duckdb or .duckdb.wal)
func checkValidExtension(filename string) bool {
	return storage.IsValidFileName(filename)
}

func isReadOnly(err error) bool {
	var readOnlyErr *types.ReadOnlyError
	return errors.As(err, &readOnlyErr)
}

// mutationError maps a storage-layer mutation failure to an errno: EROFS
// when a Head pin rejects the mutation, EINTR when the request was
// interrupted.
func mutationError(ctx context.Context, err error) error {
	if isReadOnly(err) {
		return syscall.EROFS
	}
	return interruptError(ctx, err)
}

func checkWALVisible(ctx context.Context, wm walStore, filename string) error {
	err := wm.CheckWritable(ctx, filename)
	if isReadOnly(err) {
		return syscall.ENOENT
	}
	return interruptError(ctx, err)
}

// interruptError maps a failure from a canceled request to EINTR. bazil
// cancels request contexts on FUSE_INTERRUPT, and the client restarts its
// syscall after EINTR; any other errno would surface the interrupt as a
// spurious EIO.
func interruptError(ctx context.Context, err error) error {
	if err != nil && ctx.Err() != nil {
		return syscall.EINTR
	}
	return err
}

// walFile is a FUSE node for a WAL File. Its contents are managed
// entirely by the WAL manager; it deliberately holds no storage manager.
type walFile struct {
	name     string
	created  time.Time
	modified time.Time
	accessed time.Time
	wm       walStore
	log      *log.Logger
}

var _ fs.Node = (*walFile)(nil)
var _ fs.NodeOpener = (*walFile)(nil)
var _ fs.NodeSetattrer = (*walFile)(nil)
var _ fs.HandleReader = (*walFile)(nil)
var _ fs.HandleWriter = (*walFile)(nil)
var _ fs.NodeFsyncer = (*walFile)(nil)
var _ fs.HandleReleaser = (*walFile)(nil)

// Open returns the node itself as the handle, so the same method serves both
// the handle-level and node-level FUSE_POLL dispatch in bazil.org/fuse.
var _ fs.NodePoller = (*walFile)(nil)
var _ fs.HandlePoller = (*walFile)(nil)

func (f *walFile) Attr(ctx context.Context, a *fuse.Attr) error {
	f.log.Debug("Getting file attributes", "name", f.name)

	if err := checkWALVisible(ctx, f.wm, f.name); err != nil {
		return err
	}
	a.Valid = 0

	size, err := f.wm.GetFileSize(f.name)
	if err != nil {
		f.log.Error("Failed to get WAL File size", "name", f.name, "error", err)
		return err
	}

	modTime, err := f.wm.GetModTime(f.name)
	if err != nil {
		if os.IsNotExist(err) {
			a.Mode = 0644
			a.Size = 0
			a.Mtime = f.modified
			a.Ctime = f.created
			a.Atime = f.accessed
			return nil
		}
		f.log.Error("Failed to get WAL File mod time", "name", f.name, "error", err)
		return err
	}

	a.Mode = 0644
	a.Size = size
	a.Mtime = modTime
	a.Ctime = modTime
	a.Atime = time.Now()

	f.log.Debug("Retrieved WAL File attributes", "name", f.name, "size", a.Size)
	return nil
}

func (f *walFile) Open(ctx context.Context, req *fuse.OpenRequest, resp *fuse.OpenResponse) (fs.Handle, error) {
	f.log.Debug("Opening file", "name", f.name, "flags", req.Flags)

	if err := checkWALVisible(ctx, f.wm, f.name); err != nil {
		return nil, err
	}
	resp.Flags |= fuse.OpenDirectIO
	return f, nil
}

func (f *walFile) Setattr(ctx context.Context, req *fuse.SetattrRequest, resp *fuse.SetattrResponse) error {
	if !req.Valid.Size() {
		return nil
	}

	// Reject truncation of a pinned WAL File, mirroring the Database File write
	// guard. For an unpinned WAL File there is no truncate operation — the
	// backing WAL is append/remove-only — so refuse the size change instead of
	// reporting a success that left the file size unchanged.
	if err := f.wm.CheckWritable(ctx, f.name); err != nil {
		return mutationError(ctx, err)
	}
	return syscall.EOPNOTSUPP
}

func (f *walFile) Read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse) error {
	f.log.Debug("Reading file", "name", f.name, "offset", req.Offset, "size", req.Size)

	if err := checkWALVisible(ctx, f.wm, f.name); err != nil {
		return err
	}
	data, err := f.wm.Read(f.name, uint64(req.Offset), uint64(req.Size))
	if err != nil {
		f.log.Error("Failed to read WAL File", "name", f.name, "error", err)
		return err
	}
	resp.Data = data
	f.log.Debug("Read successful for WAL File", "name", f.name, "bytesRead", len(resp.Data))
	return nil
}

func (f *walFile) Write(ctx context.Context, req *fuse.WriteRequest, resp *fuse.WriteResponse) error {
	f.log.Info("Writing WAL File", "name", f.name, "size", len(req.Data), "offset", req.Offset, "flags", req.FileFlags)
	bytesWritten, err := f.wm.Write(ctx, f.name, req.Data, uint64(req.Offset))
	if err != nil {
		f.log.Error("Failed to write WAL File", "name", f.name, "error", err)
		return mutationError(ctx, fmt.Errorf("failed to write WAL data: %w", err))
	}

	f.modified = time.Now()

	resp.Size = bytesWritten
	f.log.Debug("Write successful for WAL File", "name", f.name, "bytesWritten", resp.Size)
	return nil
}

func (f *walFile) Release(ctx context.Context, req *fuse.ReleaseRequest) error {
	f.log.Debug("Releasing file", "name", f.name, "flags", req.Flags)
	return nil
}

func (f *walFile) Fsync(ctx context.Context, req *fuse.FsyncRequest) error {
	f.log.Debug("Syncing file", "name", f.name)

	err := f.wm.Sync(f.name)
	if err != nil {
		f.log.Error("Failed to sync WAL File", "name", f.name, "error", err)
		return err
	}

	return nil
}

// Poll answers FUSE_POLL with ENOSYS. This is deliberate and load-bearing:
// see the full rationale on dbFile.Poll.
func (f *walFile) Poll(ctx context.Context, req *fuse.PollRequest, resp *fuse.PollResponse) error {
	return syscall.ENOSYS
}

// dbFile is a FUSE node for a Database File. Its contents are assembled by the
// storage manager; it deliberately holds no WAL manager.
type dbFile struct {
	name       string
	created    time.Time
	modifiedMu sync.Mutex
	modified   time.Time
	accessed   time.Time
	sm         fileStore
	log        *log.Logger
}

var _ fs.Node = (*dbFile)(nil)
var _ fs.NodeOpener = (*dbFile)(nil)
var _ fs.HandleReader = (*dbFile)(nil)
var _ fs.HandleWriter = (*dbFile)(nil)
var _ fs.NodeFsyncer = (*dbFile)(nil)
var _ fs.HandleReleaser = (*dbFile)(nil)

// Open returns the node itself as the handle, so the same method serves both
// the handle-level and node-level FUSE_POLL dispatch in bazil.org/fuse.
var _ fs.NodePoller = (*dbFile)(nil)
var _ fs.HandlePoller = (*dbFile)(nil)

func (f *dbFile) Attr(ctx context.Context, a *fuse.Attr) error {
	f.log.Debug("Getting file attributes", "name", f.name)

	size, err := f.sm.SizeOf(ctx, f.name)
	if err != nil {
		f.log.Error("Failed to get file size", "name", f.name, "error", err)
		return err
	}

	a.Mode = 0644
	a.Size = size
	f.modifiedMu.Lock()
	a.Mtime = f.modified
	f.modifiedMu.Unlock()
	a.Ctime = f.created
	a.Atime = f.accessed
	// Another process can change the visible size by switching heads.
	a.Valid = 0

	f.log.Debug("Retrieved file attributes", "name", f.name, "size", a.Size)
	return nil
}

func (f *dbFile) Open(ctx context.Context, req *fuse.OpenRequest, resp *fuse.OpenResponse) (fs.Handle, error) {
	f.log.Debug("Opening file", "name", f.name, "flags", req.Flags)

	// Database File contents can change externally when Heads are switched via
	// op. Bypass the kernel page cache so open handles observe the change.
	resp.Flags |= fuse.OpenDirectIO

	return f, nil
}

func (f *dbFile) Read(ctx context.Context, req *fuse.ReadRequest, resp *fuse.ReadResponse) error {
	f.log.Debug("Reading file", "name", f.name, "offset", req.Offset, "size", req.Size)

	data, err := f.sm.ReadFile(ctx, f.name, uint64(req.Offset), uint64(req.Size))
	if err != nil {
		f.log.Error("Failed to read data", "name", f.name, "error", err)
		if err == types.ErrNotFound {
			return syscall.ENOENT
		}
		return err
	}

	resp.Data = data
	f.log.Debug("Read successful", "name", f.name, "bytesRead", len(resp.Data))
	return nil
}

func (f *dbFile) Write(ctx context.Context, req *fuse.WriteRequest, resp *fuse.WriteResponse) error {
	f.log.Info("Writing to Database File", "name", f.name, "size", len(req.Data), "offset", req.Offset, "flags", req.FileFlags)
	err := f.sm.WriteFile(ctx, f.name, req.Data, uint64(req.Offset))
	if err != nil {
		f.log.Error("Failed to write data", "name", f.name, "error", err)
		return mutationError(ctx, fmt.Errorf("failed to write data: %w", err))
	}

	f.modifiedMu.Lock()
	f.modified = time.Now()
	f.modifiedMu.Unlock()

	resp.Size = len(req.Data)
	f.log.Debug("Write successful", "name", f.name, "bytesWritten", resp.Size)
	return nil
}

func (f *dbFile) Release(ctx context.Context, req *fuse.ReleaseRequest) error {
	f.log.Debug("Releasing file", "name", f.name, "flags", req.Flags)
	return nil
}

func (f *dbFile) Fsync(ctx context.Context, req *fuse.FsyncRequest) error {
	f.log.Debug("Syncing file", "name", f.name)

	return nil
}

// Poll answers FUSE_POLL with ENOSYS, and it must stay that way. Do not
// "fix" this into real poll support without understanding what it protects.
//
// Background: any open() of a file on this mount makes the Go runtime
// netpoller epoll_ctl(ADD) the file. On FUSE — unlike normal filesystems,
// where epoll_ctl fails fast with EPERM — the kernel instead sends a
// synchronous FUSE_POLL request to this very process. If a GC stop-the-world
// begins while a thread is parked inside that epoll_ctl, the STW waits for
// the thread, the thread waits for a FUSE_POLL reply, and only the frozen
// runtime could produce that reply: a permanent, self-inflicted deadlock
// (unkillable D-state process, stale mount, leaked DB backends).
//
// Answering ENOSYS is the escape hatch the kernel provides: after the first
// ENOSYS it sets the connection's no_poll flag and stops translating epoll
// operations on FUSE files into server round-trips. bazil.org/fuse's
// fallback (DefaultPollMask, fs/serve.go) keeps that window open forever,
// which is why this method exists and why it returns ENOSYS and nothing
// else. See TestCreateWithConcurrentGCDoesNotDeadlock in fsx_test.go, which
// pins this behavior.
func (f *dbFile) Poll(ctx context.Context, req *fuse.PollRequest, resp *fuse.PollResponse) error {
	return syscall.ENOSYS
}
