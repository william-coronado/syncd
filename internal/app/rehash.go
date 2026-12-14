package app

import (
	"errors"
	"sync"

	"syncd/internal/db"
	"syncd/internal/execute"
	"syncd/internal/fs"
)

// RehashSet remembers paths whose verified copy failed because the source
// no longer held the scanned bytes (fs.ErrSourceChanged), so the next cycle
// that scans them hashes them afresh instead of trusting the manifest's
// cached hash (review of #19). The cache keys on size+mtime, and an edit
// that keeps both - which a deep scan can catch and a failed copy then
// leaves unsynced - would otherwise read as unchanged until the next deep
// scan. One instance lives for the daemon's life; nil remembers nothing.
type RehashSet struct {
	mu    sync.Mutex
	paths map[string]struct{}
}

func NewRehashSet() *RehashSet { return &RehashSet{paths: make(map[string]struct{})} }

// addFailed records the paths of results whose source changed under them.
func (s *RehashSet) addFailed(results []execute.Result) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, res := range results {
		if errors.Is(res.Error, fs.ErrSourceChanged) {
			s.paths[res.Action.Path] = struct{}{}
		}
	}
}

// scanView returns manifest as the scanner should see it: rows of pending
// paths keep their key (case-alias checks read the keys) but get a size
// no file has, so HashIfChanged misses and hashes both sides. covered lists
// the pending paths the view affects; manifest itself is not modified.
func (s *RehashSet) scanView(manifest map[string]db.ManifestRow) (view map[string]db.ManifestRow, covered []string) {
	if s == nil {
		return manifest, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for p := range s.paths {
		if _, ok := manifest[p]; ok {
			covered = append(covered, p)
		}
	}
	if len(covered) == 0 {
		return manifest, nil
	}
	view = make(map[string]db.ManifestRow, len(manifest))
	for k, v := range manifest {
		view[k] = v
	}
	for _, p := range covered {
		row := view[p]
		row.Size, row.RemoteSize = -1, -1
		view[p] = row
	}
	return view, covered
}

// done forgets paths a completed scan has rehashed.
func (s *RehashSet) done(paths []string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		delete(s.paths, p)
	}
}
