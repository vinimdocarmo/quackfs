package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"bazil.org/fuse"
	"bazil.org/fuse/fs"
	"github.com/google/uuid"
	"github.com/vinimdocarmo/quackfs/db/types"
	"github.com/vinimdocarmo/quackfs/internal/fsx"
	"github.com/vinimdocarmo/quackfs/internal/storage"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/internal/wiring"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

type request struct {
	File      string `json:"file"`
	Tag       string `json:"tag"`
	Target    string `json:"target"`
	DropReply bool   `json:"dropReply"`
}

type version struct {
	Tag       string    `json:"tag"`
	CreatedAt time.Time `json:"createdAt"`
}

func versions(ctx context.Context, manager *storage.Manager, file string) ([]version, error) {
	tags, err := manager.GetVersionTags(ctx, file)
	history := make([]version, 0, len(tags))
	if err != nil && !errors.Is(err, types.ErrNotFound) {
		return nil, err
	}
	for _, tag := range tags {
		history = append(history, version{Tag: tag.Tag, CreatedAt: tag.CreatedAt.Time})
	}
	return history, nil
}

func hasTag(history []version, tag string) bool {
	for _, entry := range history {
		if entry.Tag == tag {
			return true
		}
	}
	return false
}

type checkpointReceipt struct {
	Tag string `json:"tag"`
}

func mountOperations(manager *storage.Manager, walManager *wal.WALManager) http.Handler {
	mux := http.NewServeMux()
	operation := func(path string, call func(context.Context, request) (any, error)) {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			var req request
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
				http.Error(w, "Invalid request", http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
			defer cancel()
			result, err := call(ctx, req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
			if receipt, ok := result.(checkpointReceipt); ok && receipt.Tag != "" && req.DropReply {
				conn, _, err := http.NewResponseController(w).Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(result)
		})
	}
	operation("/history", func(ctx context.Context, req request) (any, error) {
		return versions(ctx, manager, req.File)
	})
	operation("/fork", func(ctx context.Context, req request) (any, error) {
		return true, manager.Clone(ctx, req.File, req.Target, req.Tag)
	})
	operation("/checkpoint", func(ctx context.Context, req request) (any, error) {
		id, named := strings.CutPrefix(req.Tag, "publish-")
		if _, err := uuid.Parse(id); !named || err != nil {
			return nil, errors.New("Named Checkpoint requires a publish- prefixed request UUID")
		}
		history, err := versions(ctx, manager, req.File)
		if err != nil {
			return nil, err
		}
		if !hasTag(history, req.Tag) {
			hasWAL, err := walManager.Exists(req.File + ".wal")
			if err != nil {
				return nil, err
			}
			if hasWAL {
				return nil, errors.New("Named Checkpoint requires a Database File without a WAL File")
			}
			checkpointErr := manager.Checkpoint(ctx, req.File, req.Tag)
			history, err = versions(ctx, manager, req.File)
			if err != nil {
				return nil, err
			}
			if !hasTag(history, req.Tag) {
				if checkpointErr != nil {
					return nil, fmt.Errorf("Version not confirmed: %w", checkpointErr)
				}
				return checkpointReceipt{}, nil
			}
		}
		return checkpointReceipt{Tag: req.Tag}, nil
	})
	return mux
}

func main() {
	log := logger.New(os.Stderr)
	if len(os.Args) != 2 {
		log.Fatal("Usage: mount <scratch directory>")
	}
	root := os.Args[1]
	manager, cleanup, err := wiring.Open(log)
	if err != nil {
		log.Fatal("Open storage", "error", err)
	}
	defer cleanup()

	conn, err := fuse.Mount(filepath.Join(root, "db"), fuse.FSName("quackfs-prototype"))
	if err != nil {
		log.Fatal("Mount FUSE", "error", err)
	}
	defer conn.Close()
	listener, err := net.Listen("unix", filepath.Join(root, "mount.sock"))
	if err != nil {
		log.Fatal("Listen for mount operations", "error", err)
	}
	walManager := wal.NewWALManager(filepath.Join(root, "wal"), manager, log)
	server := http.Server{Handler: mountOperations(manager, walManager), ReadHeaderTimeout: 5 * time.Second}
	defer server.Close()
	go server.Serve(listener)
	if err := fs.Serve(conn, fsx.NewFS(manager, walManager, log)); err != nil {
		log.Fatal("Serve FUSE", "error", err)
	}
}
