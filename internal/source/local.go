package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/gloss-mcp/client/internal/connector"
	"github.com/gloss-mcp/client/internal/store"
)

// Local is a directory the user already has on disk. It is served in
// place and watched with fsnotify.
type Local struct {
	dir string
	ws  Workspace // set by Open
}

// NewLocal returns a Source for dir, an absolute path to a directory.
func NewLocal(dir string) *Local { return &Local{dir: dir} }

// Open implements Source.
func (l *Local) Open(ctx context.Context, st *store.Store) (Workspace, connector.Result, error) {
	repo, err := st.EnsureRepository(ctx, filepath.Base(l.dir), connector.Detect(l.dir), "")
	if err != nil {
		return Workspace{}, connector.Result{}, err
	}
	result, err := connector.New(l.dir, repo.ConnectorType).Snapshot(ctx, st, repo.ID)
	if err != nil {
		return Workspace{}, connector.Result{}, err
	}
	l.ws = Workspace{Repo: repo, Root: l.dir}
	return l.ws, result, nil
}

// Watch implements Source.
func (l *Local) Watch(ctx context.Context, changed func(path string)) error {
	tracked, err := l.ws.Files()
	if err != nil {
		return err
	}
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	w := &watcher{root: l.dir, changed: changed, fw: fw, timers: make(map[string]*time.Timer)}
	w.watchDirs(tracked)
	go w.run(ctx)
	return nil
}

// debounceDelay is how long the watcher waits after the last event for a
// path before processing the change — editors burst writes, and git
// unlinks and recreates the files it updates, so we coalesce.
const debounceDelay = 150 * time.Millisecond

// watcher turns fsnotify events under root into debounced changed calls.
type watcher struct {
	root    string
	changed func(path string)

	fw     *fsnotify.Watcher
	mu     sync.Mutex
	timers map[string]*time.Timer // debounce timers keyed by repo-relative path
}

// run processes events until ctx is canceled.
func (w *watcher) run(ctx context.Context) {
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
			return

		case event, ok := <-w.fw.Events:
			if !ok {
				return
			}
			w.handleEvent(event)

		case _, ok := <-w.fw.Errors:
			if !ok {
				return
			}
			// fsnotify errors are non-fatal; continue watching.
		}
	}
}

// watchDirs adds each unique directory holding a tracked file to the
// fsnotify watcher. fsnotify on Linux watches a directory (not
// recursively), so every directory containing tracked files must be
// registered.
func (w *watcher) watchDirs(tracked []string) {
	dirs := map[string]bool{w.root: true}

	for _, p := range tracked {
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
}

// handleEvent dispatches a single fsnotify event.
func (w *watcher) handleEvent(event fsnotify.Event) {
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
		// Debounce like any other change, so whoever is told looks at
		// the file once things settle.
		w.debounce(relSlash)

	case event.Has(fsnotify.Write) || event.Has(fsnotify.Create):
		if statErr != nil || info.IsDir() {
			return
		}
		w.debounce(relSlash)
	}
}

// debounce schedules changed after debounceDelay, resetting the timer if
// another event arrives for the same path first.
func (w *watcher) debounce(relPath string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if t, ok := w.timers[relPath]; ok {
		t.Stop()
	}
	w.timers[relPath] = time.AfterFunc(debounceDelay, func() {
		w.mu.Lock()
		delete(w.timers, relPath)
		w.mu.Unlock()
		w.changed(relPath)
	})
}
