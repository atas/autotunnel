//go:build !darwin

package watcher

import (
	"slices"
	"testing"
)

// fsnotify drops a watch by itself when its directory is deleted or moved away. The directory
// can be back, with the same inode, by the time set looks at it.
func TestFsnotifyNotifier_SetRestoresDroppedWatch(t *testing.T) {
	created, err := newNotifier()
	if err != nil {
		t.Fatal(err)
	}
	defer created.close()
	n := created.(*fsnotifyNotifier)

	dir := t.TempDir()
	if err := n.set([]string{dir}, ""); err != nil {
		t.Fatal(err)
	}
	if err := n.w.Remove(dir); err != nil {
		t.Fatal(err)
	}

	if err := n.set([]string{dir}, ""); err != nil {
		t.Fatal(err)
	}
	if live := n.w.WatchList(); !slices.Contains(live, dir) {
		t.Errorf("watched = %v, want %s in it", live, dir)
	}
}
