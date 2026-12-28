// Command gloss is the Gloss client: run `gloss .` against a directory to
// boot a localhost web UI and MCP server for async annotation and review
// of AI-generated content.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"syscall"

	"github.com/gloss-mcp/client/internal/delta"
	"github.com/gloss-mcp/client/internal/harness"
	"github.com/gloss-mcp/client/internal/plugins"
	"github.com/gloss-mcp/client/internal/server"
	"github.com/gloss-mcp/client/internal/source"
	"github.com/gloss-mcp/client/internal/store"
)

// defaultPort is gloss's fixed default port, chosen for a stable,
// bookmarkable URL across runs. Override with -port (0 for an
// OS-assigned port).
const defaultPort = 4747

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gloss", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: gloss [flags] [directory]")
		fs.PrintDefaults()
	}

	showVersion := fs.Bool("version", false, "print version and exit")
	cloud := fs.Bool("cloud", false, "run as a proxy agent for Gloss Cloud (not yet available)")
	token := fs.String("token", "", "Gloss Cloud API token (not yet available)")
	port := fs.Int("port", defaultPort, "port to serve on (0 for an OS-assigned port)")
	noOpen := fs.Bool("no-open", false, "do not open a browser tab automatically")
	author := fs.String("author", defaultAuthor(), "display name attributed to threads and comments you create")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if *showVersion {
		fmt.Fprintln(stdout, versionString())
		return 0
	}

	if *cloud || *token != "" {
		fmt.Fprintln(stderr, "gloss: proxy mode (--cloud) is not yet available")
		return 1
	}

	if fs.NArg() > 1 {
		fmt.Fprintln(stderr, "gloss: expected at most one directory argument")
		fs.Usage()
		return 2
	}

	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintf(stderr, "gloss: %v\n", err)
		return 1
	}
	info, err := os.Stat(abs)
	if err != nil {
		fmt.Fprintf(stderr, "gloss: %v\n", err)
		return 1
	}
	if !info.IsDir() {
		fmt.Fprintf(stderr, "gloss: %s is not a directory\n", abs)
		return 1
	}

	st, err := openStore(abs)
	if err != nil {
		fmt.Fprintf(stderr, "gloss: %v\n", err)
		return 1
	}
	defer func() { _ = st.Close() }()

	src := source.NewLocal(abs)
	ws, result, err := src.Open(ctx, st)
	if err != nil {
		fmt.Fprintf(stderr, "gloss: %v\n", err)
		return 1
	}

	fmt.Fprintf(stderr, "gloss: indexed %d files (%d new, %d reused, %d skipped) in %s\n",
		result.Files, result.Created, result.Reused, result.Skipped, abs)

	srv := server.New(server.Config{
		Root: ws.Root, RepoName: ws.Repo.Name, RepoID: ws.Repo.ID, ConnectorType: ws.Repo.ConnectorType,
		Port:     *port,
		Registry: plugins.NewDefaultRegistry(),
		Store:    st,
		Author:   *author,
	})

	remapper := delta.NewRemapper(ws.Root, ws.Repo.ID, st)
	if err := src.Watch(ctx, func(path string) { remapper.FileChanged(ctx, path) }); err != nil {
		fmt.Fprintf(stderr, "gloss: file watcher unavailable: %v\n", err)
	}

	onReady := func(addr string) {
		url := "http://" + addr
		fmt.Fprintf(stderr, "gloss: serving %s at %s\n", abs, url)
		if !*noOpen {
			if err := server.OpenBrowser(url); err != nil {
				fmt.Fprintf(stderr, "gloss: could not open browser: %v\n", err)
			}
		}
		// Tell the user how to connect any installed agent harness that
		// isn't wired to this endpoint yet. Silent once they all are.
		mcpURL := harness.URL(addr)
		harness.Print(stderr, harness.Pending(harness.SystemEnv(abs), mcpURL), mcpURL)
	}

	if err := srv.ListenAndServe(ctx, onReady); err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			fmt.Fprintf(stderr, "gloss: port %d is already in use; pick another with -port\n", *port)
		} else {
			fmt.Fprintf(stderr, "gloss: %v\n", err)
		}
		return 1
	}
	return 0
}

// defaultAuthor is the -author flag's default: the local OS user's
// username, so multi-person local setups (e.g. a shared machine) still
// get a real name attributed. Falls back to a generic label if the OS
// user can't be resolved (e.g. some sandboxed/CI environments).
func defaultAuthor() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return u.Username
	}
	return "reviewer"
}

// openStore creates <dir>/.gloss/gloss.db (and .gloss/ itself) and runs
// migrations. The server holds the store for its lifetime; the caller
// closes it once the server has stopped.
func openStore(dir string) (*store.Store, error) {
	glossDir := filepath.Join(dir, ".gloss")
	if err := os.MkdirAll(glossDir, 0o755); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(glossDir, "gloss.db"))
}
