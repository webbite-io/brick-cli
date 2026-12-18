package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

// The watcher drops the echo of a file the engine just wrote, but never a
// remove or rename of one the user has since moved away or deleted: the old
// name of a rename must reach the pass, or the new name reads as a copy.
func TestOwnEchoKeepsRemovesOfGoneFiles(t *testing.T) {
	folder := t.TempDir()
	e := &syncEngine{recentlyWritten: map[string]time.Time{}}
	abs := filepath.Join(folder, "Report.wdoc")
	if err := os.WriteFile(abs, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.markRecentlyWritten(abs)

	for _, op := range []fsnotify.Op{fsnotify.Create, fsnotify.Write, fsnotify.Chmod, fsnotify.Remove, fsnotify.Rename} {
		if !e.isOwnEcho(fsnotify.Event{Name: abs, Op: op}) {
			t.Errorf("%v of a just-written file that still exists: not treated as our echo", op)
		}
	}
	if err := os.Rename(abs, filepath.Join(folder, "Final.wdoc")); err != nil {
		t.Fatal(err)
	}
	for _, op := range []fsnotify.Op{fsnotify.Remove, fsnotify.Rename} {
		if e.isOwnEcho(fsnotify.Event{Name: abs, Op: op}) {
			t.Errorf("%v of a just-written file the user moved away: dropped as our echo", op)
		}
	}
	if e.isOwnEcho(fsnotify.Event{Name: filepath.Join(folder, "Final.wdoc"), Op: fsnotify.Create}) {
		t.Error("a path the engine never wrote: treated as our echo")
	}
}
