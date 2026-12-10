// replication-manager - Replication Manager Monitoring and CLI for MariaDB and MySQL
// Copyright 2017-2026 SIGNAL18 CLOUD SAS
// This source code is licensed under the GNU General Public License, version 3.

package cdc

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"syscall"
)

// The spool of a build's parts (CDC_S3_STREAM.md, "The load speed of a build", 3): a part of a
// gigabyte is never held in the plugin's memory. The publisher writes each destination partition's
// rows of the part being cut into a file of its own as they are encoded; the part's files are then
// mapped (mmap) and handed to the upload, which compresses them into the checkpoint, and released
// (unmapped, removed) once the upload ended. The reader extracts a large entry of a checkpoint into
// a file of its own, mapped likewise, released once the checkpoint is applied. The mapped pages are
// the file's (the page cache, reclaimable), never the heap's. The spool directory is emptied at
// the plugin's start (a crash leaves files behind).

// spoolDir is the directory of this process's spooled parts (<config>.spool beside the plugin's
// TOML), set at start; "" holds the parts in memory (tests, a capture without a directory).
var spoolDir string

// spoolMinBytes: a checkpoint entry the reader extracts into the spool rather than memory
const spoolMinBytes = 16 << 20

// spoolBuffer: the write buffer of one spooled partition file
const spoolBuffer = 64 << 10

// spoolBytes: the bytes spooled now (the publisher's and the reader's files not released), for
// the status and the bound
var spoolBytes atomic.Int64

// spooled: the mapped files of a files map handed out (by its identity), released together
var (
	spooledMu sync.Mutex
	spooled   = map[uintptr][]*spoolFile{}
	spoolSeq  atomic.Int64
)

// initSpool empties the spool directory dir and makes it this process's.
func initSpool(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}
	spoolDir = dir
	return nil
}

// spoolFile is one spooled file: written through its buffer, then mapped.
type spoolFile struct {
	path string
	f    *os.File
	w    *bufio.Writer
	n    int64
	data []byte // mapped, once closed
}

// newSpoolFile creates a spool file (its name unique in the process).
func newSpoolFile() (*spoolFile, error) {
	path := filepath.Join(spoolDir, fmt.Sprintf("%d-%d.tsv", os.Getpid(), spoolSeq.Add(1)))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0640)
	if err != nil {
		return nil, err
	}
	return &spoolFile{path: path, f: f, w: bufio.NewWriterSize(f, spoolBuffer)}, nil
}

func (s *spoolFile) Write(b []byte) (int, error) {
	n, err := s.w.Write(b)
	s.n += int64(n)
	spoolBytes.Add(int64(n))
	return n, err
}

// seal flushes the file and closes its descriptor (a part queued on disk holds none); mapped
// opens it again.
func (s *spoolFile) seal() error {
	if s.f == nil {
		return nil
	}
	if err := s.w.Flush(); err != nil {
		return err
	}
	err := s.f.Close()
	s.f = nil
	return err
}

// mapped flushes the file and maps it read-only: its bytes, valid until release.
func (s *spoolFile) mapped() ([]byte, error) {
	if s.f == nil { // sealed
		f, err := os.Open(s.path)
		if err != nil {
			return nil, err
		}
		s.f = f
	} else if err := s.w.Flush(); err != nil {
		return nil, err
	}
	if s.n == 0 {
		return []byte{}, nil
	}
	data, err := syscall.Mmap(int(s.f.Fd()), 0, int(s.n), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("mmap of %s: %w", s.path, err)
	}
	s.data = data
	return data, nil
}

// release unmaps and removes the file.
func (s *spoolFile) release() {
	if s.data != nil {
		syscall.Munmap(s.data)
		s.data = nil
	}
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	os.Remove(s.path)
	spoolBytes.Add(-s.n)
	s.n = 0
}

// filesKey is the identity of a files map.
func filesKey(files map[string][]byte) uintptr {
	if files == nil {
		return 0
	}
	return reflect.ValueOf(files).Pointer()
}

// holdSpool records that files holds the mapped spool files sf: released by releaseSpool(files).
func holdSpool(files map[string][]byte, sf []*spoolFile) {
	if len(sf) == 0 || files == nil {
		return
	}
	spooledMu.Lock()
	spooled[filesKey(files)] = append(spooled[filesKey(files)], sf...)
	spooledMu.Unlock()
}

// releaseSpool releases the spool files files holds (none: nothing): called once the files are
// written into the transport (publisher) or applied (reader), whatever the outcome.
func releaseSpool(files map[string][]byte) {
	if files == nil {
		return
	}
	k := filesKey(files)
	spooledMu.Lock()
	sf := spooled[k]
	delete(spooled, k)
	spooledMu.Unlock()
	for _, s := range sf {
		s.release()
	}
}
