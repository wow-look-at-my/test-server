// pollwatcher.go holds the pollwatcher code.

package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// pollWatcher watches directories by comparing their listings on a timer. It
// reports what an fsnotify watcher reports, and like one it is not recursive:
// each directory is added on its own.
type pollWatcher struct {
	Events chan fsnotify.Event
	Errors chan error

	interval time.Duration
	done     chan struct{}
	stopped  chan struct{}

	mu   sync.Mutex
	dirs map[string]map[string]pollEntry
}

// pollEntry is what a scan remembers about one directory entry.
type pollEntry struct {
	isDir   bool
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func newPollWatcher(interval time.Duration) *pollWatcher {
	p := &pollWatcher{
		Events:   make(chan fsnotify.Event),
		Errors:   make(chan error),
		interval: interval,
		done:     make(chan struct{}),
		stopped:  make(chan struct{}),
		dirs:     make(map[string]map[string]pollEntry),
	}
	go p.run()
	return p
}

// Add starts watching dir. Its current entries produce no events.
func (p *pollWatcher) Add(dir string) error {
	listing, err := listDir(dir)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, watched := p.dirs[dir]; !watched {
		p.dirs[dir] = listing
	}
	return nil
}

// Close stops the watcher and waits for its goroutine to exit.
func (p *pollWatcher) Close() error {
	close(p.done)
	<-p.stopped
	return nil
}

func (p *pollWatcher) run() {
	defer close(p.stopped)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
		}
		events, errs := p.scan()
		for _, ev := range events {
			select {
			case p.Events <- ev:
			case <-p.done:
				return
			}
		}
		for _, err := range errs {
			select {
			case p.Errors <- err:
			case <-p.done:
				return
			}
		}
	}
}

// scan relists every watched directory and returns what changed. Sending
// happens outside the lock, so a receiver can call Add between events.
func (p *pollWatcher) scan() ([]fsnotify.Event, []error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var events []fsnotify.Event
	var errs []error
	for dir, before := range p.dirs {
		after, err := listDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			delete(p.dirs, dir)
			events = append(events, fsnotify.Event{Name: dir, Op: fsnotify.Remove})
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		events = append(events, diffListing(dir, before, after)...)
		p.dirs[dir] = after
	}
	return events, errs
}

func listDir(dir string) (map[string]pollEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	listing := make(map[string]pollEntry, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since ReadDir; the next scan sees the rest
		}
		if err != nil {
			return nil, err
		}
		listing[e.Name()] = pollEntry{
			isDir:   info.IsDir(),
			size:    info.Size(),
			mode:    info.Mode(),
			modTime: info.ModTime(),
		}
	}
	return listing, nil
}

func diffListing(dir string, before, after map[string]pollEntry) []fsnotify.Event {
	var events []fsnotify.Event
	for name, cur := range after {
		prev, existed := before[name]
		op := entryOp(prev, existed, cur)
		if op != 0 {
			events = append(events, fsnotify.Event{Name: filepath.Join(dir, name), Op: op})
		}
	}
	for name := range before {
		if _, kept := after[name]; !kept {
			events = append(events, fsnotify.Event{Name: filepath.Join(dir, name), Op: fsnotify.Remove})
		}
	}
	return events
}

// entryOp names the change from prev to cur. A directory's size and mtime move
// with its entries, so only its mode counts: its entries report for themselves.
func entryOp(prev pollEntry, existed bool, cur pollEntry) fsnotify.Op {
	if !existed || prev.isDir != cur.isDir {
		return fsnotify.Create
	}
	var op fsnotify.Op
	if prev.mode != cur.mode {
		op |= fsnotify.Chmod
	}
	if !cur.isDir && (prev.size != cur.size || !prev.modTime.Equal(cur.modTime)) {
		op |= fsnotify.Write
	}
	return op
}
