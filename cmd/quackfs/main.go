package main

import (
	"flag"
	"fmt"
	"os"

	"bazil.org/fuse"
	"bazil.org/fuse/fs"
	"github.com/vinimdocarmo/quackfs/internal/fsx"
	"github.com/vinimdocarmo/quackfs/internal/storage/wal"
	"github.com/vinimdocarmo/quackfs/internal/wiring"
	"github.com/vinimdocarmo/quackfs/pkg/logger"
)

func main() {
	// Initialize logger first thing
	log := logger.New(os.Stderr)

	homeDir, err := os.UserHomeDir()
	if err != nil {
		log.Fatal("Failed to get home directory", "error", err)
	}

	mountpoint := flag.String("mount", "", "Mount point for the FUSE filesystem")
	walPath := flag.String("wal-path", homeDir, "Directory for WAL Files")
	flag.Parse()

	if *mountpoint == "" {
		log.Info("Usage: ./quackfs -mount <mountpoint>")
		os.Exit(1)
	}

	fmt.Println(`
  __
>(o )___
 (  ._> /
  '---'
Differential Storage System for DuckDB
	`)

	sm, cleanup, err := wiring.Open(log)
	if err != nil {
		log.Fatal("Failed to open storage", "error", err)
	}
	defer cleanup()

	wm := wal.NewWALManager(*walPath, sm, log)

	// Mount the FUSE filesystem.
	c, err := fuse.Mount(*mountpoint, fuse.FSName("quackfs"))
	if err != nil {
		log.Fatal("Failed to mount FUSE", "error", err)
	}
	defer c.Close()

	log.Info("FUSE filesystem mounted", "mountpoint", *mountpoint)
	log.Info("Storing WAL File in", "path", *walPath)

	// Serve the filesystem. fs.Serve blocks until the filesystem is unmounted.
	if err := fs.Serve(c, fsx.NewFS(sm, wm, log)); err != nil {
		log.Fatal("Failed to serve FUSE FS", "error", err)
	}
}
