package delta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/gloss-mcp/client/internal/connector"
	"github.com/gloss-mcp/client/internal/store"
)

// watchStore is the store surface the watcher needs. Using an interface
// keeps the delta package testable without a real SQLite store.
type watchStore interface {
	ListActiveThreadsForPath(ctx context.Context, repoID, path string) ([]*store.Thread, error)
	UpdateThreadAnchor(ctx context.Context, id string, anchor store.Anchor) (*store.Thread, error)
	SetAnchorStatus(ctx context.Context, id string, status store.AnchorStatus) (*store.Thread, error)
	GetFileSnapshot(ctx context.Context, id string) (*store.FileSnapshot, error)
}

// debounceDelay is how long the watcher waits after the last event for a
// path before processing the change — editors burst writes, and git
// unlinks and recreates the files it updates, so we coalesce.
const debounceDelay = 150 * time.Millisecond

// Watcher monitors the repo for file changes and remaps or orphans
// affected line-anchored threads.
type Watcher struct {
	root     string
	repoID   string
	connType store.ConnectorType
	st       watchStore

	fw     *fsnotify.Watcher
	mu     sync.Mutex
	timers map[string]*time.Timer // debounce timers keyed by repo-relative path
}

// New creates a Watcher. Call Run in a goroutine to start it. Returns
// (nil, nil) if fsnotify is unavailable — the caller should treat that as
// best-effort and not fatal.
func New(root, repoID string, connType store.ConnectorType, st watchStore) (*Watcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	return &Watcher{
		root:     root,
		repoID:   repoID,
		connType: connType,
		st:       st,
		fw:       fw,
		timers:   make(map[string]*time.Timer),
	}, nil
}

// Run starts the event loop, adding watched directories from the current
// tracked file set and then processing events until ctx is canceled.
// If ready is non-nil it is closed once watches are registered so callers
// can wait before triggering file events (useful in tests).
func (w *Watcher) Run(ctx context.Context, ready chan<- struct{}) error {
	if err := w.watchDirs(); err != nil {
		_ = w.fw.Close()
		return err
	}
	if ready != nil {
		close(ready)
	}

	defer func() {
		w.mu.Lock()
		for _, t := range w.timers {
			t.Stop()
		}
		w.mu.Unlock()
		_ = w.fw.Close()
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case event, ok := <-w.fw.Events:
			if !ok {
				return nil
			}
			w.handleEvent(ctx, event)

		case _, ok := <-w.fw.Errors:
			if !ok {
				return nil
			}
			// fsnotify errors are non-fatal; continue watching.
		}
	}
}

// watchDirs walks the tracked file set and adds each unique directory to
// the fsnotify watcher. fsnotify on Linux watches a directory (not
// recursively), so every directory containing tracked files must be
// registered.
func (w *Watcher) watchDirs() error {
	dirs := map[string]bool{w.root: true}

	paths, err := connector.ListFiles(w.root, w.connType)
	if err != nil {
		return err
	}
	for _, p := range paths {
		abs := filepath.Join(w.root, filepath.FromSlash(p))
		dirs[filepath.Dir(abs)] = true
	}

	for dir := range dirs {
		if err := w.fw.Add(dir); err != nil {
			// Best-effort: a directory may have been deleted between the
			// listing and here; skip it silently.
			continue
		}
	}
	return nil
}

// handleEvent dispatches a single fsnotify event.
func (w *Watcher) handleEvent(ctx context.Context, event fsnotify.Event) {
	absPath := event.Name
	info, statErr := os.Stat(absPath)

	// New directory created: add it to the watcher so files inside it
	// are also tracked.
	if event.Has(fsnotify.Create) && statErr == nil && info.IsDir() {
		_ = w.fw.Add(absPath)
		return
	}

	// Derive the repo-relative slash path.
	rel, err := filepath.Rel(w.root, absPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		return
	}
	relSlash := filepath.ToSlash(rel)

	switch {
	case event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename):
		// Not necessarily a deletion: git, and editors that save
		// atomically, replace a file by unlinking and recreating it.
		// Debounce like any other change; remapFile orphans the threads
		// if the file is still gone once things settle.
		w.debounce(ctx, relSlash)

	case event.Has(fsnotify.Write) || event.Has(fsnotify.Create):
		if statErr != nil || info.IsDir() {
			return
		}
		w.debounce(ctx, relSlash)
	}
}

// debounce schedules remapFile after debounceDelay, resetting the timer if
// another event arrives for the same path first.
func (w *Watcher) debounce(ctx context.Context, relPath string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if t, ok := w.timers[relPath]; ok {
		t.Stop()
	}
	w.timers[relPath] = time.AfterFunc(debounceDelay, func() {
		w.mu.Lock()
		delete(w.timers, relPath)
		w.mu.Unlock()
		w.remapFile(ctx, relPath)
	})
}

// remapFile reads the current file content and, for each active
// line- or cell-anchored thread anchored to that file, attempts to remap the
// anchor. Threads that cannot be remapped are orphaned.
func (w *Watcher) remapFile(ctx context.Context, relPath string) {
	absPath := filepath.Join(w.root, filepath.FromSlash(relPath))
	content, err := os.ReadFile(absPath)
	if err != nil {
		w.orphanFile(ctx, relPath)
		return
	}

	newLines := SplitLines(content)
	newHash := contentHash(content)

	threads, err := w.st.ListActiveThreadsForPath(ctx, w.repoID, relPath)
	if err != nil || len(threads) == 0 {
		return
	}

	// Sort threads oldest-first so remap is deterministic.
	sort.Slice(threads, func(i, j int) bool {
		return threads[i].CreatedAt.Before(threads[j].CreatedAt)
	})

	for _, t := range threads {
		// unchanged means the file is exactly as it was when this thread
		// was anchored. The anchor may have moved since -- a branch
		// switched to and back again -- so skip only if it still fits.
		snap, err := w.st.GetFileSnapshot(ctx, t.FileSnapshotID)
		unchanged := err == nil && snap.ContentHash == newHash
		if unchanged && fitsInPlace(t.Anchor, content, newLines) {
			continue
		}
		var gitSHA string
		if snap != nil {
			gitSHA = snap.GitCommitSHA
		}

		var remapped store.Anchor
		switch a := t.Anchor.(type) {
		case store.LineAnchor:
			remapped = w.remapLine(ctx, relPath, gitSHA, a, newLines)
		case store.CellAnchor:
			remapped = w.remapCell(ctx, relPath, gitSHA, a, content)
		default:
			// Region, time and region-time anchors address positions in
			// binary media, which can't be re-located after an edit: the
			// content changed (hash check above), so the thread orphans.
			remapped = nil
		}

		if remapped != nil {
			_, _ = w.st.UpdateThreadAnchor(ctx, t.ID, remapped)
			continue
		}
		if unchanged {
			// Never orphan a thread on the content it was written against.
			continue
		}
		// Could not remap — orphan.
		_, _ = w.st.SetAnchorStatus(ctx, t.ID, store.AnchorOrphaned)
	}
}

// fitsInPlace reports whether anchor's stored context matches content
// exactly where the anchor already points. Media anchors carry no context
// and never move, so they always fit.
func fitsInPlace(anchor store.Anchor, content []byte, lines []string) bool {
	switch a := anchor.(type) {
	case store.LineAnchor:
		return contextMatchesAt(a, lines)
	case store.CellAnchor:
		return contextMatchesAt(cellLines(a), lines) && HeaderFor(content, a.Col) == a.Header
	default:
		return true
	}
}

// remapLine tries the fuzzy context match, then the git-diff fallback. A
// nil result means the anchor could not be located.
func (w *Watcher) remapLine(ctx context.Context, relPath, gitSHA string, la store.LineAnchor, newLines []string) store.Anchor {
	if remapped, ok := Remap(la, newLines); ok {
		return remapped
	}
	if gitSHA != "" {
		if remapped, ok := RemapViaGitDiff(ctx, w.root, relPath, gitSHA, la); ok {
			return remapped
		}
	}
	return nil
}

// remapCell is remapLine for cell anchors; the column is re-resolved by
// header after the row is located.
func (w *Watcher) remapCell(ctx context.Context, relPath, gitSHA string, ca store.CellAnchor, content []byte) store.Anchor {
	if remapped, ok := RemapCell(ca, content); ok {
		return remapped
	}
	if gitSHA != "" {
		if remapped, ok := RemapCellViaGitDiff(ctx, w.root, relPath, gitSHA, ca, content); ok {
			return remapped
		}
	}
	return nil
}

// orphanFile marks all active threads for relPath as orphaned.
func (w *Watcher) orphanFile(ctx context.Context, relPath string) {
	threads, err := w.st.ListActiveThreadsForPath(ctx, w.repoID, relPath)
	if err != nil {
		return
	}
	for _, t := range threads {
		_, _ = w.st.SetAnchorStatus(ctx, t.ID, store.AnchorOrphaned)
	}
}

// contentHash returns the hex SHA-256 of content — matches the hashing
// used by the connector and server snapshot helpers.
func contentHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
