// Author: xiaolicheng
package fsatomic

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// pathMuMap provides deterministic in-process mutual exclusion per lock path
// in addition to OS-level cross-process flock/LockFileEx locking.
var (
	pathMuGuard sync.Mutex
	pathMus     = map[string]*sync.RWMutex{}
)

func getPathMutex(lockPath string) *sync.RWMutex {
	clean := filepath.Clean(lockPath)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	pathMuGuard.Lock()
	defer pathMuGuard.Unlock()
	m := pathMus[clean]
	if m == nil {
		m = &sync.RWMutex{}
		pathMus[clean] = m
	}
	return m
}

// FileLock holds both an in-process RWMutex and an OS-level cross-process file lock.
type FileLock struct {
	mu        *sync.RWMutex
	exclusive bool
	file      *os.File
}

// Lock acquires an in-process and cross-process lock on lockPath.
// Refuses symlink lock files to prevent local symlink-following attacks.
func Lock(lockPath string, exclusive bool) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(lockPath); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlink lock file: %s", filepath.Base(lockPath))
	}
	m := getPathMutex(lockPath)
	if exclusive {
		m.Lock()
	} else {
		m.RLock()
	}
	f, err := osLockFile(lockPath, exclusive)
	if err != nil {
		if exclusive {
			m.Unlock()
		} else {
			m.RUnlock()
		}
		return nil, err
	}
	return &FileLock{mu: m, exclusive: exclusive, file: f}, nil
}

// Unlock releases both the OS file lock and the in-process lock.
func (l *FileLock) Unlock() {
	if l == nil {
		return
	}
	if l.file != nil {
		osUnlockFile(l.file)
		l.file = nil
	}
	if l.mu != nil {
		if l.exclusive {
			l.mu.Unlock()
		} else {
			l.mu.RUnlock()
		}
		l.mu = nil
	}
}

// WithLock executes fn while holding lockPath (exclusive or shared).
func WithLock(lockPath string, exclusive bool, fn func() error) error {
	l, err := Lock(lockPath, exclusive)
	if err != nil {
		return err
	}
	defer l.Unlock()
	return fn()
}

// WriteFileAtomic writes data to a unique temp file in path's directory, fsyncs, and atomically renames it into place.
// Using os.CreateTemp eliminates fixed ".tmp" filename collisions across concurrent writers.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	base := filepath.Base(path)
	f, err := os.CreateTemp(dir, "."+base+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file for %s: %w", base, err)
	}
	tmpPath := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmpPath)
	}
	if err := f.Chmod(perm); err != nil {
		// On Windows Chmod may be partial; ignore only if file still usable, otherwise enforce best-effort.
		_ = os.Chmod(tmpPath, perm)
	}
	if _, err := f.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	_ = os.Chmod(tmpPath, perm)
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
