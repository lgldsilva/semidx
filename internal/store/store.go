// Package store persists projects, files and per-dimension chunk vectors in
// PostgreSQL/pgvector. Callers depend on the Store interface, so the indexer and
// search layers can be unit-tested against a fake while PgStore is exercised by
// integration tests against a real pgvector container.
package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"

	"github.com/lgldsilva/semidx/internal/chunker"
	"github.com/lgldsilva/semidx/internal/keyword"
	"github.com/lgldsilva/semidx/internal/tenant"
)

// maxDims bounds the embedding dimension used to name a chunks_<dims> table.
// It both rejects nonsense and hard-guards the dynamic table name (see ADR on
// per-dimension tables): dims is an int, so it can't inject, but validating it
// keeps the Sprintf'd identifier provably safe.
const maxDims = 16000

// hnswVectorLimit is pgvector's max dimension for an HNSW index over the
// `vector` type. Above it we index (and query) the `halfvec` cast instead.
const hnswVectorLimit = 2000

// Project is an indexed repository's metadata row.
type Project struct {
	ID            int
	TenantID      int
	WorkspaceID   int
	Name          string
	Path          string
	Model         string
	Status        string
	SourceType    string // "push" | "git" | "path" | "docs"
	GitURL        string // set when SourceType == "git"
	Branch        string // optional git branch
	Identity      string // stable dedup key (git remote/common-dir, or absolute path)
	Dims          int    // embedding dimension used for this project (0 = unknown/probe)
	LicenseSPDXID string // SPDX identifier detected from project files (e.g. "MIT")
	// PrivacyMode controls where project content may be embedded. The values are
	// cloud, hybrid (the default), or edge (local-only providers).
	PrivacyMode string
}

func activeWorkspaceID(ctx context.Context) int {
	if tc, ok := tenant.From(ctx); ok && tc.WorkspaceID > 0 {
		return tc.WorkspaceID
	}
	return 0
}

// Sentinel errors so callers (e.g. the HTTP layer) can map to status codes
// without depending on pgx internals.
var (
	ErrNotFound      = errors.New("not found")
	ErrProjectExists = errors.New("project already exists")
	ErrUserExists    = errors.New("user already exists")
	// ErrProjectAmbiguous is returned by by-name project lookups when the name
	// (not unique since migration 00008) matches more than one project.
	ErrProjectAmbiguous = errors.New("project name is ambiguous; use its id or identity")
)

// KeywordDims is the chunk-table dimension bucket used for keyword-only (no
// embedding) indexing. Text-only chunks carry a NULL embedding, so the concrete
// dimension is irrelevant — they all share this single small bucket.
const KeywordDims = 1

// Token is an API token record (the plaintext is never stored, only its hash).
// Kind is "opaque" for CLI keys or "jwt" for control tokens; for JWTs the stored
// hash is the token's jti.
type Token struct {
	ID         int
	TenantID   int
	UserID     int
	Name       string
	Scopes     []string
	Kind       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
}

// User is a web-UI account. PasswordHash is an argon2id encoded hash.
type User struct {
	ID           int
	Username     string
	PasswordHash string
	Role         string // "admin" | "member"
	Disabled     bool
}

// SearchResult is one hit from a similarity or keyword search. Score is a
// cosine similarity for vector hits and a backend-specific lexical rank for
// keyword hits; neither value is a probability.
type SearchResult struct {
	FilePath   string
	Content    string
	Score      float64
	StartLine  int
	EndLine    int
	Confidence string
	Symbol     string
	// Stale is true when the on-disk file content no longer matches the hash
	// captured at index time. Best-effort: false when the path is not local,
	// unreadable, or staleness could not be computed.
	Stale bool
	// IndexedAt is when the file version was last indexed (zero when unknown).
	IndexedAt time.Time
	// FileHash is the content hash of the exact file version this hit came
	// from (files.hash). Staleness compares the on-disk file against it, so a
	// path whose versions diverge across worktrees is judged against the
	// version the hit actually belongs to. Empty when the store did not report
	// it. Internal: not serialised.
	FileHash string
	// Source is how this hit was retrieved: "vector", "keyword", or "graph".
	// Empty means hybrid/unspecified (typical seed hit).
	Source string
	// GraphDepth is the BFS hop count when Source is "graph" (0 for seeds).
	GraphDepth int
	// LocalLines is set only by the remote CLI after search.
	LocalLines *LocalLines `json:"-"`
}

// LocalLinesStatus describes a literal match in the current checkout.
type LocalLinesStatus string

const (
	LocalLinesConfirmed   LocalLinesStatus = "confirmed"
	LocalLinesNotFound    LocalLinesStatus = "not_found"
	LocalLinesAmbiguous   LocalLinesStatus = "ambiguous"
	LocalLinesUnavailable LocalLinesStatus = "unavailable"
)

// LocalLines is embedded in CLI JSON only when --local-lines is requested.
// Only a confirmed match has a 1-based local range.
type LocalLines struct {
	Status     LocalLinesStatus `json:"local_lines"`
	StartLine  int              `json:"local_start_line,omitempty"`
	EndLine    int              `json:"local_end_line,omitempty"`
	Reason     string           `json:"local_lines_reason,omitempty"`
	SkipHeader bool             `json:"-"` // synthetic AST label, not a source line
}

// FileHashInfo is one row from the files table used for freshness checks.
type FileHashInfo struct {
	Hash      string
	IndexedAt time.Time
}

// IndexStore is the persistence subset needed to drive indexing and search:
// project/file/chunk lifecycle plus similarity and keyword lookup. It is
// deliberately smaller than Store so a standalone, PostgreSQL-free backend (see
// internal/localstore) can power the CLI's index/search path without
// implementing the server-only token, user, session and job operations.
type IndexStore interface {
	Close()
	Ping(ctx context.Context) error
	EnsureChunksTable(ctx context.Context, dims int) error
	UpsertProject(ctx context.Context, name, path, model string, dims int) (int, error)
	EnsureProjectIdentity(ctx context.Context, identity, name, path, model, sourceType string, dims int) (int, error)
	SetWorktreeFiles(ctx context.Context, projectID int, worktree string, files map[string]string) error
	PruneUnreferencedFiles(ctx context.Context, projectID int) (int64, error)
	CreateProject(ctx context.Context, name, model, sourceType, gitURL, branch string, dims int) (*Project, error)
	GetProject(ctx context.Context, name string) (*Project, error)
	GetProjectByID(ctx context.Context, id int) (*Project, error)
	GetProjectByIdentity(ctx context.Context, identity string) (*Project, error)
	ListProjects(ctx context.Context, limit, offset int) ([]Project, error)
	DeleteProject(ctx context.Context, name string) error
	UpdateProjectStatus(ctx context.Context, id int, status string) error
	UpdateProjectPath(ctx context.Context, id int, path string) error
	UpsertFile(ctx context.Context, projectID int, path, hash string, size int) (int, error)
	FileUpToDate(ctx context.Context, projectID int, path, hash string, dims int) (bool, error)
	CountProjectFiles(ctx context.Context, projectID int) (int, error)
	ListFileHashes(ctx context.Context, projectID int) (map[string]string, error)
	// ListFileHashesWithTime returns path→(hash, indexed_at) for every indexed
	// file of a project. Used by search to mark stale result previews.
	ListFileHashesWithTime(ctx context.Context, projectID int) (map[string]FileHashInfo, error)
	DeleteFileByPath(ctx context.Context, projectID int, path string) error
	// DeleteFileByID removes exactly one file row (by primary key); its chunks
	// are removed via FK cascade. Unlike DeleteFileByPath it leaves other hash
	// versions of the same path untouched, so it can roll back a single
	// incompletely-indexed version while preserving older searchable ones.
	DeleteFileByID(ctx context.Context, projectID, fileID int) error
	DeleteChunksForFile(ctx context.Context, projectID, fileID, dims int) error
	InsertChunks(ctx context.Context, projectID, fileID int, chunks []chunker.Chunk, embeddings [][]float32, dims int) error
	InsertChunksTextOnly(ctx context.Context, projectID, fileID int, chunks []chunker.Chunk, dims int) error
	SearchSimilar(ctx context.Context, projectID int, embedding []float32, dims, topK int) ([]SearchResult, error)
	SearchSimilarKeywords(ctx context.Context, projectID int, queryText string, dims, topK int) ([]SearchResult, error)
	SearchSimilarWorktree(ctx context.Context, projectID int, embedding []float32, dims, topK int, worktree string) ([]SearchResult, error)
	SearchSimilarKeywordsWorktree(ctx context.Context, projectID int, queryText string, dims, topK int, worktree string) ([]SearchResult, error)

	// UpdateProjectCommit stores the last indexed commit SHA for a git project.
	// Used by the git-diff incremental layer to compute changed files on re-index.
	UpdateProjectCommit(ctx context.Context, projectID int, commitSHA string) error

	// GetProjectCommit returns the last indexed commit SHA, or "" when none is
	// stored (first index or fallback to full walk).
	GetProjectCommit(ctx context.Context, projectID int) (string, error)

	// InsertFileDependencies replaces import/dependency edges for a source file.
	// Existing edges for sourceFile are removed first, then targets are inserted.
	InsertFileDependencies(ctx context.Context, projectID int, sourceFile string, targets []string) error

	// FetchGraphNeighbors returns the full dependency graph for a project as
	// source_file -> [target_file, ...] pairs. Returns an empty map if no
	// edges exist.
	FetchGraphNeighbors(ctx context.Context, projectID int) (map[string][]string, error)

	// FetchGraphPathsBFS returns file paths discovered via recursive BFS through
	// the dependency graph, starting from seedPaths, traversing both forward
	// (imports) and backward (imported-by) edges, to maxDepth. Returns a map of
	// file_path -> depth at which it was first discovered. Unlike FetchGraphNeighbors
	// which loads ALL edges into memory, this uses a WITH RECURSIVE CTE.
	FetchGraphPathsBFS(ctx context.Context, projectID int, seedPaths []string, maxDepth int) (map[string]int, error)

	// FetchChunksByPath returns chunks for a specific file path, ordered by
	// chunk_index. Returns empty slice if the file has no chunks.
	FetchChunksByPath(ctx context.Context, projectID int, filePath string, dims, limit int) ([]SearchResult, error)

	// FetchChunksByDirPrefix returns chunks for files whose path starts with the
	// given directory prefix (e.g. "internal/store/" matches "internal/store/store.go").
	// Returns empty slice if no files match.
	FetchChunksByDirPrefix(ctx context.Context, projectID int, dirPrefix string, dims, limit int) ([]SearchResult, error)

	// EnsureEmbeddingCacheTable creates the per-dimension embedding cache table
	// (embedding_cache_<dims> for Postgres, embedding_cache for SQLite) if it
	// does not already exist. This is a runtime DDL operation (not a static
	// migration) because the dimension is dynamic.
	EnsureEmbeddingCacheTable(ctx context.Context, dims int) error

	// LookupEmbeddingCache returns cached embeddings keyed by input hash
	// (SHA-256 of the full embedding input including symbol prefix).
	// Hashes that are not found in the cache are absent from the returned map.
	LookupEmbeddingCache(ctx context.Context, inputHashes []string, model string, dims int) (map[string][]float32, error)

	// InsertEmbeddingCache stores embeddings in the dimension-scoped cache table.
	// Uses ON CONFLICT (input_hash, model) DO NOTHING for concurrent safety.
	// inputHashes and embeddings must be the same length and correspond by index.
	InsertEmbeddingCache(ctx context.Context, inputHashes []string, model string, embeddings [][]float32, dims int) error

	// PruneEmbeddingCache removes all cache entries for the given dimension.
	// Phase 1: simple TRUNCATE/DELETE (not reference-based pruning).
	PruneEmbeddingCache(ctx context.Context, dims int) (int64, error)

	DropAll(ctx context.Context) error
}

// GraphChunkBatchStore is an optional Store extension: it fetches the
// representative chunks of many files in one round trip. Graph expansion can
// discover up to a hundred files per query, and fetching them one path at a
// time is a hundred sequential queries. Stores that do not implement it keep
// working through the per-path fallback.
type GraphChunkBatchStore interface {
	// FetchChunksByPaths returns up to limitPerPath chunks (ordered by
	// chunk_index) for each of the given file paths, keyed by path. Paths
	// without chunks are absent from the result rather than an error.
	FetchChunksByPaths(ctx context.Context, projectID int, paths []string, dims, limitPerPath int) (map[string][]SearchResult, error)
}

// FileVersionPruner bounds a canonical push project's path history after a
// newly indexed version has been stored. It is intentionally optional so the
// indexing interfaces remain usable by lightweight test stores.
type FileVersionPruner interface {
	PruneFileVersions(ctx context.Context, projectID int, path, keepHash string) error
}

// WorktreeFileRemover removes one path from one worktree's manifest without
// touching other content-addressed versions of that path. It is intentionally
// optional so lightweight indexing test stores remain source-compatible.
type WorktreeFileRemover interface {
	RemoveWorktreeFile(ctx context.Context, projectID int, worktree, path string) error
}

// WorktreeManifestEditor reads a worktree's manifest and adds single entries
// to it. The indexer uses it to keep the previous version of files that failed
// or were not visited in a run, and to reference in-flight versions under a
// pending manifest so a concurrent prune cannot reclaim them. Optional, like
// WorktreeFileRemover, so lightweight test stores remain source-compatible.
type WorktreeManifestEditor interface {
	WorktreeFiles(ctx context.Context, projectID int, worktree string) (map[string]string, error)
	AddWorktreeFile(ctx context.Context, projectID int, worktree, path, hash string) error
}

// ProjectStore groups project lifecycle operations.
type ProjectStore interface {
	UpsertProject(ctx context.Context, name, path, model string, dims int) (int, error)
	EnsureProjectIdentity(ctx context.Context, identity, name, path, model, sourceType string, dims int) (int, error)
	CreateProject(ctx context.Context, name, model, sourceType, gitURL, branch string, dims int) (*Project, error)
	GetProject(ctx context.Context, name string) (*Project, error)
	GetProjectByID(ctx context.Context, id int) (*Project, error)
	GetProjectByIdentity(ctx context.Context, identity string) (*Project, error)
	ListProjects(ctx context.Context, limit, offset int) ([]Project, error)
	DeleteProject(ctx context.Context, name string) error
	UpdateProjectStatus(ctx context.Context, id int, status string) error
}

// ProjectPolicyStore is an optional extension for stores that persist
// product-level project policies. It stays separate from ProjectStore so
// standalone and older test doubles remain source-compatible.
type ProjectPolicyStore interface {
	SetProjectPrivacy(ctx context.Context, projectID int, mode string) error
}

// RuntimeEdge describes an observed communication edge. A target may be
// another indexed project or an external service; both are useful in a SaaS
// portfolio graph.
type RuntimeEdge struct {
	TenantID          int       `json:"tenant_id"`
	WorkspaceID       int       `json:"workspace_id"`
	SourceProjectID   int       `json:"source_project_id"`
	SourceProjectName string    `json:"source_project"`
	TargetProjectID   int       `json:"target_project_id,omitempty"`
	TargetProjectName string    `json:"target_project"`
	SourceComponent   string    `json:"source_component,omitempty"`
	TargetComponent   string    `json:"target_component,omitempty"`
	Protocol          string    `json:"protocol,omitempty"`
	Environment       string    `json:"environment,omitempty"`
	RequestCount      int64     `json:"request_count"`
	ErrorCount        int64     `json:"error_count"`
	P95LatencyMS      float64   `json:"p95_latency_ms"`
	FirstSeen         time.Time `json:"first_seen"`
	LastSeen          time.Time `json:"last_seen"`
}

// RuntimeGraphStore persists observed runtime communication independently of
// the static file dependency graph. This optional interface lets the REST API,
// CLI and SQLite standalone mode share the same contract.
type RuntimeGraphStore interface {
	UpsertRuntimeEdges(ctx context.Context, sourceProjectID int, edges []RuntimeEdge) error
	ListRuntimeEdges(ctx context.Context, projectID int) ([]RuntimeEdge, error)
	ListWorkspaceRuntimeEdges(ctx context.Context, limit int) ([]RuntimeEdge, error)
}

// TenantQuota and TenantUsage are the first SaaS operations seam. Limits are
// zero when unlimited; billing can later map plans to these same fields.
type TenantQuota struct {
	TenantID        int
	Plan            string
	MaxProjects     int64
	MaxRuntimeEdges int64
}

type TenantUsage struct {
	TenantID     int
	Projects     int64
	RuntimeEdges int64
}

// QuotaStore is optional so old local/test stores continue to work. Server
// creation paths use it when present and fail open only for legacy stores.
type QuotaStore interface {
	GetTenantQuota(ctx context.Context) (*TenantQuota, error)
	SetTenantQuota(ctx context.Context, quota TenantQuota) error
	GetTenantUsage(ctx context.Context) (*TenantUsage, error)
}

// UserStore groups user management operations.
type UserStore interface {
	CreateUser(ctx context.Context, username, passwordHash, role string) (*User, error)
	GetUserByUsername(ctx context.Context, username string) (*User, error)
	GetUserByID(ctx context.Context, id int) (*User, error)
	ListUsers(ctx context.Context, limit, offset int) ([]User, error)
	SetUserPassword(ctx context.Context, id int, passwordHash string) error
	SetUserDisabled(ctx context.Context, id int, disabled bool) error
	CountUsers(ctx context.Context) (int, error)
}

// TokenStore groups API-token lifecycle operations.
type TokenStore interface {
	CreateToken(ctx context.Context, name, tokenHash string, scopes []string) (int, error)
	CreateUserToken(ctx context.Context, userID int, name, tokenHash string, scopes []string) (int, error)
	CreateJWTToken(ctx context.Context, userID int, name, jti string, scopes []string, expiresAt *time.Time) (int, error)
	TokenByHash(ctx context.Context, tokenHash string) (*Token, error)
	RevokeToken(ctx context.Context, id int) error
	RevokeUserToken(ctx context.Context, userID, id int) error
	ListUserTokens(ctx context.Context, userID int, kind string) ([]Token, error)
	CountTokens(ctx context.Context) (int, error)
}

// SessionStore groups web session operations.
type SessionStore interface {
	CreateSession(ctx context.Context, tokenHash string, userID int, expiresAt time.Time) error
	SessionUser(ctx context.Context, tokenHash string) (*User, error)
	DeleteSession(ctx context.Context, tokenHash string) error
	DeleteExpiredSessions(ctx context.Context) (int64, error)
}

// JobStore groups job-queue operations.
type JobStore interface {
	EnqueueJob(ctx context.Context, projectID int, jobType string) (int, error)
	EnqueueJobWithPayload(ctx context.Context, projectID int, jobType, payload string) (int, error)
	EnqueueBatchJob(ctx context.Context, projectID int, payload string) (int, error)
	ClaimJob(ctx context.Context) (*Job, error)
	CompleteJob(ctx context.Context, id, filesIndexed, chunksCreated, deletedFiles, errorCount int) error
	UpdateJobProgress(ctx context.Context, id, progressDone, progressTotal, filesIndexed, chunksCreated, errorCount int) error
	FailJob(ctx context.Context, id int, errMsg string) error
	GetJob(ctx context.Context, id int) (*Job, error)
	// ListRecentJobs returns the newest jobs for a project (id DESC), capped by limit.
	ListRecentJobs(ctx context.Context, projectID, limit int) ([]Job, error)
}

// JobNotifier is an optional extension for immediate job dispatch via Postgres
// LISTEN/NOTIFY. Implemented by PgStore; stores that don't support it (SQLite,
// remote client) return an error or are detected via interface assertion.
type JobNotifier interface {
	ListenJobInsert(ctx context.Context) (<-chan string, error)
}

// Store is the full persistence surface the server depends on. It composes all
// narrower role interfaces so callers that only need a subset can depend on
// the appropriate interface (ProjectStore, UserStore, TokenStore, SessionStore,
// JobStore or IndexStore) instead.
type Store interface {
	IndexStore
	ProjectStore
	UserStore
	TokenStore
	SessionStore
	JobStore
	UsageStore
}

// PgStore is the PostgreSQL/pgvector implementation of Store.
type PgStore struct {
	pool *pgxpool.Pool
}

// DBPoolStats is a read-only snapshot of pgxpool counters used for metrics.
type DBPoolStats struct {
	TotalConns    int32
	IdleConns     int32
	AcquiredConns int32
	MaxConns      int32
}

// compile-time assertion that PgStore satisfies Store.
var _ Store = (*PgStore)(nil)

// defaultPingDelays are the backoff intervals between initial-connection ping
// attempts (len+1 attempts total: 6 pings with 5 waits, 1s→16s).
var defaultPingDelays = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

// pingWithBackoff pings the pool with exponential backoff so a slow-to-start
// Postgres does not turn into a restart loop.
func pingWithBackoff(ctx context.Context, pool *pgxpool.Pool) error {
	return retryPing(ctx, pool.Ping, defaultPingDelays)
}

// retryPing calls ping up to len(delays)+1 times, waiting delays[i] before the
// (i+1)-th retry. It returns the last error if every attempt fails, and honours
// context cancellation before and during each wait. It is split out from
// pingWithBackoff so the retry logic can be unit-tested without a live pool.
func retryPing(ctx context.Context, ping func(context.Context) error, delays []time.Duration) error {
	maxAttempts := len(delays) + 1
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err := ping(ctx)
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == maxAttempts-1 {
			break
		}
		slog.Warn("db ping failed; retrying",
			"attempt", attempt+1, "max", maxAttempts, "err", lastErr, "retry_in", delays[attempt])

		// Respect context cancellation before and during the wait.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		timer := time.NewTimer(delays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

// NewPgStore connects (and pings) a pgxpool at connString and applies any
// pending schema migrations.
func NewPgStore(ctx context.Context, connString string) (*PgStore, error) {
	cfg, err := pgxpool.ParseConfig(connString)
	if err != nil {
		return nil, err
	}
	// Default pgxpool MaxConns is ~4 (numCPU). Job workers + LISTEN + API
	// handlers share this pool; keep headroom so auth lookups never starve.
	if cfg.MaxConns < 16 {
		cfg.MaxConns = 16
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pingWithBackoff(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	if err := migrate(ctx, connString); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	s := &PgStore{pool: pool}
	if err := s.applyTrigramIndexes(ctx); err != nil {
		slog.Warn("trigram indexes (non-fatal)", "err", err)
	}
	return s, nil
}

// Close releases the pool. It tolerates a nil receiver and an unopened pool so
// a teardown path can call it unconditionally after a failed connection.
func (s *PgStore) Close() {
	if s == nil || s.pool == nil {
		return
	}
	s.pool.Close()
}

// PoolStats returns current pgxpool connection counters for observability.
func (s *PgStore) PoolStats() DBPoolStats {
	st := s.pool.Stat()
	return DBPoolStats{
		TotalConns:    st.TotalConns(),
		IdleConns:     st.IdleConns(),
		AcquiredConns: st.AcquiredConns(),
		MaxConns:      st.MaxConns(),
	}
}

// Ping verifies the database connection (used by /readyz).
func (s *PgStore) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// chunksTable returns the safely-quoted table identifier for a dimension, or an
// error if the dimension is out of range.
func chunksTable(dims int) (string, error) {
	if dims < 1 || dims > maxDims {
		return "", fmt.Errorf("invalid embedding dimension %d (must be 1..%d)", dims, maxDims)
	}
	return pgx.Identifier{fmt.Sprintf("chunks_%d", dims)}.Sanitize(), nil
}

// embeddingCacheTable returns the safely-quoted table identifier for the
// per-dimension embedding cache table or an error if the dimension is out of range.
func embeddingCacheTable(dims int) (string, error) {
	if dims < 1 || dims > maxDims {
		return "", fmt.Errorf("invalid embedding dimension %d (must be 1..%d)", dims, maxDims)
	}
	return pgx.Identifier{fmt.Sprintf("embedding_cache_%d", dims)}.Sanitize(), nil
}

func (s *PgStore) EnsureChunksTable(ctx context.Context, dims int) error {
	table, err := chunksTable(dims)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			id SERIAL PRIMARY KEY,
			project_id INTEGER,
			file_id INTEGER,
			chunk_index INTEGER NOT NULL,
			content TEXT NOT NULL,
			embedding vector(%d),
			start_line INTEGER,
			end_line INTEGER,
			confidence TEXT NOT NULL DEFAULT 'AMBIGUOUS',
			symbol TEXT,
			created_at TIMESTAMP DEFAULT NOW(),
			UNIQUE(project_id, file_id, chunk_index),
			FOREIGN KEY (file_id) REFERENCES files(id) ON DELETE CASCADE,
			FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
		)`, table, dims)
	if _, err := s.pool.Exec(ctx, query); err != nil {
		return err
	}

	// Upgrade tables created before a column existed.
	for _, col := range []string{"start_line", "end_line"} {
		if _, err := s.pool.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS %s INTEGER", table, col)); err != nil {
			return err
		}
	}
	// v2 confidence tags: confidence defaults to AMBIGUOUS when absent.
	if _, err := s.pool.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS confidence TEXT NOT NULL DEFAULT 'AMBIGUOUS'", table)); err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN IF NOT EXISTS symbol TEXT", table)); err != nil {
		return err
	}

	idxFile := pgx.Identifier{fmt.Sprintf("idx_chunks_%d_file", dims)}.Sanitize()
	if _, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s(file_id)", idxFile, table)); err != nil {
		return err
	}
	idxProj := pgx.Identifier{fmt.Sprintf("idx_chunks_%d_project", dims)}.Sanitize()
	if _, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s(project_id)", idxProj, table)); err != nil {
		return err
	}

	// ANN index for cosine similarity. HNSW over `vector` maxes out at 2000
	// dims, so higher-dimensional models (e.g. Gemini 3072) index the halfvec
	// cast — SearchSimilar queries the matching expression so the index is used.
	idxHNSW := pgx.Identifier{fmt.Sprintf("idx_chunks_%d_hnsw", dims)}.Sanitize()
	opclass := "(embedding vector_cosine_ops)"
	if dims > hnswVectorLimit {
		opclass = fmt.Sprintf("((embedding::halfvec(%d)) halfvec_cosine_ops)", dims)
	}
	if _, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s USING hnsw %s", idxHNSW, table, opclass)); err != nil {
		return err
	}

	// GIN trigram index for ILIKE keyword search (see searchKeywords).
	trgmIdx := pgx.Identifier{fmt.Sprintf("chunks_%d_content_trgm", dims)}.Sanitize()
	if _, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s USING gin (content gin_trgm_ops)", trgmIdx, table)); err != nil {
		return err
	}

	// Also ensure the embedding cache table exists alongside the chunks table.
	if err := s.EnsureEmbeddingCacheTable(ctx, dims); err != nil {
		return err
	}

	return nil
}

// EnsureEmbeddingCacheTable creates the per-dimension embedding_cache table.
func (s *PgStore) EnsureEmbeddingCacheTable(ctx context.Context, dims int) error {
	table, err := embeddingCacheTable(dims)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`
		CREATE TABLE IF NOT EXISTS %s (
			input_hash  TEXT NOT NULL,
			model       TEXT NOT NULL,
			dims        INTEGER NOT NULL,
			embedding   vector(%d),
			created_at  TIMESTAMP NOT NULL DEFAULT NOW(),
			PRIMARY KEY (input_hash, model)
		)`, table, dims)
	_, err = s.pool.Exec(ctx, query)
	return err
}

// LookupEmbeddingCache returns cached embeddings keyed by input hash.
// Hashes not found in the cache are absent from the returned map.
func (s *PgStore) LookupEmbeddingCache(ctx context.Context, inputHashes []string, model string, dims int) (map[string][]float32, error) {
	if len(inputHashes) == 0 {
		return map[string][]float32{}, nil
	}

	table, err := embeddingCacheTable(dims)
	if err != nil {
		return nil, err
	}
	placeholders := make([]string, len(inputHashes))
	args := []any{model}
	for i, h := range inputHashes {
		placeholders[i] = fmt.Sprintf("$%d", i+2) // $1 is model
		args = append(args, h)
	}

	query := fmt.Sprintf(`SELECT input_hash, embedding FROM %s WHERE model = $1 AND input_hash IN (%s)`, table, strings.Join(placeholders, ","))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string][]float32, len(inputHashes))
	for rows.Next() {
		var inputHash string
		var pgvec pgvector.Vector
		if err := rows.Scan(&inputHash, &pgvec); err != nil {
			return nil, err
		}
		result[inputHash] = pgvec.Slice()
	}
	return result, rows.Err()
}

// InsertEmbeddingCache stores embeddings in the dimension-scoped cache table.
func (s *PgStore) InsertEmbeddingCache(ctx context.Context, inputHashes []string, model string, embeddings [][]float32, dims int) error {
	if len(inputHashes) != len(embeddings) {
		return fmt.Errorf("inputHashes and embeddings length mismatch: %d vs %d", len(inputHashes), len(embeddings))
	}
	if len(inputHashes) == 0 {
		return nil
	}

	table, err := embeddingCacheTable(dims)
	if err != nil {
		return err
	}
	query := fmt.Sprintf(`
		INSERT INTO %s (input_hash, model, dims, embedding)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (input_hash, model) DO NOTHING
	`, table)

	batch := &pgx.Batch{}
	for i, hash := range inputHashes {
		batch.Queue(query, hash, model, dims, pgvector.NewVector(embeddings[i]))
	}
	br := s.pool.SendBatch(ctx, batch)
	for range inputHashes {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	return br.Close()
}

// PruneEmbeddingCache removes all cache entries for the given dimension.
func (s *PgStore) PruneEmbeddingCache(ctx context.Context, dims int) (int64, error) {
	table, err := embeddingCacheTable(dims)
	if err != nil {
		return 0, err
	}
	var tag pgconn.CommandTag
	tag, err = s.pool.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE dims = $1", table), dims)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// applyTrigramIndexes scans for existing chunks_* tables (from prior runs) and
// adds GIN trigram indexes to each. Tables created after the migration runs
// via EnsureChunksTable already get the index; this catches tables that existed
// before the migration was applied.
func (s *PgStore) applyTrigramIndexes(ctx context.Context) error {
	rows, err := s.pool.Query(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_name ~ '^chunks_[0-9]+$'`)
	if err != nil {
		return err
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, tbl := range tables {
		idx := pgx.Identifier{tbl + "_content_trgm"}.Sanitize()
		tblSafe := pgx.Identifier{tbl}.Sanitize()
		if _, err := s.pool.Exec(ctx, fmt.Sprintf("CREATE INDEX IF NOT EXISTS %s ON %s USING gin (content gin_trgm_ops)", idx, tblSafe)); err != nil {
			slog.Warn("trigram index", "table", tbl, "err", err)
		}
	}
	return nil
}

// distanceExpr is the cosine-distance SQL expression against query param $1,
// matching the HNSW index built for the given dimension.
func distanceExpr(dims int) string {
	if dims > hnswVectorLimit {
		return fmt.Sprintf("c.embedding::halfvec(%d) <=> $1::halfvec(%d)", dims, dims)
	}
	return "c.embedding <=> $1"
}

func (s *PgStore) UpsertProject(ctx context.Context, name, path, model string, dims int) (int, error) {
	var id int
	// name is no longer UNIQUE (F14), so upsert on identity instead — for this
	// legacy by-name API the identity is the name, keeping it idempotent per name.
	err := s.pool.QueryRow(ctx, `
		INSERT INTO projects (tenant_id, workspace_id, name, path, model, status, identity, dims)
		VALUES ($1, COALESCE(NULLIF($2, 0), (SELECT id FROM workspaces WHERE tenant_id = $1 AND slug = 'default')), $3, $4, $5, 'indexing', $3, $6)
		ON CONFLICT (workspace_id, identity) DO UPDATE
		SET path = EXCLUDED.path, model = EXCLUDED.model, status = 'indexing', dims = EXCLUDED.dims
		RETURNING id
	`, tenant.ID(ctx), activeWorkspaceID(ctx), name, path, model, dims).Scan(&id)
	return id, err
}

const projectColumns = `id, tenant_id, workspace_id, name, path, model, status, source_type, COALESCE(git_url, ''), COALESCE(branch, ''), COALESCE(identity, ''), COALESCE(dims, 0), COALESCE(license_spdx_id, ''), COALESCE(privacy_mode, 'hybrid')`

func scanProject(row pgx.Row) (*Project, error) {
	var p Project
	if err := row.Scan(&p.ID, &p.TenantID, &p.WorkspaceID, &p.Name, &p.Path, &p.Model, &p.Status, &p.SourceType, &p.GitURL, &p.Branch, &p.Identity, &p.Dims, &p.LicenseSPDXID, &p.PrivacyMode); err != nil {
		return nil, err
	}
	return &p, nil
}

// EnsureProjectIdentity upserts a project keyed by its stable identity, so any
// worktree or clone of the same repo maps to one project row. It returns the
// project id and sets status to "indexing".
func (s *PgStore) EnsureProjectIdentity(ctx context.Context, identity, name, path, model, sourceType string, dims int) (int, error) {
	var id int
	err := s.pool.QueryRow(ctx, `
		INSERT INTO projects (tenant_id, workspace_id, name, path, model, status, source_type, identity, dims)
		VALUES ($1, COALESCE(NULLIF($2, 0), (SELECT id FROM workspaces WHERE tenant_id = $1 AND slug = 'default')), $3, $4, $5, 'indexing', $6, $7, $8)
		ON CONFLICT (workspace_id, identity) DO UPDATE
		  SET path = EXCLUDED.path, model = EXCLUDED.model, status = 'indexing', dims = EXCLUDED.dims
		RETURNING id
	`, tenant.ID(ctx), activeWorkspaceID(ctx), name, path, model, sourceType, identity, dims).Scan(&id)
	return id, err
}

// SetWorktreeFiles replaces a worktree's manifest — the (path -> hash) set it
// currently has checked out — in one transaction.
func (s *PgStore) SetWorktreeFiles(ctx context.Context, projectID int, worktree string, files map[string]string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit

	if _, err := tx.Exec(ctx, `DELETE FROM worktree_files WHERE project_id = $1 AND worktree = $2`, projectID, worktree); err != nil {
		return err
	}
	if len(files) == 0 {
		return tx.Commit(ctx)
	}

	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	rows := make([][]any, len(paths))
	for i, p := range paths {
		rows[i] = []any{projectID, worktree, p, files[p]}
	}
	if _, err := tx.CopyFrom(ctx,
		pgx.Identifier{"worktree_files"},
		[]string{"project_id", "worktree", "path", "hash"},
		pgx.CopyFromRows(rows),
	); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RemoveWorktreeFile removes a single path from one worktree's manifest. The
// file version itself is reclaimed separately by PruneUnreferencedFiles once no
// worktree references it.
func (s *PgStore) RemoveWorktreeFile(ctx context.Context, projectID int, worktree, path string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM worktree_files
		WHERE project_id = $1 AND worktree = $2 AND path = $3`, projectID, worktree, path)
	return err
}

// WorktreeFiles returns one worktree's current manifest (path -> hash).
func (s *PgStore) WorktreeFiles(ctx context.Context, projectID int, worktree string) (map[string]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT path, hash FROM worktree_files
		WHERE project_id = $1 AND worktree = $2`, projectID, worktree)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var path, hash string
		if err := rows.Scan(&path, &hash); err != nil {
			return nil, err
		}
		out[path] = hash
	}
	return out, rows.Err()
}

// AddWorktreeFile records (or replaces) one path's hash in a worktree's
// manifest without touching its other entries.
func (s *PgStore) AddWorktreeFile(ctx context.Context, projectID int, worktree, path, hash string) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO worktree_files (project_id, worktree, path, hash)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (project_id, worktree, path) DO UPDATE SET hash = EXCLUDED.hash`,
		projectID, worktree, path, hash)
	return err
}

// PruneUnreferencedFiles deletes files (and, via ON DELETE CASCADE, their chunks)
// that no worktree of the project still references — bounding index growth to the
// union of all worktrees' current checkouts. Returns how many files were removed.
func (s *PgStore) PruneUnreferencedFiles(ctx context.Context, projectID int) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		DELETE FROM files f
		WHERE f.project_id = $1
		  AND f.path NOT LIKE 'git:%'
		  AND NOT EXISTS (
		    SELECT 1 FROM worktree_files w
		    WHERE w.project_id = f.project_id AND w.path = f.path AND w.hash = f.hash
		  )
	`, projectID)
	if err != nil {
		return 0, err
	}
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM file_dependencies d
		WHERE d.project_id = $1
		  AND NOT EXISTS (
		    SELECT 1 FROM files f
		    WHERE f.project_id = d.project_id AND f.path = d.source_file
		  )
	`, projectID); err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// PruneFileVersions removes older content-addressed versions of one canonical
// push path after the new version has been fully indexed.
func (s *PgStore) PruneFileVersions(ctx context.Context, projectID int, path, keepHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM files
		WHERE project_id = $1 AND path = $2 AND hash <> $3`, projectID, path, keepHash)
	return err
}

// GetProject resolves a project by name within the active tenant/workspace:
// an exact identity match wins (API projects use the name as identity);
// otherwise the name must be unique, and a name shared by several projects
// returns ErrProjectAmbiguous instead of an arbitrary match.
func (s *PgStore) GetProject(ctx context.Context, name string) (*Project, error) {
	id, err := s.projectIDByName(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.GetProjectByID(ctx, id)
}

// projectIDByName implements the by-name resolution shared by GetProject and
// DeleteProject (see GetProject).
func (s *PgStore) projectIDByName(ctx context.Context, name string) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, identity = $3 FROM projects
		WHERE tenant_id = $1 AND ($2 = 0 OR workspace_id = $2) AND (identity = $3 OR name = $3)`,
		tenant.ID(ctx), activeWorkspaceID(ctx), name)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var exact, byName []int
	for rows.Next() {
		var id int
		var isIdentity bool
		if err := rows.Scan(&id, &isIdentity); err != nil {
			return 0, err
		}
		if isIdentity {
			exact = append(exact, id)
		} else {
			byName = append(byName, id)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return pickProjectID(exact, byName)
}

// pickProjectID applies the by-name precedence: a single identity match, else
// a single name match; several candidates at the deciding level are ambiguous.
func pickProjectID(exact, byName []int) (int, error) {
	candidates := exact
	if len(candidates) == 0 {
		candidates = byName
	}
	switch len(candidates) {
	case 0:
		return 0, ErrNotFound
	case 1:
		return candidates[0], nil
	default:
		return 0, ErrProjectAmbiguous
	}
}

// GetProjectByIdentity looks a project up by its stable identity (git identity
// or "path:<abs>"), which is unique — unlike the name, which is just a basename
// and can collide across folders.
func (s *PgStore) GetProjectByIdentity(ctx context.Context, identity string) (*Project, error) {
	p, err := scanProject(s.pool.QueryRow(ctx, `SELECT `+projectColumns+` FROM projects WHERE tenant_id = $1 AND ($2 = 0 OR workspace_id = $2) AND identity = $3`, tenant.ID(ctx), activeWorkspaceID(ctx), identity))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// CreateProject registers a project with its content source. Returns
// ErrProjectExists if the name is taken.
func (s *PgStore) CreateProject(ctx context.Context, name, model, sourceType, gitURL, branch string, dims int) (*Project, error) {
	// Cheap existence pre-check: a duplicate registration is expected
	// user-facing behavior (409), so don't pay a unique-violation round trip
	// that also logs a scary ERROR in the Postgres server log. The 23505
	// mapping below stays as the backstop for the residual race.
	var existing int
	err := s.pool.QueryRow(ctx, `SELECT id FROM projects WHERE tenant_id = $1 AND ($2 = 0 OR workspace_id = $2) AND identity = $3`,
		tenant.ID(ctx), activeWorkspaceID(ctx), name).Scan(&existing)
	if err == nil {
		return nil, ErrProjectExists
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	var id int
	// identity = name: server-registered projects are keyed by their (user-chosen,
	// unique) name via the identity unique index — the UNIQUE(name) constraint is
	// gone (F14, so index-path projects can share a basename), so name uniqueness
	// for API projects is preserved through identity instead.
	err = s.pool.QueryRow(ctx, `
		INSERT INTO projects (tenant_id, workspace_id, name, path, model, status, source_type, git_url, branch, identity, dims)
		VALUES ($1, COALESCE(NULLIF($2, 0), (SELECT id FROM workspaces WHERE tenant_id = $1 AND slug = 'default')), $3, '', $4, 'registered', $5, NULLIF($6, ''), NULLIF($7, ''), $3, $8)
		RETURNING id
	`, tenant.ID(ctx), activeWorkspaceID(ctx), name, model, sourceType, gitURL, branch, dims).Scan(&id)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation (identity)
			return nil, ErrProjectExists
		}
		return nil, err
	}
	return &Project{ID: id, TenantID: tenant.ID(ctx), WorkspaceID: activeWorkspaceID(ctx), Name: name, Model: model, Status: "registered", SourceType: sourceType, GitURL: gitURL, Branch: branch, Identity: name, Dims: dims, PrivacyMode: "hybrid"}, nil
}

// SetProjectPrivacy persists the embedding/data-routing policy for one
// tenant/workspace-scoped project.
func (s *PgStore) SetProjectPrivacy(ctx context.Context, projectID int, mode string) error {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode != "cloud" && mode != "hybrid" && mode != "edge" {
		return fmt.Errorf("invalid privacy mode %q", mode)
	}
	tag, err := s.pool.Exec(ctx, `UPDATE projects SET privacy_mode = $1 WHERE tenant_id = $2 AND ($3 = 0 OR workspace_id = $3) AND id = $4`, mode, tenant.ID(ctx), activeWorkspaceID(ctx), projectID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PgStore) ListProjects(ctx context.Context, limit, offset int) ([]Project, error) {
	var limitArg any
	if limit > 0 {
		limitArg = limit
	} // nil → LIMIT NULL (no limit)
	rows, err := s.pool.Query(ctx, `SELECT `+projectColumns+` FROM projects WHERE tenant_id = $1 AND ($2 = 0 OR workspace_id = $2) ORDER BY name LIMIT $3 OFFSET $4`, tenant.ID(ctx), activeWorkspaceID(ctx), limitArg, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var projects []Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, *p)
	}
	return projects, rows.Err()
}

// DeleteProject removes one project resolved like GetProject (files and
// chunks cascade). Returns ErrNotFound when no such project exists and
// ErrProjectAmbiguous when the name matches several projects.
func (s *PgStore) DeleteProject(ctx context.Context, name string) error {
	id, err := s.projectIDByName(ctx, name)
	if err != nil {
		return err
	}
	ct, err := s.pool.Exec(ctx, `DELETE FROM projects WHERE tenant_id = $1 AND id = $2`, tenant.ID(ctx), id)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *PgStore) UpdateProjectStatus(ctx context.Context, id int, status string) error {
	_, err := s.pool.Exec(ctx, `UPDATE projects SET status = $1 WHERE tenant_id = $2 AND ($3 = 0 OR workspace_id = $3) AND id = $4`, status, tenant.ID(ctx), activeWorkspaceID(ctx), id)
	return err
}

func (s *PgStore) UpdateProjectPath(ctx context.Context, id int, path string) error {
	_, err := s.pool.Exec(ctx, `UPDATE projects SET path = $1 WHERE tenant_id = $2 AND ($3 = 0 OR workspace_id = $3) AND id = $4`, path, tenant.ID(ctx), activeWorkspaceID(ctx), id)
	return err
}

func (s *PgStore) UpsertFile(ctx context.Context, projectID int, path, hash string, size int) (int, error) {
	var id int
	// Content-addressed: (project, path, hash) is unique, so divergent versions of
	// the same path (across worktrees) coexist. Re-inserting an existing version
	// just refreshes its metadata.
	err := s.pool.QueryRow(ctx, `
		INSERT INTO files (project_id, path, hash, size_bytes)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (project_id, path, hash) DO UPDATE SET size_bytes = EXCLUDED.size_bytes, indexed_at = NOW()
		RETURNING id
	`, projectID, path, hash, size).Scan(&id)
	return id, err
}

// FileUpToDate reports whether the file at path is already indexed with the
// given content hash AND has at least one chunk in the chunks_<dims> table.
// When true, the indexer can skip re-embedding it (incremental indexing).
func (s *PgStore) FileUpToDate(ctx context.Context, projectID int, path, hash string, dims int) (bool, error) {
	table, err := chunksTable(dims)
	if err != nil {
		return false, err
	}

	var fileID int
	err = s.pool.QueryRow(ctx,
		`SELECT id FROM files WHERE project_id = $1 AND path = $2 AND hash = $3`,
		projectID, path, hash).Scan(&fileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // absent or hash changed → needs indexing
	}
	if err != nil {
		return false, err
	}

	var exists bool
	err = s.pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT EXISTS(SELECT 1 FROM %s WHERE file_id = $1)`, table), fileID).Scan(&exists)
	if err != nil {
		return false, nil // e.g. table not created yet → treat as needs indexing
	}
	return exists, nil
}

// CountProjectFiles returns the total number of indexed files for a project.
func (s *PgStore) CountProjectFiles(ctx context.Context, projectID int) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM files WHERE project_id = $1`, projectID).Scan(&n)
	return n, err
}

// CountProjectChunks returns how many chunks a project has in the dims table.
// dims must be resolved by the caller (project.Dims or probe).
func (s *PgStore) CountProjectChunks(ctx context.Context, projectID, dims int) (int, error) {
	if dims <= 0 {
		dims = s.resolveDims(ctx, projectID, dims)
	}
	table, err := chunksTable(dims)
	if err != nil {
		return 0, err
	}
	var n int
	q := fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE project_id = $1`, table)
	err = s.pool.QueryRow(ctx, q, projectID).Scan(&n)
	return n, err
}

// UpdateProjectCommit stores the last indexed commit SHA for a git project.
func (s *PgStore) UpdateProjectCommit(ctx context.Context, projectID int, commitSHA string) error {
	_, err := s.pool.Exec(ctx, `UPDATE projects SET last_indexed_commit = $1 WHERE tenant_id = $2 AND ($3 = 0 OR workspace_id = $3) AND id = $4`, commitSHA, tenant.ID(ctx), activeWorkspaceID(ctx), projectID)
	return err
}

// GetProjectCommit returns the last indexed commit SHA, or "" when none stored.
func (s *PgStore) GetProjectCommit(ctx context.Context, projectID int) (string, error) {
	var sha string
	err := s.pool.QueryRow(ctx, `SELECT COALESCE(last_indexed_commit, '') FROM projects WHERE tenant_id = $1 AND ($2 = 0 OR workspace_id = $2) AND id = $3`, tenant.ID(ctx), activeWorkspaceID(ctx), projectID).Scan(&sha)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return sha, err
}

// ListFileHashes returns path→hash for every indexed file of a project (used by
// the push files/diff endpoint to decide what changed).
func (s *PgStore) ListFileHashes(ctx context.Context, projectID int) (map[string]string, error) {
	infos, err := s.ListFileHashesWithTime(ctx, projectID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(infos))
	for path, info := range infos {
		out[path] = info.Hash
	}
	return out, nil
}

// ListFileHashesWithTime returns path→(hash, indexed_at) for every indexed file
// of a project (used by search to flag stale previews).
func (s *PgStore) ListFileHashesWithTime(ctx context.Context, projectID int) (map[string]FileHashInfo, error) {
	rows, err := s.pool.Query(ctx, `SELECT path, hash, indexed_at FROM files WHERE project_id = $1 ORDER BY path, indexed_at DESC, id DESC`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]FileHashInfo)
	for rows.Next() {
		var path, hash string
		var indexedAt time.Time
		if err := rows.Scan(&path, &hash, &indexedAt); err != nil {
			return nil, err
		}
		if _, exists := out[path]; !exists {
			out[path] = FileHashInfo{Hash: hash, IndexedAt: indexedAt}
		}
	}
	return out, rows.Err()
}

// DeleteFileByPath removes a file and its chunks (FK cascade) by path.
func (s *PgStore) DeleteFileByPath(ctx context.Context, projectID int, path string) error {
	if _, err := s.pool.Exec(ctx, `
		DELETE FROM file_dependencies
		WHERE project_id = $1 AND (source_file = $2 OR target_file = $2)
	`, projectID, path); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `DELETE FROM files WHERE project_id = $1 AND path = $2`, projectID, path)
	return err
}

// DeleteFileByID removes exactly one file row (by primary key); its chunks are
// removed via FK cascade. Other hash versions of the same path are untouched.
func (s *PgStore) DeleteFileByID(ctx context.Context, projectID, fileID int) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM files WHERE project_id = $1 AND id = $2`, projectID, fileID)
	return err
}

func (s *PgStore) DeleteChunksForFile(ctx context.Context, projectID, fileID, dims int) error {
	table, err := chunksTable(dims)
	if err != nil {
		return err
	}
	_, err = s.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE project_id = $1 AND file_id = $2`, table), projectID, fileID)
	return err
}

func (s *PgStore) InsertChunks(ctx context.Context, projectID, fileID int, chunks []chunker.Chunk, embeddings [][]float32, dims int) error {
	if len(chunks) != len(embeddings) {
		return fmt.Errorf("chunks and embeddings length mismatch: %d vs %d", len(chunks), len(embeddings))
	}
	table, err := chunksTable(dims)
	if err != nil {
		return err
	}

	batch := &pgx.Batch{}
	for i, chunk := range chunks {
		vec := pgvector.NewVector(embeddings[i])
		conf, sym := chunkConfidenceSymbol(chunk)
		batch.Queue(fmt.Sprintf(`
			INSERT INTO %s (project_id, file_id, chunk_index, content, embedding, start_line, end_line, confidence, symbol)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (project_id, file_id, chunk_index) DO UPDATE
			SET content = EXCLUDED.content, embedding = EXCLUDED.embedding,
			    start_line = EXCLUDED.start_line, end_line = EXCLUDED.end_line,
			    confidence = EXCLUDED.confidence, symbol = EXCLUDED.symbol
		`, table), projectID, fileID, i, chunk.Content, vec, chunk.StartLine, chunk.EndLine, conf, sym)
	}

	br := s.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	for range chunks {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return br.Close()
}

// InsertChunksTextOnly stores chunk content with a NULL embedding. Used for
// sensitive files under a cloud-only model: the text stays searchable via the
// keyword (ILIKE) fallback but is never sent to a cloud embedding provider.
func (s *PgStore) InsertChunksTextOnly(ctx context.Context, projectID, fileID int, chunks []chunker.Chunk, dims int) error {
	table, err := chunksTable(dims)
	if err != nil {
		return err
	}

	batch := &pgx.Batch{}
	for i, chunk := range chunks {
		conf, sym := chunkConfidenceSymbol(chunk)
		batch.Queue(fmt.Sprintf(`
			INSERT INTO %s (project_id, file_id, chunk_index, content, embedding, start_line, end_line, confidence, symbol)
			VALUES ($1, $2, $3, $4, NULL, $5, $6, $7, $8)
			ON CONFLICT (project_id, file_id, chunk_index) DO UPDATE
			SET content = EXCLUDED.content, embedding = NULL,
			    start_line = EXCLUDED.start_line, end_line = EXCLUDED.end_line,
			    confidence = EXCLUDED.confidence, symbol = EXCLUDED.symbol
		`, table), projectID, fileID, i, chunk.Content, chunk.StartLine, chunk.EndLine, conf, sym)
	}

	br := s.pool.SendBatch(ctx, batch)
	defer func() { _ = br.Close() }()

	for range chunks {
		if _, err := br.Exec(); err != nil {
			return err
		}
	}
	return br.Close()
}

// chunkConfidenceSymbol normalizes a chunk's confidence/symbol for storage:
// empty confidence becomes "AMBIGUOUS" (the default), empty symbol becomes NULL.
func chunkConfidenceSymbol(chunk chunker.Chunk) (string, any) {
	conf := chunk.Confidence
	if conf == "" {
		conf = "AMBIGUOUS"
	}
	var sym any
	if chunk.Symbol != "" {
		sym = chunk.Symbol
	}
	return conf, sym
}

func (s *PgStore) SearchSimilar(ctx context.Context, projectID int, embedding []float32, dims, topK int) ([]SearchResult, error) {
	return s.searchSimilar(ctx, projectID, embedding, dims, topK, "")
}

// SearchSimilarWorktree is SearchSimilar restricted to the file versions a given
// worktree currently has checked out (via the worktree_files manifest), so each
// worktree sees its own content when the same path diverges across worktrees.
func (s *PgStore) SearchSimilarWorktree(ctx context.Context, projectID int, embedding []float32, dims, topK int, worktree string) ([]SearchResult, error) {
	return s.searchSimilar(ctx, projectID, embedding, dims, topK, worktree)
}

func (s *PgStore) searchSimilar(ctx context.Context, projectID int, embedding []float32, dims, topK int, worktree string) ([]SearchResult, error) {
	table, err := chunksTable(dims)
	if err != nil {
		return nil, err
	}
	// embedding IS NOT NULL excludes text-only rows (sensitive files stored
	// without an embedding); those surface via keyword search instead.
	dist := distanceExpr(dims)
	join := "JOIN files f ON f.id = c.file_id"
	args := []any{pgvector.NewVector(embedding), projectID, topK} // $1 vec, $2 project, $3 topK
	if worktree != "" {
		join += " JOIN worktree_files w ON w.project_id = c.project_id AND w.path = f.path AND w.hash = f.hash AND w.worktree = $4"
		args = append(args, worktree)
	}
	query := fmt.Sprintf(`
		SELECT f.path, c.content, c.start_line, c.end_line, 1 - (%s) AS score, c.confidence, c.symbol, f.hash, f.indexed_at
		FROM %s c
		%s
		WHERE c.project_id = $2 AND c.embedding IS NOT NULL
		ORDER BY %s
		LIMIT $3
	`, dist, table, join, dist)

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanSearchRows(rows)
}

// scanSearchRows reads (path, content, start_line, end_line, score, confidence,
// symbol, file hash, indexed_at) rows, tolerating NULL line/confidence/symbol/
// indexed_at columns (rows indexed before the columns existed).
func scanSearchRows(rows pgx.Rows) ([]SearchResult, error) {
	var results []SearchResult
	for rows.Next() {
		var (
			r          SearchResult
			startLine  *int
			endLine    *int
			confidence *string
			symbol     *string
			indexedAt  *time.Time
		)
		if err := rows.Scan(&r.FilePath, &r.Content, &startLine, &endLine, &r.Score, &confidence, &symbol, &r.FileHash, &indexedAt); err != nil {
			return nil, err
		}
		if indexedAt != nil {
			r.IndexedAt = *indexedAt
		}
		if startLine != nil {
			r.StartLine = *startLine
		}
		if endLine != nil {
			r.EndLine = *endLine
		}
		if confidence != nil {
			r.Confidence = *confidence
		}
		if r.Confidence == "" {
			r.Confidence = "AMBIGUOUS"
		}
		if symbol != nil {
			r.Symbol = *symbol
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

// CreateToken stores a new API token (by hash) and returns its id.
func (s *PgStore) CreateToken(ctx context.Context, name, tokenHash string, scopes []string) (int, error) {
	if scopes == nil {
		scopes = []string{}
	}
	var id int
	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_tokens (tenant_id, name, token_hash, scopes) VALUES ($1, $2, $3, $4) RETURNING id
	`, tenant.ID(ctx), name, tokenHash, scopes).Scan(&id)
	return id, err
}

// TokenByHash returns the non-revoked token with the given hash and records its
// use. Returns (nil, nil) when no active token matches.
func (s *PgStore) TokenByHash(ctx context.Context, tokenHash string) (*Token, error) {
	var t Token
	err := s.pool.QueryRow(ctx, `
		UPDATE api_tokens SET last_used_at = NOW()
		WHERE token_hash = $1 AND revoked_at IS NULL
		  AND (user_id IS NULL OR NOT EXISTS (
			SELECT 1 FROM users u WHERE u.id = api_tokens.user_id AND u.disabled_at IS NOT NULL
		  ))
		RETURNING id, tenant_id, COALESCE(user_id, 0), name, scopes, kind, created_at, last_used_at, expires_at
	`, tokenHash).Scan(&t.ID, &t.TenantID, &t.UserID, &t.Name, &t.Scopes, &t.Kind, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// RevokeToken marks a token revoked (idempotent).
func (s *PgStore) RevokeToken(ctx context.Context, id int) error {
	_, err := s.pool.Exec(ctx, `UPDATE api_tokens SET revoked_at = NOW() WHERE tenant_id = $1 AND id = $2 AND revoked_at IS NULL`, tenant.ID(ctx), id)
	return err
}

// RevokeUserToken revokes a token only if it belongs to userID (authorization is
// enforced in the query). Returns ErrNotFound when no matching active token exists.
func (s *PgStore) RevokeUserToken(ctx context.Context, userID, id int) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE api_tokens SET revoked_at = NOW() WHERE tenant_id = $1 AND id = $2 AND user_id = $3 AND revoked_at IS NULL`, tenant.ID(ctx), id, userID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// CreateJWTToken records an issued control token by its jti (kept in token_hash
// so the normal revocation/lookup path applies). expiresAt is nil for a
// non-expiring token.
func (s *PgStore) CreateJWTToken(ctx context.Context, userID int, name, jti string, scopes []string, expiresAt *time.Time) (int, error) {
	if scopes == nil {
		scopes = []string{}
	}
	var id int
	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_tokens (tenant_id, name, token_hash, scopes, user_id, kind, expires_at)
		VALUES ($1, $2, $3, $4, $5, 'jwt', $6) RETURNING id
	`, tenant.ID(ctx), name, jti, scopes, userID, expiresAt).Scan(&id)
	return id, err
}

// ListUserTokens returns a user's active (non-revoked) tokens of the given kind
// ("opaque" or "jwt"), newest first.
func (s *PgStore) ListUserTokens(ctx context.Context, userID int, kind string) ([]Token, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id, name, scopes, kind, created_at, last_used_at, expires_at FROM api_tokens
		WHERE tenant_id = $1 AND user_id = $2 AND kind = $3 AND revoked_at IS NULL ORDER BY created_at DESC
	`, tenant.ID(ctx), userID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tokens []Token
	for rows.Next() {
		var t Token
		if err := rows.Scan(&t.ID, &t.Name, &t.Scopes, &t.Kind, &t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt); err != nil {
			return nil, err
		}
		tokens = append(tokens, t)
	}
	return tokens, rows.Err()
}

// CountTokens returns how many non-revoked tokens exist (used for bootstrap).
func (s *PgStore) CountTokens(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM api_tokens WHERE tenant_id = $1 AND revoked_at IS NULL`, tenant.ID(ctx)).Scan(&n)
	return n, err
}

// CreateUserToken stores an API token owned by a user.
func (s *PgStore) CreateUserToken(ctx context.Context, userID int, name, tokenHash string, scopes []string) (int, error) {
	if scopes == nil {
		scopes = []string{}
	}
	var id int
	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_tokens (tenant_id, name, token_hash, scopes, user_id) VALUES ($1, $2, $3, $4, $5) RETURNING id
	`, tenant.ID(ctx), name, tokenHash, scopes, userID).Scan(&id)
	return id, err
}

// CreateUser inserts a user, returning ErrUserExists on a duplicate username.
func (s *PgStore) CreateUser(ctx context.Context, username, passwordHash, role string) (*User, error) {
	var u User
	err := s.pool.QueryRow(ctx, `
		INSERT INTO users (username, password_hash, role) VALUES ($1, $2, $3)
		RETURNING id, username, password_hash, role, (disabled_at IS NOT NULL)
	`, username, passwordHash, role).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.Disabled)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" { // unique_violation
		return nil, ErrUserExists
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

func (s *PgStore) scanUser(row pgx.Row) (*User, error) {
	var u User
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.Disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetUserByUsername returns a user by username (including disabled ones; callers
// decide whether disabled matters).
func (s *PgStore) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx, `
		SELECT id, username, password_hash, role, (disabled_at IS NOT NULL) FROM users WHERE username = $1
	`, username))
}

// GetUserByID returns a user by id.
func (s *PgStore) GetUserByID(ctx context.Context, id int) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx, `
		SELECT id, username, password_hash, role, (disabled_at IS NOT NULL) FROM users WHERE id = $1
	`, id))
}

// ListUsers returns all users ordered by username.
func (s *PgStore) ListUsers(ctx context.Context, limit, offset int) ([]User, error) {
	var limitArg any
	if limit > 0 {
		limitArg = limit
	} // nil → LIMIT NULL (no limit)
	rows, err := s.pool.Query(ctx, `
		SELECT id, username, password_hash, role, (disabled_at IS NOT NULL) FROM users ORDER BY username LIMIT $1 OFFSET $2
	`, limitArg, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.Disabled); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// SetUserPassword updates a user's password hash.
func (s *PgStore) SetUserPassword(ctx context.Context, id int, passwordHash string) error {
	tag, err := s.pool.Exec(ctx, `UPDATE users SET password_hash = $2 WHERE id = $1`, id, passwordHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetUserDisabled disables or re-enables a user. Disabling also invalidates their
// active sessions.
func (s *PgStore) SetUserDisabled(ctx context.Context, id int, disabled bool) error {
	tag, err := s.pool.Exec(ctx,
		`UPDATE users SET disabled_at = CASE WHEN $1 THEN NOW() ELSE NULL END WHERE id = $2`,
		disabled, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if disabled {
		_, err = s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE user_id = $1`, id)
	}
	return err
}

// CountUsers returns the total number of users (used for admin bootstrap).
func (s *PgStore) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// CreateSession stores a web session by its token hash.
func (s *PgStore) CreateSession(ctx context.Context, tokenHash string, userID int, expiresAt time.Time) error {
	_, err := s.pool.Exec(ctx, `
		INSERT INTO web_sessions (token_hash, user_id, expires_at) VALUES ($1, $2, $3)
	`, tokenHash, userID, expiresAt.UTC())
	return err
}

// SessionUser returns the user for a live (non-expired, non-disabled) session,
// or ErrNotFound.
func (s *PgStore) SessionUser(ctx context.Context, tokenHash string) (*User, error) {
	return s.scanUser(s.pool.QueryRow(ctx, `
		SELECT u.id, u.username, u.password_hash, u.role, (u.disabled_at IS NOT NULL)
		FROM web_sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = $1 AND s.expires_at > $2 AND u.disabled_at IS NULL
	`, tokenHash, time.Now().UTC()))
}

// DeleteSession removes a session (logout); idempotent.
func (s *PgStore) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE token_hash = $1`, tokenHash)
	return err
}

// DeleteExpiredSessions purges expired sessions and returns how many were removed.
func (s *PgStore) DeleteExpiredSessions(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM web_sessions WHERE expires_at <= $1`, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// InsertFileDependencies replaces import/dependency edges for a source file.
func (s *PgStore) InsertFileDependencies(ctx context.Context, projectID int, sourceFile string, targets []string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		DELETE FROM file_dependencies WHERE project_id = $1 AND source_file = $2
	`, projectID, sourceFile); err != nil {
		return err
	}
	if len(targets) == 0 {
		return tx.Commit(ctx)
	}

	batch := &pgx.Batch{}
	for _, target := range targets {
		batch.Queue(`
			INSERT INTO file_dependencies (project_id, source_file, target_file)
			VALUES ($1, $2, $3)
		`, projectID, sourceFile, target)
	}
	br := tx.SendBatch(ctx, batch)
	for range targets {
		if _, err := br.Exec(); err != nil {
			_ = br.Close()
			return err
		}
	}
	if err := br.Close(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// FetchGraphNeighbors returns the full dependency graph for a project as
// source_file -> [target_file, ...] pairs. Returns an empty map if no
// edges exist.
func (s *PgStore) FetchGraphNeighbors(ctx context.Context, projectID int) (map[string][]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT source_file, target_file
		FROM file_dependencies
		WHERE project_id = $1
	`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string][]string)
	for rows.Next() {
		var src, tgt string
		if err := rows.Scan(&src, &tgt); err != nil {
			return nil, err
		}
		out[src] = append(out[src], tgt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// FetchGraphPathsBFS returns file paths discovered via recursive CTE BFS
// through the dependency graph, starting from seedPaths in both forward
// (imports) and backward (imported-by) directions, up to maxDepth.
func (s *PgStore) FetchGraphPathsBFS(ctx context.Context, projectID int, seedPaths []string, maxDepth int) (map[string]int, error) {
	if len(seedPaths) == 0 || maxDepth <= 0 {
		return nil, nil
	}

	// Postgres allows a recursive CTE to reference itself exactly ONCE, and only
	// in the recursive term (never in the non-recursive anchor). So both the
	// anchor and the recursion traverse edges in either direction with a single
	// self-reference each, using CASE to pick the far endpoint of each edge.
	query := `
		WITH RECURSIVE graph_bfs AS (
			-- Anchor: direct neighbours of the seeds, in either direction, depth 1.
			SELECT CASE WHEN fd.source_file = ANY($1) THEN fd.target_file
			            ELSE fd.source_file END AS file_path, 1 AS depth
			FROM file_dependencies fd
			WHERE (fd.source_file = ANY($1) OR fd.target_file = ANY($1))
			  AND fd.project_id = $2

			UNION

			-- Recursion: follow edges in either direction (single self-reference).
			SELECT CASE WHEN fd.source_file = g.file_path THEN fd.target_file
			            ELSE fd.source_file END AS file_path, g.depth + 1
			FROM file_dependencies fd
			JOIN graph_bfs g
			  ON fd.source_file = g.file_path OR fd.target_file = g.file_path
			WHERE fd.project_id = $2 AND g.depth < $3
		)
		SELECT file_path, MIN(depth) AS depth
		FROM graph_bfs
		WHERE file_path != ALL($1)
		GROUP BY file_path
	`

	rows, err := s.pool.Query(ctx, query, seedPaths, projectID, maxDepth)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[string]int)
	for rows.Next() {
		var path string
		var depth int
		if err := rows.Scan(&path, &depth); err != nil {
			return nil, err
		}
		result[path] = depth
	}
	return result, rows.Err()
}

// FetchChunksByPath returns chunks for a specific file path, ordered by
// chunk_index. Returns an empty slice if the file has no chunks.
func (s *PgStore) FetchChunksByPath(ctx context.Context, projectID int, filePath string, dims, limit int) ([]SearchResult, error) {
	table, err := chunksTable(dims)
	if err != nil {
		return nil, err
	}
	// Only the most recently indexed content-addressed version of the path:
	// older versions (other worktrees, pre-edit pushes) must not be blended in.
	query := fmt.Sprintf(`SELECT f.path, c.content, c.start_line, c.end_line, 0.5 AS score, c.confidence, c.symbol, f.hash, f.indexed_at
		FROM %s c JOIN files f ON f.id = c.file_id
		WHERE c.project_id = $1 AND f.id = (
			SELECT id FROM files WHERE project_id = $1 AND path = $2 ORDER BY indexed_at DESC, id DESC LIMIT 1)
		ORDER BY c.chunk_index LIMIT $3`, table)
	rows, err := s.pool.Query(ctx, query, projectID, filePath, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSearchRows(rows)
}

// FetchChunksByDirPrefix returns chunks for files whose path starts with the
// given directory prefix. Returns empty slice if no files match.
func (s *PgStore) FetchChunksByDirPrefix(ctx context.Context, projectID int, dirPrefix string, dims, limit int) ([]SearchResult, error) {
	table, err := chunksTable(dims)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`SELECT f.path, c.content, c.start_line, c.end_line, 0.5 AS score, c.confidence, c.symbol, f.hash, f.indexed_at FROM %s c JOIN files f ON f.id = c.file_id WHERE c.project_id = $1 AND f.path LIKE $2 || '%%' ORDER BY c.chunk_index LIMIT $3`, table)
	rows, err := s.pool.Query(ctx, query, projectID, dirPrefix, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSearchRows(rows)
}

// FetchChunksByPaths implements GraphChunkBatchStore: one query for every
// discovered file, with the per-file limit applied by a window function so a
// single hot file cannot crowd out the others.
func (s *PgStore) FetchChunksByPaths(ctx context.Context, projectID int, paths []string, dims, limitPerPath int) (map[string][]SearchResult, error) {
	if len(paths) == 0 || limitPerPath <= 0 {
		return nil, nil
	}
	table, err := chunksTable(dims)
	if err != nil {
		return nil, err
	}
	query := fmt.Sprintf(`
		SELECT path, content, start_line, end_line, score, confidence, symbol, hash, indexed_at FROM (
			SELECT f.path, c.content, c.start_line, c.end_line, 0.5 AS score,
			       c.confidence, c.symbol, f.hash, f.indexed_at,
			       ROW_NUMBER() OVER (PARTITION BY f.path ORDER BY c.chunk_index) AS rn
			FROM %s c
			JOIN (
				-- latest content-addressed version per path only
				SELECT DISTINCT ON (path) id, path, hash, indexed_at FROM files
				WHERE project_id = $1 AND path = ANY($2)
				ORDER BY path, indexed_at DESC, id DESC
			) f ON f.id = c.file_id
			WHERE c.project_id = $1
		) ranked
		WHERE rn <= $3
		ORDER BY path, start_line`, table)
	rows, err := s.pool.Query(ctx, query, projectID, paths, limitPerPath)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	flat, err := scanSearchRows(rows)
	if err != nil {
		return nil, err
	}
	return groupChunksByPath(flat), nil
}

// groupChunksByPath buckets a flat chunk list by file path.
func groupChunksByPath(flat []SearchResult) map[string][]SearchResult {
	out := make(map[string][]SearchResult)
	for _, chunk := range flat {
		out[chunk.FilePath] = append(out[chunk.FilePath], chunk)
	}
	return out
}

// DropAll deletes every project of the calling tenant (tenant.ID(ctx)); their
// files, chunks, jobs, worktree manifests, credentials and dependency/runtime
// rows go with them through ON DELETE CASCADE. Other tenants are untouched.
// Only when no project is left in any tenant are the per-dimension chunks_*
// and embedding_cache_* tables dropped, restoring a clean slate.
func (s *PgStore) DropAll(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op after a successful Commit

	// Block concurrent project inserts so the "no project left" check below
	// cannot race with another tenant registering one.
	if _, err := tx.Exec(ctx, `LOCK TABLE projects IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM projects WHERE tenant_id = $1`, tenant.ID(ctx)); err != nil {
		return err
	}
	var remaining bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM projects)`).Scan(&remaining); err != nil {
		return err
	}
	if !remaining {
		if _, err := tx.Exec(ctx, dropDimensionTablesSQL); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

// dropDimensionTablesSQL drops this schema's per-dimension chunk and
// embedding-cache tables.
const dropDimensionTablesSQL = `
	DO $$
	DECLARE
		tbl text;
	BEGIN
		FOR tbl IN SELECT tablename FROM pg_tables
			WHERE schemaname = current_schema()
			  AND (tablename ~ '^chunks_[0-9]+$' OR tablename ~ '^embedding_cache_[0-9]+$')
		LOOP
			EXECUTE 'DROP TABLE IF EXISTS ' || quote_ident(tbl) || ' CASCADE';
		END LOOP;
	END $$;`

func (s *PgStore) SearchSimilarKeywords(ctx context.Context, projectID int, queryText string, dims, topK int) ([]SearchResult, error) {
	return s.searchKeywords(ctx, projectID, queryText, dims, topK, "")
}

// SearchSimilarKeywordsWorktree is the keyword search restricted to a worktree's
// checked-out file versions (see SearchSimilarWorktree).
func (s *PgStore) SearchSimilarKeywordsWorktree(ctx context.Context, projectID int, queryText string, dims, topK int, worktree string) ([]SearchResult, error) {
	return s.searchKeywords(ctx, projectID, queryText, dims, topK, worktree)
}

// resolveDims determines the embedding dimension for a project's chunks table,
// falling back to probing when the passed dims is non-positive.
func (s *PgStore) resolveDims(ctx context.Context, projectID, dims int) int {
	if dims <= 0 {
		if p, err := s.GetProjectByID(ctx, projectID); err == nil && p.Dims > 0 {
			return p.Dims
		}
	}
	if dims <= 0 {
		if d := s.probeDimsForProject(ctx, projectID); d > 0 {
			return d
		}
	}
	if dims <= 0 {
		return 1024
	}
	return dims
}

func (s *PgStore) searchKeywords(ctx context.Context, projectID int, queryText string, dims, topK int, worktree string) ([]SearchResult, error) {
	dims = s.resolveDims(ctx, projectID, dims)

	table, err := chunksTable(dims)
	if err != nil {
		return nil, err
	}

	words := keyword.FilterSearchWords(queryText)
	if len(words) == 0 {
		return nil, nil
	}

	clauses := make([]string, 0, len(words))
	args := []any{projectID}
	for i, w := range words {
		clauses = append(clauses, fmt.Sprintf("c.content ILIKE $%d", i+2))
		args = append(args, "%"+w+"%")
	}
	// Rank matches with PostgreSQL's lexical statistics instead of returning a
	// constant placeholder. The ILIKE predicates remain the compatibility
	// filter (including substring and identifier matches). The explicit coverage
	// term keeps substring-only identifiers rankable even when the text search
	// parser does not tokenise them, while ts_rank_cd breaks ties by term
	// frequency and proximity.
	rankIdx := len(args) + 1
	rankQuery := strings.Join(words, " ")
	args = append(args, rankQuery)
	coverage := make([]string, len(words))
	for i := range words {
		coverage[i] = fmt.Sprintf("CASE WHEN c.content ILIKE $%d THEN 1 ELSE 0 END", i+2)
	}
	scoreExpr := fmt.Sprintf("(%s) + ts_rank_cd(to_tsvector('simple', c.content), plainto_tsquery('simple', $%d))", strings.Join(coverage, " + "), rankIdx)

	join := "JOIN files f ON f.id = c.file_id"
	topKIdx := len(args) + 1
	args = append(args, topK)
	if worktree != "" {
		args = append(args, worktree)
		join += fmt.Sprintf(" JOIN worktree_files w ON w.project_id = c.project_id AND w.path = f.path AND w.hash = f.hash AND w.worktree = $%d", len(args))
	}

	sql := fmt.Sprintf(`
		SELECT f.path, c.content, c.start_line, c.end_line,
		       %s AS score,
		       c.confidence, c.symbol, f.hash, f.indexed_at
		FROM %s c
		%s
		WHERE c.project_id = $1 AND (%s)
		ORDER BY score DESC, c.id ASC
		LIMIT $%d
	`, scoreExpr, table, join, strings.Join(clauses, " OR "), topKIdx)

	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	return scanSearchRows(rows)
}

// probeDimsForProject scans existing chunks_<dims> tables for one holding rows
// of the given project, returning its dimension (0 if none found).
func (s *PgStore) probeDimsForProject(ctx context.Context, projectID int) int {
	rows, err := s.pool.Query(ctx, "SELECT tablename FROM pg_tables WHERE tablename LIKE 'chunks_%'")
	if err != nil {
		return 0
	}
	defer rows.Close()

	var tables []string
	for rows.Next() {
		var tbl string
		if err := rows.Scan(&tbl); err == nil {
			tables = append(tables, tbl)
		}
	}

	if len(tables) == 0 {
		return 0
	}

	var parts []string
	for _, tbl := range tables {
		sanitized := pgx.Identifier{tbl}.Sanitize()
		parts = append(parts, fmt.Sprintf("SELECT '%s'::text AS tbl FROM %s WHERE project_id = $1", tbl, sanitized))
	}
	q := strings.Join(parts, " UNION ALL ") + " LIMIT 1"

	var found string
	if err := s.pool.QueryRow(ctx, q, projectID).Scan(&found); err != nil {
		return 0
	}
	var d int
	if _, err := fmt.Sscanf(found, "chunks_%d", &d); err == nil && d > 0 {
		return d
	}
	return 0
}
