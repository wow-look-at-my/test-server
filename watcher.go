// pollInterval is how often a pollWatcher rescans.

package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
)

// pollInterval is how often a pollWatcher rescans.
const pollInterval = 100 * time.Millisecond

// treeWatcher is the part of a filesystem watcher that runWatcher drives.
type treeWatcher struct {
	Events <-chan fsnotify.Event
	Errors <-chan error
	Add    func(path string) error
	Close  func() error
}

// openWatcher returns the watcher from open, or a pollWatcher when the kernel
// has no inotify. A cosmo binary always compiles fsnotify's inotify backend,
// so it reaches this ENOSYS when it runs on a macOS or Windows host.
func openWatcher(open func() (*fsnotify.Watcher, error), interval time.Duration) (*treeWatcher, error) {
	w, err := open()
	if errors.Is(err, syscall.ENOSYS) {
		log.Printf("test-server: no inotify on this host, polling for changes every %s", interval)
		p := newPollWatcher(interval)
		return &treeWatcher{p.Events, p.Errors, p.Add, p.Close}, nil
	}
	if err != nil {
		return nil, err
	}
	return &treeWatcher{w.Events, w.Errors, w.Add, w.Close}, nil
}

// watchTree watches the tree rooted at root until ctx ends. See runWatcher.
func watchTree(ctx context.Context, root string, followSymlinks bool, debounce time.Duration, hub *reloadHub) error {
	w, err := openWatcher(fsnotify.NewWatcher, pollInterval)
	if err != nil {
		return fmt.Errorf("new watcher: %w", err)
	}
	defer w.Close()
	return runWatcher(ctx, w, root, followSymlinks, debounce, hub)
}

// runWatcher walks the tree rooted at root, registers every directory with w,
// and broadcasts a reload to hub whenever anything changes. New directories
// discovered at runtime are automatically added to the watch set. Events are
// debounced so a batch of saves produces one reload.
//
// Debounce is trailing-edge: the timer resets on every incoming event, so
// the broadcast fires `debounce` after events *stop*, not after the first
// event. The broadcast carries the list of changed files accumulated over
// the window — paths relative to root, forward-slash separated.
func runWatcher(ctx context.Context, w *treeWatcher, root string, followSymlinks bool, debounce time.Duration, hub *reloadHub) error {
	addDir := func(dir string) {
		if err := w.Add(dir); err != nil {
			log.Printf("watch add %s: %v", dir, err)
		}
	}

	if err := walkDirs(root, followSymlinks, addDir); err != nil {
		return fmt.Errorf("walk: %w", err)
	}

	var pending []reloadEvent
	timer := time.NewTimer(debounce)
	timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case ev, ok := <-w.Events:
			if !ok {
				return nil
			}
			if shouldIgnoreEvent(ev.Name) {
				continue
			}
			if ev.Op&fsnotify.Create != 0 {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					_ = walkDirs(ev.Name, followSymlinks, addDir)
				}
			}
			pending = append(pending, reloadEvent{
				Path: relPathForWire(root, ev.Name),
				Op:   opString(ev.Op),
			})
			// Always reset to implement trailing-edge debounce: the window extends as
			// long as events keep arriving.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(debounce)

		case <-timer.C:
			if len(pending) > 0 {
				for _, ev := range pending {
					log.Printf("test-server: changed %s (%s)", ev.Path, ev.Op)
				}
				log.Printf("test-server: reloading (%d file(s))", len(pending))
				hub.broadcast(pending)
				pending = nil
			}

		case err, ok := <-w.Errors:
			if !ok {
				return nil
			}
			log.Printf("watcher error: %v", err)
		}
	}
}

// opString renders an fsnotify.Op as a pipe-joined list of set bits (e.g.
// "CREATE|WRITE"). Order is fixed so identical ops always stringify the
// same way. Returns "UNKNOWN" for an all-zero Op, which shouldn't happen
// but keeps the wire format non-empty.
func opString(op fsnotify.Op) string {
	var parts []string
	if op&fsnotify.Create != 0 {
		parts = append(parts, "CREATE")
	}
	if op&fsnotify.Write != 0 {
		parts = append(parts, "WRITE")
	}
	if op&fsnotify.Remove != 0 {
		parts = append(parts, "REMOVE")
	}
	if op&fsnotify.Rename != 0 {
		parts = append(parts, "RENAME")
	}
	if op&fsnotify.Chmod != 0 {
		parts = append(parts, "CHMOD")
	}
	if len(parts) == 0 {
		return "UNKNOWN"
	}
	return strings.Join(parts, "|")
}

// relPathForWire returns path relative to root with forward-slash separators,
// suitable for logging and the SSE JSON payload.
func relPathForWire(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return filepath.ToSlash(path)
	}
	return filepath.ToSlash(rel)
}

// walkDirs walks the tree rooted at root and invokes add(dir) for every
// directory it finds.
func walkDirs(root string, followSymlinks bool, add func(string)) error {
	visited := make(map[string]bool)
	return walkDirsRec(root, followSymlinks, add, visited)
}

func walkDirsRec(dir string, followSymlinks bool, add func(string), visited map[string]bool) error {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		log.Printf("walk eval %s: %v", dir, err)
		return nil
	}
	if visited[real] {
		return nil
	}
	visited[real] = true

	add(dir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("walk read %s: %v", dir, err)
		return nil
	}
	for _, e := range entries {
		name := e.Name()
		if name == ".git" || name == "node_modules" {
			continue
		}
		path := filepath.Join(dir, name)
		isSymlink := e.Type()&os.ModeSymlink != 0
		if isSymlink {
			if !followSymlinks {
				continue
			}
			// Only traverse symlinks that point to directories.
			info, err := os.Stat(path)
			if err != nil || !info.IsDir() {
				continue
			}
		} else if !e.IsDir() {
			continue
		}
		if err := walkDirsRec(path, followSymlinks, add, visited); err != nil {
			return err
		}
	}
	return nil
}

// shouldIgnoreEvent filters out churn from common editor save strategies so
// that editing one file doesn't trigger a storm of reloads.
func shouldIgnoreEvent(path string) bool {
	base := filepath.Base(path)
	switch {
	// Trailing "~": emacs, nano, and many other editors write backup
	// files alongside the real file, e.g. "index.html~".
	case strings.HasSuffix(base, "~"):
		return true

	// Leading ".#": emacs lock files, e.g. ".#index.html". These are
	// symlinks emacs creates to mark a buffer as being edited.
	case strings.HasPrefix(base, ".#"):
		return true

	// ".swp" / ".swx": vim swap files. Vim writes these while a buffer
	// is open so it can recover from a crash.
	case strings.HasSuffix(base, ".swp"), strings.HasSuffix(base, ".swx"):
		return true

	// "4913": vim's atomic-save probe.
	case base == "4913":
		return true
	}
	return false
}
