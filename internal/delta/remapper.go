package delta

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"

	"github.com/gloss-mcp/client/internal/store"
)

// threadStore is the store surface the remapper needs. Using an interface
// keeps the delta package testable without a real SQLite store.
type threadStore interface {
	ListActiveThreadsForPath(ctx context.Context, repoID, path string) ([]*store.Thread, error)
	UpdateThreadAnchor(ctx context.Context, id string, anchor store.Anchor) (*store.Thread, error)
	SetAnchorStatus(ctx context.Context, id string, status store.AnchorStatus) (*store.Thread, error)
	GetFileSnapshot(ctx context.Context, id string) (*store.FileSnapshot, error)
}

// Remapper keeps one repository's threads anchored as its files change.
// It is told what changed; noticing changes is the source's job.
type Remapper struct {
	root   string
	repoID string
	st     threadStore
}

// NewRemapper returns a Remapper for the repository checked out at root.
func NewRemapper(root, repoID string, st threadStore) *Remapper {
	return &Remapper{root: root, repoID: repoID, st: st}
}

// FileChanged reads the current file content and, for each active
// line- or cell-anchored thread anchored to that file, attempts to remap the
// anchor. Threads that cannot be remapped are orphaned, as are all of a
// deleted file's threads.
func (r *Remapper) FileChanged(ctx context.Context, relPath string) {
	absPath := filepath.Join(r.root, filepath.FromSlash(relPath))
	content, err := os.ReadFile(absPath)
	if err != nil {
		r.orphanFile(ctx, relPath)
		return
	}

	newLines := SplitLines(content)
	newHash := contentHash(content)

	threads, err := r.st.ListActiveThreadsForPath(ctx, r.repoID, relPath)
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
		snap, err := r.st.GetFileSnapshot(ctx, t.FileSnapshotID)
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
			remapped = r.remapLine(ctx, relPath, gitSHA, a, newLines)
		case store.CellAnchor:
			remapped = r.remapCell(ctx, relPath, gitSHA, a, content)
		default:
			// Region, time and region-time anchors address positions in
			// binary media, which can't be re-located after an edit: the
			// content changed (hash check above), so the thread orphans.
			remapped = nil
		}

		if remapped != nil {
			_, _ = r.st.UpdateThreadAnchor(ctx, t.ID, remapped)
			continue
		}
		if unchanged {
			// Never orphan a thread on the content it was written against.
			continue
		}
		// Could not remap — orphan.
		_, _ = r.st.SetAnchorStatus(ctx, t.ID, store.AnchorOrphaned)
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
func (r *Remapper) remapLine(ctx context.Context, relPath, gitSHA string, la store.LineAnchor, newLines []string) store.Anchor {
	if remapped, ok := Remap(la, newLines); ok {
		return remapped
	}
	if gitSHA != "" {
		if remapped, ok := RemapViaGitDiff(ctx, r.root, relPath, gitSHA, la); ok {
			return remapped
		}
	}
	return nil
}

// remapCell is remapLine for cell anchors; the column is re-resolved by
// header after the row is located.
func (r *Remapper) remapCell(ctx context.Context, relPath, gitSHA string, ca store.CellAnchor, content []byte) store.Anchor {
	if remapped, ok := RemapCell(ca, content); ok {
		return remapped
	}
	if gitSHA != "" {
		if remapped, ok := RemapCellViaGitDiff(ctx, r.root, relPath, gitSHA, ca, content); ok {
			return remapped
		}
	}
	return nil
}

// orphanFile marks all active threads for relPath as orphaned.
func (r *Remapper) orphanFile(ctx context.Context, relPath string) {
	threads, err := r.st.ListActiveThreadsForPath(ctx, r.repoID, relPath)
	if err != nil {
		return
	}
	for _, t := range threads {
		_, _ = r.st.SetAnchorStatus(ctx, t.ID, store.AnchorOrphaned)
	}
}

// contentHash returns the hex SHA-256 of content — matches the hashing
// used by the connector and server snapshot helpers.
func contentHash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
