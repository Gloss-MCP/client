package server

import (
	"net/http"
	"os"
	"sort"

	glossmcp "github.com/gloss-mcp/client/internal/mcp"
	"github.com/gloss-mcp/client/internal/plugins"
	"github.com/gloss-mcp/client/internal/source"
	"github.com/gloss-mcp/client/internal/store"
)

// layoutData is the top-level template data for the full page.
type layoutData struct {
	repoNav
	Tree     *treeNode
	File     *fileViewData // nil when no file is selected
	Sessions []*store.Session
	// Session and ActiveSessionID are always nil/empty here -- plain
	// /files browsing has no session context. They exist so layoutData
	// and sessionPageData share the fields the "sessionSwitcher"
	// template reads.
	Session         *store.Session
	ActiveSessionID string
}

// fileViewData is the template data for the content-pane partial.
type fileViewData struct {
	Path  string
	Views []plugins.View
}

func (s *Server) routes() {
	s.mux.Handle("/mcp", glossmcp.NewHandler(glossmcp.Config{
		Store:      s.cfg.Store,
		Workspaces: s.cfg.Workspaces,
	}))

	s.mux.HandleFunc("GET /{$}", s.handleHome)

	// Each repository's routes, at the root for a lone repository and
	// always under /r/{repo}.
	for _, base := range []string{"", "/r/{repo}"} {
		s.mux.HandleFunc("GET "+base+"/files/{path...}", s.handleBrowse)
		s.mux.HandleFunc("GET "+base+"/raw/{path...}", s.handleRaw)
		s.mux.HandleFunc("POST "+base+"/sessions", s.handleCreateSession)
	}
	s.mux.HandleFunc("GET /r/{repo}", s.handleBrowse)

	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticContentFS)))

	s.mux.HandleFunc("POST /sessions/{id}", s.handleUpdateSession)
	s.mux.HandleFunc("POST /sessions/{id}/delete", s.handleDeleteSession)

	s.mux.HandleFunc("GET /s/{sessionID}", s.handleSessionBrowse)
	s.mux.HandleFunc("GET /s/{sessionID}/files/{path...}", s.handleSessionBrowse)
	s.mux.HandleFunc("POST /s/{sessionID}/threads", s.handleCreateThread)
	s.mux.HandleFunc("POST /s/{sessionID}/threads/{threadID}/comments", s.handleAddComment)
	s.mux.HandleFunc("POST /s/{sessionID}/threads/{threadID}/resolve", s.handleResolveThread)
	s.mux.HandleFunc("POST /s/{sessionID}/threads/{threadID}/reopen", s.handleReopenThread)
}

// handleBrowse serves both a repository's empty index and a selected
// file in it ("files/{path...}"). A plain request renders the full page; an HTMX
// request (HX-Request header) renders just the content-pane partial, so
// clicking a tree entry swaps content without a full page reload.
func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workspace(w, r)
	if !ok {
		return
	}
	path := r.PathValue("path")

	paths, err := ws.Files()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	data := layoutData{repoNav: s.nav(ws), Tree: buildTree(paths), Sessions: s.listSessions(r.Context(), ws)}

	if path != "" {
		if !containsPath(paths, path) {
			http.NotFound(w, r)
			return
		}

		views, err := s.renderFile(ws, path)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		data.File = &fileViewData{Path: path, Views: views}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if r.Header.Get("HX-Request") == "true" {
		_ = tmpl.ExecuteTemplate(w, "fileContent", data.File)
		return
	}
	_ = tmpl.ExecuteTemplate(w, "layout", data)
}

// renderFile renders the tracked file at path through its plugin. Streamed
// plugins (media) get only the path and size: their HTML references the
// /raw route, so the bytes are never loaded here.
func (s *Server) renderFile(ws source.Workspace, path string) ([]plugins.View, error) {
	abs := ws.Abs(path)
	plugin := s.cfg.Registry.For(path)
	if _, ok := plugin.(plugins.Streamed); ok {
		info, err := os.Stat(abs)
		if err != nil {
			return nil, err
		}
		return plugin.Render(plugins.File{Path: path, Size: info.Size(), BaseURL: s.baseURL(ws)})
	}
	content, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	return plugin.Render(plugins.File{Path: path, Content: content, Size: int64(len(content)), BaseURL: s.baseURL(ws)})
}

// containsPath reports whether path is present in the sorted slice
// paths. A file is only ever read from disk if it passed this check --
// the same check that determines what's shown in the tree -- which
// doubles as the path-traversal defense (no relative path outside the
// tracked file set is ever accepted).
func containsPath(paths []string, path string) bool {
	i := sort.SearchStrings(paths, path)
	return i < len(paths) && paths[i] == path
}
