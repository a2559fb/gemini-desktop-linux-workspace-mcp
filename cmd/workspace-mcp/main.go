// Command workspace-mcp is the stdio MCP server for one explicitly authorized
// Git repository.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example/gemini-workspace/internal/mcpserver"
	"github.com/example/gemini-workspace/internal/service"
)

const version = "0.2.0"

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, " ") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func main() {
	var (
		root      = flag.String("root", "", "explicit trusted Git repository root (or pass as positional argument)")
		stateDir  = flag.String("state-dir", "", "local state directory (default: $XDG_STATE_HOME/gemini-workspace)")
		ttl       = flag.Duration("ttl", 24*time.Hour, "session lifetime (0 disables expiry)")
		lspCmd    = flag.String("lsp-command", "", "LSP executable (default: gopls from PATH)")
		gitTimout = flag.Duration("git-timeout", 5*time.Second, "per-Git-command timeout")
		maxFile   = flag.Int64("max-file-bytes", 8<<20, "snapshot file size limit")
		maxEnt    = flag.Int("max-entries", 20000, "snapshot entry limit")
		maxTotal  = flag.Int64("max-total-bytes", 512<<20, "snapshot total byte limit")
		overviewB = flag.Int("overview-budget", service.DefaultOverviewBudget, "overview byte budget")
		diffB     = flag.Int("diff-budget", service.DefaultDiffBudget, "diff byte budget")
		changesB  = flag.Int("changes-budget", service.DefaultChangesBytes, "changes page byte budget")
		showVer   = flag.Bool("version", false, "print version and exit")
	)
	var lspArgs stringList
	flag.Var(&lspArgs, "lsp-arg", "LSP argument (repeatable)")
	flag.Parse()
	if *showVer {
		fmt.Println(version)
		return
	}
	args := flag.Args()
	if len(args) > 1 {
		fmt.Fprintln(os.Stderr, "usage: workspace-mcp [flags] [ROOT]")
		os.Exit(2)
	}
	if *root == "" && len(args) == 1 {
		*root = args[0]
	}
	if *root == "" {
		fmt.Fprintln(os.Stderr, "workspace-mcp: an explicit repository root is required (--root or positional argument)")
		os.Exit(2)
	}
	logger := log.New(os.Stderr, "workspace-mcp: ", log.LstdFlags)
	svc, err := service.New(service.Options{
		Root: *root, StateDir: *stateDir, TTL: *ttl, ToolVersion: version,
		GitTimeout: *gitTimout, MaxFileBytes: *maxFile, MaxEntries: *maxEnt, MaxTotalBytes: *maxTotal,
		OverviewBudget: *overviewB, DiffBudget: *diffB, ChangesByteBudget: *changesB,
		LSPCommand: *lspCmd, LSPArgs: []string(lspArgs),
		Warnf: func(format string, a ...any) { logger.Printf(format, a...) },
	})
	if err != nil {
		logger.Printf("startup failed: %v", err)
		os.Exit(1)
	}
	defer func() {
		if cerr := svc.Close(); cerr != nil {
			logger.Printf("cleanup warning: %v", cerr)
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	srv := mcpserver.New(svc)
	err = srv.Run(ctx, &mcp.StdioTransport{})
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		logger.Printf("server stopped: %v", err)
		os.Exit(1)
	}
}
