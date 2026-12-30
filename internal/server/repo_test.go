package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gloss-mcp/client/internal/plugins"
	"github.com/gloss-mcp/client/internal/source"
	"github.com/gloss-mcp/client/internal/store"
)

// multiRepoServer serves two repositories, "alpha" and "beta", which hold
// the same file names with different content.
func multiRepoServer(t *testing.T) (ts *httptest.Server, st *store.Store, alpha, beta source.Workspace) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "gloss.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	open := func(name string) source.Workspace {
		root := t.TempDir()
		for file, content := range map[string]string{"notes.txt": name + " notes", "logo.png": name + " pixels", name + ".txt": "only here"} {
			if err := os.WriteFile(filepath.Join(root, file), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		repo, err := st.CreateRepository(context.Background(), name, store.ConnectorLocal, "")
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		return source.Workspace{Repo: repo, Root: root}
	}
	alpha, beta = open("alpha"), open("beta")
	srv := New(Config{Workspaces: source.Workspaces{alpha, beta}, Registry: plugins.NewDefaultRegistry(), Store: st, Author: testAuthor})
	ts = httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st, alpha, beta
}

func getPage(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, readBody(t, resp)
}

func TestSeveralReposAreListedAtHome(t *testing.T) {
	ts, st, alpha, beta := multiRepoServer(t)
	if _, err := st.CreateSession(context.Background(), beta.Repo.ID, "review", "", testAuthor); err != nil {
		t.Fatal(err)
	}
	status, body := getPage(t, ts.URL+"/")
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}
	for _, want := range []string{`href="/r/` + alpha.Repo.ID + `"`, `href="/r/` + beta.Repo.ID + `"`, "alpha", "beta", "0 sessions", "1 session<"} {
		if !strings.Contains(body, want) {
			t.Errorf("repository list missing %q", want)
		}
	}
}

func TestSeveralReposServeTheirOwnFiles(t *testing.T) {
	ts, _, alpha, beta := multiRepoServer(t)
	for _, ws := range []source.Workspace{alpha, beta} {
		base := "/r/" + ws.Repo.ID
		if _, body := getPage(t, ts.URL+base); !strings.Contains(body, `href="`+base+`/files/notes.txt"`) || !strings.Contains(body, `action="`+base+`/sessions"`) || !strings.Contains(body, "All repositories") {
			t.Errorf("%s index does not link within %s: %s", ws.Repo.Name, base, body)
		}
		if _, body := getPage(t, ts.URL+base+"/files/notes.txt"); !strings.Contains(body, ws.Repo.Name+" notes") {
			t.Errorf("%s notes.txt shows the wrong content", ws.Repo.Name)
		}
		if _, body := getPage(t, ts.URL+base+"/files/logo.png"); !strings.Contains(body, `src="`+base+`/raw/logo.png"`) {
			t.Errorf("%s logo.png does not point at its own raw route", ws.Repo.Name)
		}
		if _, body := getPage(t, ts.URL+base+"/raw/logo.png"); body != ws.Repo.Name+" pixels" {
			t.Errorf("%s raw logo.png = %q", ws.Repo.Name, body)
		}
	}

	for _, path := range []string{
		"/files/notes.txt", // ambiguous without a repository
		"/raw/logo.png",
		"/r/nope",
		"/r/nope/files/notes.txt",
		"/r/" + alpha.Repo.ID + "/files/beta.txt",
	} {
		if status, _ := getPage(t, ts.URL+path); status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, status)
		}
	}
}

// TestSessionBelongsToItsRepo walks a review in the second repository:
// session URLs name no repository, so everything must follow the session.
func TestSessionBelongsToItsRepo(t *testing.T) {
	ts, st, alpha, beta := multiRepoServer(t)
	ctx := context.Background()

	resp, err := http.PostForm(ts.URL+"/r/"+beta.Repo.ID+"/sessions", url.Values{"name": {"beta review"}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	sessions, err := st.ListSessions(ctx, beta.Repo.ID, "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("beta sessions = %v, %v; want one", sessions, err)
	}
	if other, _ := st.ListSessions(ctx, alpha.Repo.ID, ""); len(other) != 0 {
		t.Errorf("alpha has sessions %v, want none", other)
	}
	page := ts.URL + "/s/" + sessions[0].ID

	_, body := getPage(t, page+"/files/notes.txt")
	if !strings.Contains(body, "beta notes") {
		t.Errorf("session shows the wrong repository's file: %s", body)
	}
	if !strings.Contains(body, `name="return_to" value="/r/`+beta.Repo.ID+`"`) {
		t.Error("deleting the session should return to its repository")
	}

	annotate := func(file string) int {
		resp, err := http.PostForm(page+"/threads", url.Values{"file_path": {file}, "start_line": {"1"}, "end_line": {"1"}, "body": {"hm"}, "return_to": {"/"}})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	if got := annotate("alpha.txt"); got != http.StatusNotFound {
		t.Errorf("annotating another repository's file = %d, want 404", got)
	}
	if got := annotate("notes.txt"); got != http.StatusOK {
		t.Fatalf("annotate = %d, want 200", got)
	}
	threads, err := st.ListThreads(ctx, sessions[0].ID, store.ListThreadsFilter{})
	if err != nil || len(threads) != 1 {
		t.Fatalf("threads = %v, %v; want one", threads, err)
	}
	snap, err := st.GetFileSnapshot(ctx, threads[0].FileSnapshotID)
	if err != nil || snap.RepoID != beta.Repo.ID {
		t.Errorf("snapshot = %+v, %v; want beta's", snap, err)
	}
}

// TestSessionOfUnservedRepo: the store outlives the set of repositories
// being served, so a session can point at one that is not there.
func TestSessionOfUnservedRepo(t *testing.T) {
	ts, st, _, _ := multiRepoServer(t)
	ctx := context.Background()
	gone, err := st.CreateRepository(ctx, "gone", store.ConnectorLocal, "")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := st.CreateSession(ctx, gone.ID, "old", "", testAuthor)
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := getPage(t, ts.URL+"/s/"+sess.ID); status != http.StatusNotFound {
		t.Errorf("status = %d, want 404", status)
	}
}

func TestLoneRepoAlsoAnswersAtItsOwnURL(t *testing.T) {
	srv, _ := testServer(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	status, body := getPage(t, ts.URL+"/r/"+srv.cfg.Workspaces[0].Repo.ID+"/files/README.md")
	if status != http.StatusOK || !strings.Contains(body, "# hello") {
		t.Errorf("status = %d, body %s", status, body)
	}
	if strings.Contains(body, "All repositories") {
		t.Error("a lone repository should not link to a repository list")
	}
}
