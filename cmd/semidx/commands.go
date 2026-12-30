package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/lgldsilva/semidx/internal/agent"
	"github.com/lgldsilva/semidx/internal/clientip"
	"github.com/lgldsilva/semidx/internal/config"
	"github.com/lgldsilva/semidx/internal/embed"
	"github.com/lgldsilva/semidx/internal/gitmeta"
	"github.com/lgldsilva/semidx/internal/indexing"
	"github.com/lgldsilva/semidx/internal/llm"
	"github.com/lgldsilva/semidx/internal/mcpinstall"
	"github.com/lgldsilva/semidx/internal/mcpserver"
	"github.com/lgldsilva/semidx/internal/pending"
	"github.com/lgldsilva/semidx/internal/search"
	"github.com/lgldsilva/semidx/internal/secretbox"
	"github.com/lgldsilva/semidx/internal/server"
	"github.com/lgldsilva/semidx/internal/store"
	"github.com/lgldsilva/semidx/internal/usage"
)

// systemDirs must never be indexed (runaway scan / disk blow-up guard).
var systemDirs = map[string]bool{
	"/": true, "/home": true, "/etc": true, "/usr": true, "/var": true,
	"/opt": true, "/bin": true, "/sbin": true, "/lib": true,
}

func (d *deps) applyPrivacy(force bool) {
	if ce, ok := d.emb.(*embed.ChainEmbedder); ok {
		ce.SetPrivacy(force || d.cfg.Privacy)
	}
}

// modelDims resolves the embedding dimensions for a model: the fixed keyword
// bucket in keyword-only mode, otherwise the provider's reported dims. Callers
// wrap the error with their own context.
func (d *deps) modelDims(ctx context.Context, model string) (int, error) {
	if d.keywordOnly {
		return store.KeywordDims, nil
	}
	info, err := d.emb.ModelInfo(ctx, model)
	if err != nil {
		return 0, err
	}
	if info.Dims <= 0 {
		// A zero/negative dims would silently create a broken chunk table
		// (EnsureChunksTable is a no-op on SQLite); fail early instead.
		return 0, fmt.Errorf("embedding model %q reports %d dims; check the model name (semidx models) or the provider", model, info.Dims)
	}
	return info.Dims, nil
}

// indexTarget is how a --project path resolves into the store's identity model:
// a git project (keyed by repo identity, rooted at the worktree toplevel) or a
// document folder (keyed by its absolute path). Shared by index and unlock so
// both agree on the same project.
type indexTarget struct {
	indexPath  string // walk root (repo toplevel for git; the path for docs)
	worktree   string // current worktree toplevel for git; "" for docs
	identity   string // stable key: git identity, or "path:<abs>" for docs
	sourceType string // "git" | "docs"
	name       string // display name (repo/dir basename)
}

func resolveTarget(ctx context.Context, projectPath string, docs bool) indexTarget {
	gi := gitmeta.Resolve(ctx, projectPath)
	if gi.IsGit && !docs {
		return indexTarget{gi.Toplevel, gi.Toplevel, gi.Identity, "git", projectNameFromPath(gi.Toplevel)}
	}
	abs, err := filepath.Abs(projectPath)
	if err != nil {
		abs = projectPath
	}
	return indexTarget{abs, "", "path:" + abs, "docs", projectNameFromPath(abs)}
}

// applyBranchSuffix suffixes the identity with #<branch> and the display name
// with @<branch> so a git project indexed with --branch gets its own project
// row. For non-git (docs) projects the branch flag is silently ignored.
func applyBranchSuffix(tgt indexTarget, branch string) indexTarget {
	if branch != "" && tgt.sourceType == "git" {
		tgt.identity = tgt.identity + "#" + branch
		tgt.name = tgt.name + "@" + branch
	}
	return tgt
}

// docsFlagHint echoes " --docs" when the docs flag was used, so a printed
// unlock hint reproduces the same invocation.
func docsFlagHint(docs bool) string {
	if docs {
		return " --docs"
	}
	return ""
}

// printIndexHeader prints the pre-index banner: the model and its dims, or the
// keyword-only notice when no embeddings are used.
func printIndexHeader(tgt indexTarget, model string, dims int, keywordOnly, astOnly bool) {
	if astOnly {
		fmt.Printf("Indexing project: %s\nPath: %s (%s)\nMode: AST-only (keyword-only with symbol enrichment)\n", tgt.name, tgt.indexPath, tgt.sourceType)
		return
	}
	if keywordOnly {
		fmt.Printf("Indexing project: %s\nPath: %s (%s)\nMode: keyword-only (no embeddings)\n", tgt.name, tgt.indexPath, tgt.sourceType)
		return
	}
	fmt.Printf("Indexing project: %s\nPath: %s (%s)\nModel: %s (dims=%d)\n", tgt.name, tgt.indexPath, tgt.sourceType, model, dims)
}

// recordEncryptedPending saves the password-protected files that `index`
// skipped so `semidx unlock` can find them later, and points the user at it. A
// no-op when nothing was encrypted.
func recordEncryptedPending(tgt indexTarget, model, projectPath string, docs bool, stats *indexing.IndexStats) {
	if stats.FilesEncrypted == 0 {
		return
	}
	abs := make([]string, 0, len(stats.EncryptedPaths))
	for _, rel := range stats.EncryptedPaths {
		abs = append(abs, filepath.Join(tgt.indexPath, rel))
	}
	if err := pending.Save(tgt.identity, &pending.Registry{Project: tgt.name, Model: model, Files: abs}); err != nil {
		fmt.Fprintf(os.Stderr, "[warn] could not record encrypted files: %v\n", err)
	}
	fmt.Printf("Files needing a password: %d\n  → run: semidx unlock --project %s%s\n",
		stats.FilesEncrypted, projectPath, docsFlagHint(docs))
}

// indexCmdOpts groups flags for `semidx index` (keeps runIndex under the
// Sonar S107 parameter limit).
type indexCmdOpts struct {
	projectPath  string
	model        string
	gitSince     string
	branch       string
	maxFiles     int
	gitMode      bool
	verbose      bool
	privacy      bool
	watch        bool
	docs         bool
	toServer     bool
	embedLocally bool
	astOnly      bool
	force        bool
}

func newIndexCmd(d *deps) *cobra.Command {
	var opts indexCmdOpts
	c := &cobra.Command{
		Use:   "index",
		Short: "Index a project directory (local store; use --to-server or push for a server)",
		Long: `Index a project so it can be searched. By default this writes to a *local*
store (SQLite with --local / SEMIDX_LOCAL_INDEX, otherwise Postgres via
SEMIDX_DB_DSN). It does not upload to a server after "semidx login".

A git repo becomes one logical index keyed by its identity (shared across
worktrees/clones); any other folder — or one passed with --docs — is keyed by
its absolute path. Oversized and password-protected files are skipped; run
"semidx unlock" for the latter.

When remote mode is active (after login), plain "index" errors with next steps.
Use --to-server to push files to the server (same as "semidx push"), or
"--local index" to write a local index while keeping the login saved.

With --branch <name>, the project is registered as a separate index entry with
"name@branch" as the display name and "#branch" appended to the identity, so
each branch lives in its own project row. This works with any checkout — no
git checkout is performed; the currently checked-out content is indexed under
the branch label.

With no embedding provider configured, add --keyword to index text-only.`,
		Example: `  semidx index --project .                 # index the current repo locally
  semidx index --project ./docs --docs     # a plain document folder
  semidx index --project . --git           # also index recent git history
  semidx index --project . --keyword       # no embeddings, keyword-only
  semidx index --project . --branch develop  # index as "repo@develop"
  semidx index --to-server --project .     # push to the logged-in server
  semidx --local index --project .         # local index despite saved login`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runIndex(cmd, d, opts)
		},
	}
	c.Flags().StringVar(&opts.projectPath, "project", ".", "Path to the project directory (default: current directory)")
	c.Flags().StringVar(&opts.model, "model", "bge-m3", "Embedding model name")
	c.Flags().IntVar(&opts.maxFiles, "max-files", 0, "Limit number of files to index (0 = all)")
	c.Flags().BoolVar(&opts.docs, "docs", false, "Treat the path as a document folder (absolute-path identity), even inside a git repo")
	c.Flags().BoolVar(&opts.gitMode, "git", false, "Also index git history (git log -p)")
	c.Flags().StringVar(&opts.gitSince, "git-since", "30.days", "git log --since duration (e.g. 7.days)")
	c.Flags().StringVar(&opts.branch, "branch", "", "Index as a separate project for this branch (suffixes identity and display name; no git checkout performed)")
	c.Flags().BoolVar(&opts.verbose, "verbose", false, "Show detailed progress and errors")
	c.Flags().BoolVar(&opts.privacy, "privacy", false, "Force local-only providers (Ollama)")
	c.Flags().BoolVar(&opts.watch, "watch", false, "Watch for file changes and re-index automatically")
	c.Flags().BoolVar(&opts.toServer, "to-server", false, "Push files to the logged-in server instead of writing a local index (alias of push)")
	c.Flags().BoolVar(&opts.embedLocally, "embed-locally", false, "With --to-server: chunk and embed on this machine before upload")
	c.Flags().BoolVar(&opts.astOnly, "ast-only", false, "AST-only indexing (zero-cost, keyword-only but with symbol enrichment)")
	c.Flags().BoolVar(&opts.force, "force", false, "Reindex all files and rebuild chunks, symbols, and dependency edges")
	return c
}

// runIndex executes the core logic of `index`. Extracted from the RunE of
// newIndexCmd to reduce cognitive complexity.
func runIndex(cmd *cobra.Command, d *deps, opts indexCmdOpts) error {
	if systemDirs[filepath.Clean(opts.projectPath)] {
		return fmt.Errorf("refusing to index system directory: %s", filepath.Clean(opts.projectPath))
	}
	if d.remote() {
		return runIndexWhenRemote(cmd, d, opts)
	}
	if opts.toServer {
		return fmt.Errorf("--to-server requires a logged-in server: run `semidx login <url> --token ...` first")
	}
	return runIndexLocal(cmd, d, opts)
}

func runIndexWhenRemote(cmd *cobra.Command, d *deps, opts indexCmdOpts) error {
	if !opts.toServer {
		return errIndexInRemoteMode(d.client.ServerURL, opts.projectPath)
	}
	if opts.force {
		return fmt.Errorf("index --to-server does not support --force; use `semidx --local index --force` or push a fresh project")
	}
	if err := validateIndexToServer(opts.watch, opts.gitMode, opts.branch, d.keywordOnly || opts.astOnly); err != nil {
		return err
	}
	return runPush(cmd, d, &pushOptions{
		projectPath:  opts.projectPath,
		model:        opts.model,
		maxFiles:     opts.maxFiles,
		docs:         opts.docs,
		verbose:      opts.verbose,
		embedLocally: opts.embedLocally,
		priv:         opts.privacy,
	})
}

func runIndexLocal(cmd *cobra.Command, d *deps, opts indexCmdOpts) error {
	d.applyPrivacy(opts.privacy)
	ctx := cmd.Context()
	db, err := d.indexStore(ctx)
	if err != nil {
		return err
	}

	// A git project is one logical index keyed by repo identity; a non-git
	// dir (or --docs) is a document folder keyed by its absolute path.
	tgt := resolveTarget(ctx, opts.projectPath, opts.docs)

	// When --branch is set, suffix both the identity and display name so the
	// branch gets its own project row (separate from the main branch).
	tgt = applyBranchSuffix(tgt, opts.branch)

	// Keyword-only mode needs no model: dims come from the fixed text bucket.
	dims, err := resolveIndexDims(ctx, d, opts.model, opts.astOnly)
	if err != nil {
		return err
	}
	printIndexHeader(tgt, opts.model, dims, d.keywordOnly, opts.astOnly)

	if err := db.EnsureChunksTable(ctx, dims); err != nil {
		return fmt.Errorf("ensure chunks table: %w", err)
	}
	projectID, err := db.EnsureProjectIdentity(ctx, tgt.identity, tgt.name, tgt.indexPath, opts.model, tgt.sourceType, dims)
	if err != nil {
		return fmt.Errorf("register project: %w", err)
	}

	indexer := newCLIIndexer(db, d, tgt, opts, dims)
	start := time.Now()
	stats, err := indexer.IndexProject(ctx, projectID, tgt.indexPath, opts.model, opts.maxFiles)
	if err != nil {
		return fmt.Errorf("index project: %w", err)
	}
	printIndexDone(d.cfg.LocalIndexPath, stats, start)

	// Record password-protected files so `semidx unlock` can find them, and
	// point the user at it.
	recordEncryptedPending(tgt, opts.model, opts.projectPath, opts.docs, stats)

	// --watch mode: start the filesystem watcher after initial indexing.
	if opts.watch {
		watcher := indexing.NewWatcher(projectID, tgt.indexPath, opts.model, indexer)
		if err := watcher.Watch(ctx); err != nil && err != context.Canceled {
			return fmt.Errorf("watcher: %w", err)
		}
	}
	return nil
}

// resolveIndexDims returns the embedding dimensions to use for an indexing run.
// Keyword-only and AST-only modes share the fixed text bucket; otherwise the
// configured embedding provider reports the model's dims.
func resolveIndexDims(ctx context.Context, d *deps, model string, astOnly bool) (int, error) {
	if d.keywordOnly || astOnly {
		return store.KeywordDims, nil
	}
	dims, err := d.modelDims(ctx, model)
	if err != nil {
		return 0, fmt.Errorf("model info for %s: %w (no embedding provider reachable? re-run with --keyword to index text-only)", model, err)
	}
	return dims, nil
}

// newCLIIndexer wires the indexer used by the `semidx index` command from the
// shared deps, the resolved target and the parsed CLI options. Centralizing the
// builder keeps runIndexLocal readable and gives --watch a single indexer to
// attach its watcher to.
func newCLIIndexer(db store.IndexStore, d *deps, tgt indexTarget, opts indexCmdOpts, dims int) *indexing.Indexer {
	return indexing.NewIndexer(db, d.emb, dims, indexing.IndexerOpts{
		Workers:             d.cfg.IndexWorkers,
		EmbedBatchSize:      d.cfg.EmbedBatchSize,
		MaxFileSize:         d.cfg.MaxFileSize,
		MaxChunksPerFile:    d.cfg.MaxChunksPerFile,
		MaxChunksPerProject: d.cfg.MaxChunksPerProject,
		MaxFilesPerProject:  d.cfg.MaxFilesPerProject,
		Force:               opts.force,
		Verbose:             opts.verbose,
		GitMode:             opts.gitMode,
		GitSince:            opts.gitSince,
		OnProgress:          cliProgressHook(opts.verbose),
	}).
		SetKeywordOnly(d.keywordOnly || opts.astOnly).
		SetASTOnly(opts.astOnly).
		SetWorktree(tgt.worktree).
		SetPruneMissing(tgt.sourceType == "docs").
		SetSecretScan(tgt.indexPath, d.cfg.SecretScan || d.cfg.SecretBlockEmbedding, d.cfg.SecretBlockEmbedding)
}

// printIndexDone prints the post-index summary and any backend-specific scale
// warning. Extracted from runIndexLocal so its complexity stays under the gate.
// localIndexPath is non-empty when the active backend is the standalone SQLite
// store (the only backend that triggers the SQLite scale hint).
func printIndexDone(localIndexPath string, stats *indexing.IndexStats, start time.Time) {
	fmt.Printf("\nDone in %v\nFiles scanned: %d\nFiles indexed: %d\nFiles skipped (unchanged): %d\nChunks created: %d\nErrors: %d\n",
		time.Since(start), stats.FilesScanned, stats.FilesIndexed, stats.FilesSkipped, stats.ChunksCreated, stats.Errors)
	if localIndexPath != "" {
		indexing.MaybeWarnSQLiteScale(os.Stderr, stats.FilesIndexed, stats.ChunksCreated)
	}
}

// cliProgressHook returns an indexer progress callback that prints throttled
// live updates to stderr when --verbose is set, or nil to disable progress.
func cliProgressHook(enabled bool) func(done, total, filesIndexed, chunksCreated, errorCount int) {
	if !enabled {
		return nil
	}
	var lastShown atomic.Int64
	return func(done, total, filesIndexed, chunksCreated, errorCount int) {
		// Throttle noisy updates while still printing the final state.
		now := time.Now().UnixMilli()
		if total > 0 && done < total && now-lastShown.Load() < 400 {
			return
		}
		lastShown.Store(now)
		if total > 0 {
			pct := done * 100 / total
			if pct > 100 {
				pct = 100
			}
			fmt.Fprintf(os.Stderr, "[progress] %d%% (%d/%d files) indexed=%d chunks=%d errors=%d\n",
				pct, done, total, filesIndexed, chunksCreated, errorCount)
			return
		}
		fmt.Fprintf(os.Stderr, "[progress] done=%d indexed=%d chunks=%d errors=%d\n",
			done, filesIndexed, chunksCreated, errorCount)
	}
}

// validateIndexToServer rejects local-only index flags when aliasing to push.
func validateIndexToServer(watch, gitMode bool, branch string, keywordOnly bool) error {
	switch {
	case watch:
		return fmt.Errorf("index --to-server does not support --watch; use a local index or re-run push")
	case gitMode:
		return fmt.Errorf("index --to-server does not support --git; use `semidx repo add` for server-side git history")
	case branch != "":
		return fmt.Errorf("index --to-server does not support --branch; use `semidx repo add --branch` or push with a project --name")
	case keywordOnly:
		return fmt.Errorf("index --to-server does not support --keyword; keyword-only is a local indexing mode")
	}
	return nil
}

func newSearchCmd(d *deps) *cobra.Command {
	var (
		project, query, model string
		topK                  int
		privacy, asJSON       bool
		noLineNums            bool
		lineNumPad            int
	)
	c := &cobra.Command{
		Use:   "search",
		Short: "Semantic search over an indexed project",
		Long: `Search an indexed project with a natural-language query and get ranked
file:line matches. With no --project, semidx searches the project enclosing the
current directory, falling back to every indexed project (labeled per project).
When embeddings are unavailable it transparently falls back to keyword search.

For remote hits, --local-lines checks the same source file in the current Git
checkout. A local line is confirmed only for a unique, exact block of lines
in a matching repository. Local file contents stay on this machine.`,
		Example: `  semidx search --query "where is auth handled"
  semidx search --query "retry with backoff" --top-k 10
  semidx search --project ./my-repo --query "http timeout"
  semidx search --query "auth" --local-lines   # hits relocated to this checkout
  semidx search --query "auth" --json        # machine-readable output`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			results, err := d.runSearchTargets(cmd, project, query, model, topK, privacy)
			if err != nil {
				return err
			}
			if asJSON {
				return renderSearchJSON(os.Stdout, results)
			}
			return renderSearchResults(query, results, noLineNums, lineNumPad)
		},
	}
	addSearchFlags(c, &project, &query, &model, &topK, &privacy, &asJSON)
	c.Flags().BoolVar(&noLineNums, "no-line-numbers", false, "Omit per-line numbers in content previews")
	c.Flags().IntVar(&lineNumPad, "line-number-pad", 4, "Padding width for line numbers")
	return c
}

// renderSearchResults prints human-readable search results, tagging each block
// with its project name when more than one project was searched.
func renderSearchResults(query string, results []projSearch, noLineNums bool, lineNumPad int) error {
	multi := len(results) > 1
	if multi {
		fmt.Printf("Query: %s (searching %d projects)\n\n", query, len(results))
	}
	for _, ps := range results {
		if err := renderProjectSearch(query, ps, multi, noLineNums, lineNumPad); err != nil {
			return err
		}
	}
	return nil
}

// renderProjectSearch prints one project's header and its formatted matches.
func renderProjectSearch(query string, ps projSearch, multi bool, noLineNums bool, lineNumPad int) error {
	if multi {
		fmt.Printf("=== project: %s ===\n", ps.name)
	} else {
		fmt.Printf("Searching project: %s (model: %s)\nQuery: %s\n\n", ps.resp.Project.Name, ps.resp.Model, query)
	}
	if notice := search.DegradedNotice(ps.resp); notice != "" {
		fmt.Fprintf(os.Stderr, "%s\n\n", notice)
	} else if ps.resp.Fallback {
		fmt.Fprint(os.Stderr, "[warn] embedding unavailable — used keyword search\n\n")
	}
	fmt.Printf("Found %d results in %v\n\n", len(ps.resp.Results), ps.took)
	fmtr := search.HumanFormatter{NoLineNums: noLineNums, LineNumPad: lineNumPad}
	return fmtr.Format(os.Stdout, ps.resp)
}

func newSgrepCmd(d *deps) *cobra.Command {
	var (
		project, query, model string
		topK                  int
		privacy, asJSON       bool
	)
	c := &cobra.Command{
		Use:   "sgrep",
		Short: "Semantic search with classic grep output (file:line:content)",
		Long: `Like "search", but prints classic grep-style file:line:content (one line per
match) so results pipe cleanly into editors and scripts. Paths are absolute so
they stay correct even when searching across multiple projects.

With --local-lines, stdout contains only confirmed matches in the current
checkout. Unconfirmed hits are reported on stderr. Use --json for all hits
with their indexed lines and local status.`,
		Example: `  semidx sgrep --query "database connection pool"
  semidx sgrep --query "TODO" --project ./my-repo
  semidx sgrep --query "auth middleware" --local-lines | fzf`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			results, err := d.runSearchTargets(cmd, project, query, model, topK, privacy)
			if err != nil {
				return err
			}
			if asJSON {
				return renderSearchJSON(os.Stdout, results)
			}
			warnSgrepDegraded(results)
			// Single project: keep the exact classic anchoring (protects the sgrep
			// golden).
			if len(results) == 1 {
				resp := results[0].resp
				path := d.sgrepProjectPath(cmd.Context(), results[0].projectPath, resp.Project.Path)
				return search.GrepFormatter{ProjectPath: path, Warnings: os.Stderr}.Format(os.Stdout, resp)
			}
			return renderSgrepMulti(results)
		},
	}
	addSearchFlags(c, &project, &query, &model, &topK, &privacy, &asJSON)
	return c
}

// sgrepProjectPath picks the path grep output is anchored at for a single
// project. A resolved target path wins (including a matching git worktree),
// followed by the remote cwd fallback and finally the stored project path.
func (d *deps) sgrepProjectPath(ctx context.Context, resolved, stored string) string {
	if resolved != "" {
		return resolved
	}
	if d.remote() {
		if wd, e := os.Getwd(); e == nil {
			return wd
		}
		return stored
	}
	if wt := currentWorktreeRoot(ctx); wt != "" {
		return wt
	}
	return stored
}

// warnSgrepDegraded prints one warning to stderr (never stdout — the
// grep-style stream must stay pipeable) when any searched project degraded or
// fell back to keyword results.
func warnSgrepDegraded(results []projSearch) {
	for _, ps := range results {
		if notice := search.DegradedNotice(ps.resp); notice != "" {
			fmt.Fprintf(os.Stderr, "%s\n", notice)
			return
		}
	}
	for _, ps := range results {
		if ps.resp != nil && ps.resp.Fallback {
			fmt.Fprintln(os.Stderr, "[warn] embedding unavailable — keyword results (not semantic)")
			return
		}
	}
}

// renderSgrepMulti prints grep-style output across projects, anchoring each
// result at its own project's path so the absolute file:line stays correct and
// shows which project it came from.
func renderSgrepMulti(results []projSearch) error {
	for _, ps := range results {
		if err := (search.GrepFormatter{ProjectPath: ps.projectPath}).Format(os.Stdout, ps.resp); err != nil {
			return err
		}
	}
	return nil
}

func addSearchFlags(c *cobra.Command, project, query, model *string, topK *int, privacy, asJSON *bool) {
	c.Flags().StringVar(project, "project", "", "Project path or name (default: the project enclosing the current directory, else all)")
	c.Flags().StringVar(query, "query", "", "Search query")
	c.Flags().IntVar(topK, "top-k", 5, "Number of results")
	c.Flags().StringVar(model, "model", "", "Override embedding model (default: project model)")
	c.Flags().BoolVar(privacy, "privacy", false, "Force local-only providers (Ollama)")
	c.Flags().BoolVar(asJSON, "json", false, "Output results as JSON")
	c.Flags().Bool("local-lines", false, "Remote search: locate exact matches in this Git checkout without uploading files")
	c.Flags().Bool("graph", false, "Expand results via dependency graph (Graph-RAG)")
	c.Flags().Int("graph-depth", 2, "Max BFS depth for graph expansion")
	_ = c.MarkFlagRequired("query")
}

func newModelsCmd(d *deps) *cobra.Command {
	return &cobra.Command{
		Use:   "models",
		Short: "List available embedding models",
		Long: `List the embedding models advertised by the configured providers (the chain
Gemini → Groq → OpenRouter → Ollama Cloud → local Ollama).`,
		Example: "  semidx models",
		RunE: func(cmd *cobra.Command, _ []string) error {
			models, err := d.emb.ListModels(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Println("Available embedding models:")
			for _, m := range models {
				fmt.Printf("  - %s\n", m)
			}
			return nil
		},
	}
}

func newDropCmd(d *deps) *cobra.Command {
	var confirm bool
	c := &cobra.Command{
		Use:   "drop",
		Short: "Drop all indexed data",
		Long: `Delete ALL indexed data — every project, file and chunk — from the active
local store (SQLite, or Postgres via SEMIDX_DB_DSN). On a multi-tenant Postgres
store only the current tenant's projects are deleted (the default tenant for
the CLI); other tenants are left untouched. This is destructive and cannot be
undone. You must confirm: either type "yes" at the interactive prompt, or pass
--confirm (e.g. in scripts).`,
		Example: "  semidx drop --confirm",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !confirm {
				fmt.Fprint(os.Stderr, "This permanently deletes ALL indexed data. Type 'yes' to continue (or pass --confirm): ")
				var answer string
				// A non-interactive stdin (pipe/CI with no input) yields EOF here, so
				// answer stays empty and the drop is safely aborted.
				_, _ = fmt.Scanln(&answer)
				if strings.ToLower(strings.TrimSpace(answer)) != "yes" {
					fmt.Fprintln(os.Stderr, "Aborted.")
					return nil
				}
			}
			db, err := d.indexStore(cmd.Context())
			if err != nil {
				return err
			}
			if err := db.DropAll(cmd.Context()); err != nil {
				return err
			}
			fmt.Println("All indexed data dropped.")
			return nil
		},
	}
	c.Flags().BoolVar(&confirm, "confirm", false, "Skip the interactive prompt and drop immediately (for scripts)")
	return c
}

func newStatusCmd(d *deps) *cobra.Command {
	var projectPath, branch string
	c := &cobra.Command{
		Use:   "status",
		Short: "Show indexing status of a project",
		Long: `Show the indexing status of a project: whether it is ready, how many files
are indexed, and what embedding model is in use. Uses the active backend
(remote after login, or local with --local / --backend local).`,
		Example: `  semidx status                          # show status for the current project
  semidx status --project ./my-repo      # show status for a specific project
  semidx status --project . --branch develop  # match index --branch develop
  semidx --local status                  # local index even if logged in`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if d.remote() {
				return runStatusRemote(ctx, d, projectPath)
			}
			return runStatusLocal(ctx, d, projectPath, branch)
		},
	}
	c.Flags().StringVar(&projectPath, "project", ".", "Path to the project directory (default: current directory)")
	c.Flags().StringVar(&branch, "branch", "", "Branch suffix used at index time (must match index --branch)")
	return c
}

func runStatusRemote(ctx context.Context, d *deps, projectPath string) error {
	api := d.apiClient()
	p, err := d.resolveRemoteCLIProject(ctx, api, projectPath)
	if err != nil {
		return err
	}
	resp, err := api.Status(ctx, p.Name)
	if err != nil {
		return err
	}
	fmt.Printf("Project: %s\n", resp.Name)
	if resp.Identity != "" {
		fmt.Printf("Identity: %s\n", resp.Identity)
	}
	fmt.Printf("Source: %s\n", resp.SourceType)
	fmt.Printf("Backend: remote (%s)\n", d.client.ServerURL)
	fmt.Printf("Status: %s\n", resp.Status)
	if resp.Model != "" {
		fmt.Printf("Model: %s\n", resp.Model)
	}
	fmt.Printf("Total indexed: %d files\n", resp.TotalFiles)
	fmt.Println("Run `semidx push` to check for stale files.")
	return nil
}

func runStatusLocal(ctx context.Context, d *deps, projectPath, branch string) error {
	tgt := resolveTarget(ctx, projectPath, false)
	tgt = applyBranchSuffix(tgt, branch)
	db, err := d.indexStore(ctx)
	if err != nil {
		return err
	}
	proj, err := db.GetProjectByIdentity(ctx, tgt.identity)
	if err != nil {
		proj, err = db.GetProject(ctx, tgt.name)
		if err != nil {
			return fmt.Errorf("project not found — index it first with `semidx index --project %s`", projectPath)
		}
	}
	hashes, err := db.ListFileHashes(ctx, proj.ID)
	if err != nil {
		return fmt.Errorf("list files: %w", err)
	}
	fmt.Printf("Project: %s\n", proj.Name)
	if proj.Identity != "" {
		fmt.Printf("Identity: %s\n", proj.Identity)
	}
	fmt.Printf("Source: %s\n", proj.SourceType)
	fmt.Printf("Backend: local\n")
	fmt.Printf("Status: %s\n", proj.Status)
	if proj.Model != "" {
		fmt.Printf("Model: %s\n", proj.Model)
	}
	fmt.Printf("Total indexed: %d files\n", len(hashes))
	fmt.Println("Run `semidx index` to reindex.")
	return nil
}

func newServeCmd(d *deps) *cobra.Command {
	var showBootstrapToken bool
	var mcpHTTP bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the HTTP API server",
		Long: `Run the semidx HTTP API server (and the embedded web admin at /admin). On
first run it generates a one-time bootstrap admin token. Requires Postgres
(SEMIDX_DB_DSN); listens on SEMIDX_LISTEN_ADDR.

--mcp-http (or SEMIDX_MCP_HTTP=1) additionally serves the MCP protocol over
Streamable HTTP at /mcp, behind the same bearer-token auth as the REST API
(read scope; semantic_reindex needs write). Never expose the listen address
without that auth in front.`,
		Example: `  semidx serve
  SEMIDX_LISTEN_ADDR=:8080 semidx serve
  SEMIDX_MCP_HTTP=1 semidx serve`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			db, err := d.database(cmd.Context())
			if err != nil {
				return err
			}
			log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
			srv := server.New(db, d.emb, log)
			srv.SetGitAllowFile(d.cfg.GitAllowFile)
			srv.SetGitAuth(d.cfg.GitSSLNoVerify, d.cfg.GitToken, d.cfg.GitUser)
			srv.SetGitTokenHosts(d.cfg.GitTokenHosts)
			proxies, err := clientip.New(d.cfg.TrustedProxies)
			if err != nil {
				return fmt.Errorf("SEMIDX_TRUSTED_PROXIES: %w", err)
			}
			srv.SetClientIPResolver(proxies)
			if d.cfg.GitToken != "" && len(d.cfg.GitTokenHosts) == 0 {
				log.Warn("SEMIDX_GIT_TOKEN is set but SEMIDX_GIT_TOKEN_HOSTS is empty: the token will not be sent to any host")
			}
			box, err := secretbox.New(d.cfg.SecretKey)
			if err != nil {
				return fmt.Errorf("SEMIDX_SECRET_KEY: %w", err)
			}
			srv.SetSecretBox(box)
			srv.SetMetricsToken(d.cfg.MetricsToken)
			srv.SetIndexLimits(server.IndexLimits{
				MaxFileSize:         d.cfg.MaxFileSize,
				MaxChunksPerFile:    d.cfg.MaxChunksPerFile,
				MaxChunksPerProject: d.cfg.MaxChunksPerProject,
				MaxFilesPerProject:  d.cfg.MaxFilesPerProject,
			})

			if mcpHTTP || envTruthy("SEMIDX_MCP_HTTP") {
				mcpserver.Version = version
				srv.EnableMCPHTTP()
				fmt.Fprintln(os.Stderr, "MCP Streamable HTTP endpoint enabled at /mcp (bearer auth required)")
			}

			if err := d.bootstrapServer(cmd.Context(), srv, box, showBootstrapToken); err != nil {
				return err
			}
			srv.StartWorkers(cmd.Context(), d.cfg.IndexWorkers, d.cfg.DataDir)
			host := d.cfg.ListenAddr
			if host == "" {
				host = ":8080"
			}
			if strings.HasPrefix(host, ":") {
				host = "localhost" + host
			}
			fmt.Fprintf(os.Stderr, "Web admin UI: http://%s/admin\n", host)
			return srv.Run(cmd.Context(), d.cfg.ListenAddr)
		},
	}
	cmd.Flags().BoolVar(&showBootstrapToken, "show-bootstrap-token", false, "Display the one-time bootstrap admin token (generated on first run)")
	cmd.Flags().BoolVar(&mcpHTTP, "mcp-http", false, "Serve the MCP protocol over Streamable HTTP at /mcp (authenticated; also SEMIDX_MCP_HTTP=1)")
	return cmd
}

// envTruthy reports whether an env var is set to a truthy value (anything but
// "", "0", "false", "no", case-insensitive).
func envTruthy(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "", "0", "false", "no":
		return false
	}
	return true
}

// bootstrapServer runs the one-time server setup: bootstrap admin token + user,
// optional JWT control tokens, and mounting the web admin UI. The bootstrap
// token is written to a file inside DataDir (bootstrap-token.txt) so it never
// leaks to stderr/systemd/journald; pass showBootstrapToken=true to also print
// it to stderr for interactive use.
func (d *deps) bootstrapServer(ctx context.Context, srv *server.Server, box *secretbox.Box, showBootstrapToken bool) error {
	token, err := srv.EnsureBootstrapToken(ctx, d.cfg.BootstrapToken)
	if err != nil {
		return fmt.Errorf("bootstrap token: %w", err)
	}
	if token != "" {
		// Write to a well-known file with restricted permissions, never to stderr
		// so it doesn't leak into systemd/journald logs.
		tokenFile := filepath.Join(d.cfg.DataDir, "bootstrap-token.txt")
		if err := os.MkdirAll(filepath.Dir(tokenFile), 0o700); err != nil {
			return fmt.Errorf("bootstrap token dir: %w", err)
		}
		if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
			return fmt.Errorf("bootstrap token file: %w", err)
		}
		if showBootstrapToken {
			fmt.Fprintf(os.Stderr, "bootstrap admin token (shown once — save it): %s\n", token)
		}
		fmt.Fprintf(os.Stderr, "bootstrap admin token saved to %s (use --show-bootstrap-token to display it)\n", tokenFile)
	}
	adminUser, err := srv.EnsureBootstrapAdmin(ctx, d.cfg.BootstrapAdminUser, d.cfg.BootstrapAdminPassword)
	if err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	if adminUser != "" {
		fmt.Fprintf(os.Stderr, "bootstrap web admin user created: %s\n", adminUser)
	}
	if d.cfg.JWTSecret != "" {
		if err := srv.EnableJWT(d.cfg.JWTSecret); err != nil {
			return fmt.Errorf("enable JWT control tokens: %w", err)
		}
	}
	adminUI, err := srv.MountAdmin(d.cfg.CookieSecure, d.cfg.CSRFKey)
	if err != nil {
		return fmt.Errorf("mount admin UI: %w", err)
	}
	if pipeline := d.buildAdminChatPipeline(); pipeline != nil {
		adminUI.SetChat(pipeline)
	}
	adminUI.SetGitHub(d.cfg.GithubToken, "")
	adminUI.SetSecretBox(box)
	return nil
}

func newMCPCmd(d *deps) *cobra.Command {
	var tools []string
	var toolProfile string
	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run the MCP server over stdio (proxying to a server, or over the local index)",
		Long: `Run the Model Context Protocol server over stdio so AI agents can call
semantic_search / semantic_projects / semantic_reindex. Proxies a configured
server, or serves the local index directly. Use "semidx mcp install" to wire it
into an agent client. (stdout carries the protocol — logs go to stderr.)

Restrict the exposed tools with --tools (repeatable or comma-separated) or the
SEMIDX_MCP_TOOLS env var (comma-separated; the flag wins), or choose a curated
--tool-profile (search, workspace, code-intel, all). Valid tool names:
` + strings.Join(mcpserver.ToolNames(), ", ") + `.
Profiles are mutually exclusive with --tools and keep low-value capabilities
out of the model context by default. SEMIDX_MCP_PROFILE is used when the flag
is omitted.
Capability-gated tools (repo_*, semantic_search_multi, semantic_ask) are only
served when the backend supports them, allowlisted or not.

When a default project is configured (default_project in the client config, or
SEMIDX_DEFAULT_PROJECT), tools may omit their "project" argument and the
default is used.`,
		Example: `  semidx mcp                                  # run the stdio server
  semidx mcp --tools semantic_search,semantic_status
  semidx mcp --tool-profile search
  semidx mcp install --client claude-code --apply`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			effectiveProfile := toolProfile
			if !cmd.Flags().Changed("tool-profile") {
				effectiveProfile = os.Getenv("SEMIDX_MCP_PROFILE")
			}
			return runMCPServer(cmd.Context(), d, mcpToolAllowlist(cmd.Flags().Changed("tools"), tools, d.cfg), effectiveProfile)
		},
	}
	cmd.Flags().StringSliceVar(&tools, "tools", nil,
		"expose only these MCP tools (comma-separated or repeated; default: all)")
	cmd.Flags().StringVar(&toolProfile, "tool-profile", "", "curated MCP tool profile: search, workspace, code-intel, or all")
	cmd.AddCommand(newMCPInstallCmd())
	return cmd
}

// mcpToolAllowlist resolves the effective MCP tool allowlist: the --tools flag
// when passed (even if empty — an explicit reset), else SEMIDX_MCP_TOOLS from
// the layered config (env > .env > user config file).
func mcpToolAllowlist(flagSet bool, flagValues []string, cfg *config.Config) []string {
	if flagSet {
		return flagValues
	}
	if cfg != nil {
		return cfg.MCPTools
	}
	return nil
}

func runMCPServer(ctx context.Context, d *deps, allowedTools []string, profile string) error {
	// Keep the MCP implementation identity aligned with the binary version
	// (release tags and commit metadata are injected into this package at build).
	mcpserver.Version = version
	opts := mcpserver.Options{AllowedTools: allowedTools, Profile: profile}
	// Default project for tool calls that omit "project"
	// (clientconfig.DefaultProject; SEMIDX_DEFAULT_PROJECT overrides the file).
	if d.client != nil {
		opts.DefaultProject = d.client.DefaultProject
	}
	if d.remote() {
		cli := d.apiClient()
		return mcpserver.RunWithOptions(ctx, mcpserver.WithRemoteUsage(mcpserver.NewClientBackend(cli), cli), opts)
	}
	db, err := d.indexStore(ctx)
	if err != nil {
		return err
	}
	svc := search.NewService(db, d.emb)
	if uw, ok := db.(usage.StoreWriter); ok {
		logQueries := os.Getenv("SEMIDX_USAGE_LOG_QUERIES") == "1" ||
			strings.EqualFold(os.Getenv("SEMIDX_USAGE_LOG_QUERIES"), "true")
		svc.WithUsage(&usage.StoreRecorder{Store: uw, LogQueries: logQueries})
	}

	var sel config.ChatLLM
	chatOK := false
	if d.cfg != nil {
		sel, chatOK = d.cfg.ResolveChatLLM()
	}

	caps := agent.Capabilities{Flags: agent.CapLocalGit | agent.CapIndexLocal}
	if chatOK {
		caps.Flags |= agent.CapChatLLM | agent.CapToolCalling
	}
	backend := mcpserver.NewLocalBackend(svc, db, d.keywordOnly, caps)
	if us, ok := db.(store.UsageStore); ok {
		backend = mcpserver.WithUsage(backend, us)
	}
	if chatOK {
		backend = wrapMCPServerWithAgent(ctx, d, db, svc, sel, backend)
	}
	return mcpserver.RunWithOptions(ctx, backend, opts)
}

func wrapMCPServerWithAgent(ctx context.Context, d *deps, db store.IndexStore, svc *search.Service, sel config.ChatLLM, backend mcpserver.Backend) mcpserver.Backend {
	model, err := llm.ResolveModel(ctx, llm.ProviderConfig{
		Type:    llm.ProviderType(sel.Provider),
		APIKey:  sel.APIKey,
		BaseURL: sel.BaseURL,
	}, sel.Model)
	if err != nil {
		slog.Warn("agentic ask disabled: could not resolve chat model", "error", err)
		return backend
	}
	resolver := agent.NewScopeResolver(db)
	tools := agent.ReadTools(svc, db, resolver)
	if pol, ok := agent.ParseActionPolicy(d.cfg.AgentActions); ok {
		indexer := indexing.NewIndexer(db, d.emb, 0, indexing.IndexerOpts{
			Logger:  slog.Default(),
			Workers: 2,
		})
		tools = append(tools, agent.ActionTools(db, indexer, nil, pol, nil)...)
	}
	temp := sel.Temperature
	runner := agent.NewRunner(model, tools, agent.RunnerConfig{
		SystemPrompt: agent.SystemPrompt,
		Temperature:  &temp,
	})
	return mcpserver.NewAgenticAskBackend(backend, runner)
}

// newMCPInstallCmd registers semidx's stdio MCP server in an agent's config,
// modeled on ai-memory's `install-mcp`: print a snippet by default, or --apply
// it idempotently (backup + replace the named entry, preserving the rest).
// mcpInstallOpts groups flags for `semidx mcp install` (keeps runMCPInstall
// under the Sonar S107 parameter limit).
type mcpInstallOpts struct {
	clientID   string
	name       string
	configFile string
	transport  string
	serverURL  string
	bearerEnv  string
	envPairs   []string
	apply      bool
	list       bool
	all        bool
}

func newMCPInstallCmd() *cobra.Command {
	var opts mcpInstallOpts
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Register the semidx MCP server in an agent's config (Claude Code, Cursor, Gemini CLI, VS Code, OpenCode, Codex)",
		Long: "Register semidx's MCP server in a coding agent's configuration.\n\n" +
			"By default it PRINTS the config snippet and its target path; pass --apply to\n" +
			"merge it in place (a timestamped .bak is written first and other servers are\n" +
			"preserved). Pass --all to apply to every supported client at once.\n" +
			"Pass --env KEY=VAL (repeatable) to add environment variables to the entry\n" +
			"(\"env\" block; \"environment\" for OpenCode; inline env table for Codex).\n\n" +
			"--transport http registers a REMOTE server instead: the config points at a\n" +
			"running `semidx serve --mcp-http` endpoint (--url, e.g. https://host/mcp) and\n" +
			"authenticates with \"Authorization: Bearer\" read from the env var named by\n" +
			"--bearer-env, so no token is written to the config file. Clients whose config\n" +
			"format has no HTTP/SSE support are skipped with a warning.\n\n" +
			"Supported clients:\n\n" + mcpinstall.ClientList(),
		Example: "  semidx mcp install --list\n  semidx mcp install --client claude-code --apply\n" +
			"  semidx mcp install --client codex --env SEMIDX_LOCAL_INDEX=1 --apply\n  semidx mcp install --all --apply\n" +
			"  semidx mcp install --client claude-code --transport http --url https://semidx.lan/mcp --bearer-env SEMIDX_TOKEN --apply",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runMCPInstall(cmd, opts)
		},
	}
	cmd.Flags().StringVar(&opts.clientID, "client", "claude-code", "target agent client (see --list)")
	cmd.Flags().StringVar(&opts.name, "name", "semidx", "server entry name in the client config")
	cmd.Flags().BoolVar(&opts.apply, "apply", false, "write the config in place (default: print the snippet)")
	cmd.Flags().StringVar(&opts.configFile, "config-file", "", "override the client's config file path")
	cmd.Flags().BoolVar(&opts.list, "list", false, "list supported clients and exit")
	cmd.Flags().BoolVar(&opts.all, "all", false, "apply to every supported client at once (implies --apply)")
	cmd.Flags().StringArrayVar(&opts.envPairs, "env", nil, "environment variable for the server entry (KEY=VAL, repeatable)")
	cmd.Flags().StringVar(&opts.transport, "transport", mcpinstall.TransportStdio, "server transport: stdio (local process) or http (remote Streamable HTTP endpoint)")
	cmd.Flags().StringVar(&opts.serverURL, "url", "", "the remote server's /mcp endpoint (required with --transport http)")
	cmd.Flags().StringVar(&opts.bearerEnv, "bearer-env", "", "env var name the client reads the Authorization Bearer token from (--transport http)")
	return cmd
}

func runMCPInstall(cmd *cobra.Command, o mcpInstallOpts) error {
	if o.list {
		fmt.Print(mcpinstall.ClientList())
		return nil
	}
	env, err := mcpinstall.ParseEnv(o.envPairs)
	if err != nil {
		return err
	}
	warnSecretEnvKeys(cmd.ErrOrStderr(), env)
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve semidx path: %w", err)
	}
	if abs, aerr := filepath.Abs(exe); aerr == nil {
		exe = abs
	}
	home, _ := os.UserHomeDir()
	configDir, _ := os.UserConfigDir()
	project, _ := os.Getwd()
	base := mcpinstall.Options{
		Name:      o.name,
		ExePath:   exe,
		Home:      home,
		ConfigDir: configDir,
		Project:   project,
		Env:       env,
		Transport: o.transport,
		URL:       o.serverURL,
		BearerEnv: o.bearerEnv,
	}
	if o.all {
		return installAll(base, o.apply)
	}
	opts := base
	opts.Client = o.clientID
	opts.FilePath = o.configFile
	path, snippet, err := mcpinstall.Snippet(opts)
	if err != nil {
		return err
	}
	if !o.apply {
		fmt.Printf("# %s — add to %s:\n\n%s\n", o.clientID, path, snippet)
		fmt.Print("Re-run with --apply to write this automatically.\n")
		return nil
	}
	written, err := mcpinstall.Apply(opts)
	if err != nil {
		return err
	}
	fmt.Printf("Registered MCP server %q for %s in %s\n", o.name, o.clientID, written)
	return nil
}

// warnSecretEnvKeys prints a stderr warning for env keys that look like
// credentials: --apply stores their values in a plain-text config file.
func warnSecretEnvKeys(w io.Writer, env map[string]string) {
	for _, k := range mcpinstall.EnvKeys(env) {
		if mcpinstall.LooksLikeSecret(k) {
			_, _ = fmt.Fprintf(w, "warning: --env %s looks like a secret; its value will be written in plain text to the client's config file\n", k)
		}
	}
}

// installAll applies the MCP server entry to every applyable client. Clients
// that cannot take the requested transport (e.g. --transport http on a
// stdio-only client) are skipped with a warning on stderr.
func installAll(base mcpinstall.Options, apply bool) error {
	clients := mcpinstall.ApplyableClients()
	for _, c := range clients {
		opts := base
		opts.Client = c.ID
		if apply {
			written, err := mcpinstall.Apply(opts)
			if err != nil {
				fmt.Fprintf(os.Stderr, "skipping %s: %v\n", c.ID, err)
				continue
			}
			fmt.Printf("Registered MCP server %q for %s in %s\n", base.Name, c.ID, written)
		} else {
			path, snippet, err := mcpinstall.Snippet(opts)
			if err != nil {
				fmt.Fprintf(os.Stderr, "skipping %s: %v\n", c.ID, err)
				continue
			}
			fmt.Printf("# %s — add to %s:\n\n%s\n", c.ID, path, snippet)
		}
	}
	return nil
}
