package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testPollInterval = 10 * time.Millisecond

func noInotify() (*fsnotify.Watcher, error) {
	return nil, syscall.ENOSYS
}

// awaitEvent skips events until want arrives. A truncating write can span
// scans, so one save may report more than one event.
func awaitEvent(t *testing.T, p *pollWatcher, want fsnotify.Event) {
	t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case ev := <-p.Events:
			if ev == want {
				return
			}
		case err := <-p.Errors:
			t.Fatalf("poll error: %v", err)
		case <-timeout:
			t.Fatalf("no %v from poller", want)
		}
	}
}

func TestOpenWatcherPollsWhenInotifyIsMissing(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	hub := newReloadHub()
	sub := hub.subscribe()

	w, err := openWatcher(noInotify, testPollInterval)
	require.NoError(t, err)
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runWatcher(ctx, w, root, false, 20*time.Millisecond, hub) }()

	// Let the walk register root.
	time.Sleep(50 * time.Millisecond)
	require.NoError(t, os.WriteFile(filepath.Join(root, "a.txt"), []byte("hi"), 0o644))

	select {
	case got := <-sub:
		require.NotEmpty(t, got)
		assert.Equal(t, "a.txt", got[0].Path)
		assert.Equal(t, "CREATE", got[0].Op)
	case <-time.After(2 * time.Second):
		t.Fatal("no reload broadcast from the poller")
	}

	cancel()
	assert.Equal(t, context.Canceled, <-done)
}

func TestOpenWatcherReturnsOtherErrors(t *testing.T) {
	want := errors.New("too many open files")
	_, err := openWatcher(func() (*fsnotify.Watcher, error) { return nil, want }, testPollInterval)
	assert.ErrorIs(t, err, want)
}

func TestPollWatcherFollowsNewDirectories(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	hub := newReloadHub()
	sub := hub.subscribe()

	w, err := openWatcher(noInotify, testPollInterval)
	require.NoError(t, err)
	defer w.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runWatcher(ctx, w, root, false, 20*time.Millisecond, hub) }()

	time.Sleep(50 * time.Millisecond)
	require.NoError(t, os.Mkdir(filepath.Join(root, "sub"), 0o755))
	select {
	case <-sub:
	case <-time.After(2 * time.Second):
		t.Fatal("no reload broadcast for the new directory")
	}

	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "b.txt"), []byte("hi"), 0o644))
	select {
	case got := <-sub:
		require.NotEmpty(t, got)
		assert.Equal(t, "sub/b.txt", got[0].Path)
	case <-time.After(2 * time.Second):
		t.Fatal("no reload broadcast for a file in the new directory")
	}

	cancel()
	<-done
}

func TestPollWatcherReportsChanges(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "a.txt")
	require.NoError(t, os.WriteFile(file, []byte("one"), 0o644))

	p := newPollWatcher(testPollInterval)
	defer p.Close()
	require.NoError(t, p.Add(root))

	require.NoError(t, os.WriteFile(file, []byte("three"), 0o644))
	awaitEvent(t, p, fsnotify.Event{Name: file, Op: fsnotify.Write})

	require.NoError(t, os.Chmod(file, 0o600))
	awaitEvent(t, p, fsnotify.Event{Name: file, Op: fsnotify.Chmod})

	require.NoError(t, os.Remove(file))
	awaitEvent(t, p, fsnotify.Event{Name: file, Op: fsnotify.Remove})

	created := filepath.Join(root, "b.txt")
	require.NoError(t, os.WriteFile(created, nil, 0o644))
	awaitEvent(t, p, fsnotify.Event{Name: created, Op: fsnotify.Create})
}

func TestPollWatcherReportsWatchedDirectoryRemoval(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub")
	require.NoError(t, os.Mkdir(dir, 0o755))

	p := newPollWatcher(testPollInterval)
	defer p.Close()
	require.NoError(t, p.Add(dir))

	require.NoError(t, os.Remove(dir))
	awaitEvent(t, p, fsnotify.Event{Name: dir, Op: fsnotify.Remove})
}

func TestPollWatcherAddMissingDirectory(t *testing.T) {
	p := newPollWatcher(testPollInterval)
	defer p.Close()
	assert.ErrorIs(t, p.Add(filepath.Join(t.TempDir(), "missing")), os.ErrNotExist)
}

func TestEntryOp(t *testing.T) {
	now := time.Now()
	file := pollEntry{size: 1, mode: 0o644, modTime: now}
	dir := pollEntry{isDir: true, size: 64, mode: 0o755 | os.ModeDir, modTime: now}
	later := now.Add(time.Second)

	touched := file
	touched.modTime = later
	resized := file
	resized.size = 2
	chmodded := file
	chmodded.mode = 0o600
	both := chmodded
	both.modTime = later
	dirEntryAdded := dir
	dirEntryAdded.size = 96
	dirEntryAdded.modTime = later

	cases := []struct {
		name    string
		prev    pollEntry
		existed bool
		cur     pollEntry
		want    fsnotify.Op
	}{
		{"new", pollEntry{}, false, file, fsnotify.Create},
		{"unchanged", file, true, file, 0},
		{"mtime", file, true, touched, fsnotify.Write},
		{"size", file, true, resized, fsnotify.Write},
		{"mode", file, true, chmodded, fsnotify.Chmod},
		{"mode and mtime", file, true, both, fsnotify.Chmod | fsnotify.Write},
		{"file became directory", file, true, dir, fsnotify.Create},
		{"directory entries changed", dir, true, dirEntryAdded, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, entryOp(tc.prev, tc.existed, tc.cur))
		})
	}
}
