package server

import (
	"net/http"

	"github.com/gloss-mcp/client/internal/source"
)

// repoNav is what every page inside a repository needs to link around it.
type repoNav struct {
	RepoName string
	BaseURL  string // prefix of the repository's routes, "" at the root
	RepoHome string // the repository's index page
	Several  bool   // more than one repository is served, so link to the list
}

// repoListItem is one repository on the list page.
type repoListItem struct {
	Name     string
	URL      string
	Sessions int
}

// baseURL is the prefix of ws's routes: none for a lone repository, so
// `gloss .` keeps its short URLs.
func (s *Server) baseURL(ws source.Workspace) string {
	if len(s.cfg.Workspaces) == 1 {
		return ""
	}
	return "/r/" + ws.Repo.ID
}

func (s *Server) nav(ws source.Workspace) repoNav {
	n := repoNav{RepoName: ws.Repo.Name, BaseURL: s.baseURL(ws), Several: len(s.cfg.Workspaces) > 1}
	n.RepoHome = n.BaseURL
	if n.RepoHome == "" {
		n.RepoHome = "/"
	}
	return n
}

// workspace resolves the repository a request is for: the {repo} path
// value, or the only one served when the route has none. It writes a 404
// and returns false when there is no such repository.
func (s *Server) workspace(w http.ResponseWriter, r *http.Request) (source.Workspace, bool) {
	if id := r.PathValue("repo"); id != "" {
		ws, ok := s.cfg.Workspaces.Get(id)
		if !ok {
			http.NotFound(w, r)
		}
		return ws, ok
	}
	if len(s.cfg.Workspaces) != 1 {
		http.NotFound(w, r)
		return source.Workspace{}, false
	}
	return s.cfg.Workspaces[0], true
}

// handleHome opens a lone repository directly and lists them otherwise.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	if len(s.cfg.Workspaces) == 1 {
		s.handleBrowse(w, r)
		return
	}
	items := make([]repoListItem, 0, len(s.cfg.Workspaces))
	for _, ws := range s.cfg.Workspaces {
		items = append(items, repoListItem{
			Name:     ws.Repo.Name,
			URL:      s.nav(ws).RepoHome,
			Sessions: len(s.listSessions(r.Context(), ws)),
		})
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = tmpl.ExecuteTemplate(w, "repoList", items)
}
