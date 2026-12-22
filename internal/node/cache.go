package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// cachePath names the cache file of one kind. Nodes must not share a directory.
func cachePath(dir, kind string) string { return filepath.Join(dir, "snapshot-"+kind+".json") }

// writeCache replaces the file at path in one step, so that a crash leaves
// either the old snapshot or the new one.
func writeCache(path string, snap Snapshot) (err error) {
	b, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	tmp := path + ".tmp" // a fixed name: crashes can't pile up files
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) // it holds key hashes
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// readCache returns the snapshot at path and when it was saved.
func readCache(path string) (snap Snapshot, saved time.Time, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return Snapshot{}, time.Time{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return Snapshot{}, time.Time{}, err
	}
	if json.Unmarshal(b, &snap) != nil || snap.ETag == "" {
		return Snapshot{}, time.Time{}, errors.New("the cache file is damaged") // no details: it holds key hashes
	}
	return snap, fi.ModTime(), nil
}
