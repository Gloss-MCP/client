// Package source is where reviewable content comes from. A Source makes a
// repository's content available as a directory on disk and reports when
// files in it change. Everything downstream -- rendering, listing,
// snapshots, anchor remapping -- works on that directory (a Workspace) and
// does not know which Source produced it.
//
// The boundary is a directory rather than a file-reading API on purpose:
// anchor remapping runs git diff, media is streamed with Range support,
// and ignore rules walk a real tree.
package source

import (
	"context"
	"path/filepath"

	"github.com/gloss-mcp/client/internal/connector"
	"github.com/gloss-mcp/client/internal/store"
)

// Source provides one repository's content.
type Source interface {
	// Open makes the content available on disk, registers the repository
	// in st and snapshots its tracked files.
	Open(ctx context.Context, st *store.Store) (Workspace, connector.Result, error)

	// Watch reports each changed, created or deleted file to changed, as
	// a slash-separated path relative to the workspace root, once the
	// change has settled. It returns when watching has started and keeps
	// reporting in the background until ctx is canceled. changed may be
	// called concurrently for different paths. Call Open first.
	Watch(ctx context.Context, changed func(path string)) error
}

// Workspace is a repository's content on disk.
type Workspace struct {
	Repo *store.Repository
	Root string // absolute path
}

// Workspaces is the set of repositories a running gloss serves.
type Workspaces []Workspace

// Get returns the workspace of the repository with the given ID. ok is
// false when it is not being served, which can happen for a repository
// that is still in the store from an earlier run.
func (ws Workspaces) Get(repoID string) (w Workspace, ok bool) {
	for _, w := range ws {
		if w.Repo.ID == repoID {
			return w, true
		}
	}
	return Workspace{}, false
}

// Files returns the sorted, slash-separated relative paths of the tracked
// files: the only files that may be shown or annotated.
func (w Workspace) Files() ([]string, error) {
	return connector.ListFiles(w.Root, w.Repo.ConnectorType)
}

// Abs returns the absolute path of a tracked file. It does not sanitise
// path: check it against Files first.
func (w Workspace) Abs(path string) string {
	return filepath.Join(w.Root, filepath.FromSlash(path))
}
