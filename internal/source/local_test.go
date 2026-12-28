package source

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/gloss-mcp/client/internal/store"
)

func openLocal(t *testing.T, dir string) (*Local, Workspace) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gloss.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	src := NewLocal(dir)
	ws, _, err := src.Open(context.Background(), st)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return src, ws
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLocalOpen(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "b.txt", "b")
	writeFile(t, dir, "sub/a.txt", "a")
	writeFile(t, dir, "secret.txt", "s")
	writeFile(t, dir, ".glossignore", "secret.txt\n")

	_, ws := openLocal(t, dir)
	if ws.Root != dir || ws.Repo.Name != filepath.Base(dir) || ws.Repo.ConnectorType != store.ConnectorLocal {
		t.Errorf("workspace = %+v (repo %+v)", ws, ws.Repo)
	}
	files, err := ws.Files()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(files, "b.txt") || !slices.Contains(files, "sub/a.txt") || slices.Contains(files, "secret.txt") {
		t.Errorf("Files = %v, want b.txt and sub/a.txt without secret.txt", files)
	}
	if got, want := ws.Abs("sub/a.txt"), filepath.Join(dir, "sub", "a.txt"); got != want {
		t.Errorf("Abs = %q, want %q", got, want)
	}
}

func TestLocalWatchReportsSettledChanges(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "edited.txt", "1")
	writeFile(t, dir, "sub/deleted.txt", "1")
	writeFile(t, dir, "replaced.txt", "1")

	src, _ := openLocal(t, dir)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	changes := make(chan string, 100)
	if err := src.Watch(ctx, func(path string) { changes <- path }); err != nil {
		t.Fatalf("Watch: %v", err)
	}

	writeFile(t, dir, "edited.txt", "2")
	writeFile(t, dir, "edited.txt", "3")
	if err := os.Remove(filepath.Join(dir, "sub", "deleted.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "replaced.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, "replaced.txt", "2")
	writeFile(t, dir, "created.txt", "1")

	// Each path is reported exactly once, however many events it caused.
	time.Sleep(debounceDelay + 350*time.Millisecond)
	cancel()
	var got []string
	for range len(changes) {
		got = append(got, <-changes)
	}
	slices.Sort(got)
	want := []string{"created.txt", "edited.txt", "replaced.txt", "sub/deleted.txt"}
	if !slices.Equal(got, want) {
		t.Errorf("reported %v, want %v", got, want)
	}
}
