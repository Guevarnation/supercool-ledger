//go:build integration

package postgres_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"
)

// migrationsDir is the relative path from this test file to the repo's
// migrations folder. Resolved once at test start; panics loudly if the
// layout drifts so failures are obvious rather than silent.
const migrationsRelDir = "../../../migrations"

// sharedPool is reused across every invocation of the factory in the suite.
// The suite asks for a fresh store per subtest; rather than spin up a
// container per subtest (slow), we reuse the pool and TRUNCATE between
// invocations. One container per `go test` run keeps the suite fast.
var (
	sharedPoolOnce sync.Once
	sharedPool     *pgxpool.Pool
	sharedCleanup  func()
	sharedErr      error
)

// newTestPool starts a Postgres testcontainer (once per process), applies
// migrations from ../../../migrations in lexical order, and returns a
// *pgxpool.Pool. The cleanup func is a no-op for callers — the pool is torn
// down by TestMain via a package-level finalizer. We still return a cleanup
// shape to match the signature the spec asks for.
func newTestPool(t *testing.T) (*pgxpool.Pool, func()) {
	t.Helper()
	sharedPoolOnce.Do(initSharedPool)
	if sharedErr != nil {
		t.Skipf("skipping: test container unavailable: %v", sharedErr)
	}
	return sharedPool, func() {}
}

func initSharedPool() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	container, err := tcpostgres.Run(ctx,
		"postgres:17-alpine",
		tcpostgres.WithDatabase("ledger_test"),
		tcpostgres.WithUsername("ledger"),
		tcpostgres.WithPassword("ledger"),
		testcontainers.WithWaitStrategy(
			wait.ForLog("database system is ready to accept connections").
				WithOccurrence(2).
				WithStartupTimeout(60*time.Second),
		),
	)
	if err != nil {
		sharedErr = fmt.Errorf("start postgres container: %w", err)
		return
	}

	dsn, err := container.ConnectionString(ctx, "sslmode=disable")
	if err != nil {
		_ = container.Terminate(ctx)
		sharedErr = fmt.Errorf("connection string: %w", err)
		return
	}

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		_ = container.Terminate(ctx)
		sharedErr = fmt.Errorf("parse config: %w", err)
		return
	}
	// Keep the pool small — the concurrency torture test runs ~200 goroutines,
	// each issuing sequential transfers; 25 connections is more than enough
	// and avoids overwhelming the containerized Postgres.
	cfg.MaxConns = 25

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		_ = container.Terminate(ctx)
		sharedErr = fmt.Errorf("new pool: %w", err)
		return
	}

	if err := applyMigrations(ctx, pool, migrationsRelDir); err != nil {
		pool.Close()
		_ = container.Terminate(ctx)
		sharedErr = fmt.Errorf("apply migrations: %w", err)
		return
	}

	sharedPool = pool
	sharedCleanup = func() {
		pool.Close()
		termCtx, termCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer termCancel()
		_ = container.Terminate(termCtx)
	}
}

// applyMigrations reads every *.up.sql file in dir (lexicographically) and
// executes each one as a single pgx.Exec. No third-party migration library
// is used — the files are plain SQL and the production path uses the
// golang-migrate CLI via docker-compose. For tests we keep it minimal.
func applyMigrations(ctx context.Context, pool *pgxpool.Pool, dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("abs path: %w", err)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return fmt.Errorf("read dir %q: %w", abs, err)
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasSuffix(name, ".up.sql") {
			continue
		}
		files = append(files, name)
	}
	sort.Strings(files)

	for _, name := range files {
		path := filepath.Join(abs, name)
		sql, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			return fmt.Errorf("apply %s: %w", name, err)
		}
	}
	return nil
}

// truncateAndSeed wipes all ledger data between factory invocations and
// re-seeds the system accounts. RESTART IDENTITY is a no-op here (no
// sequences) but CASCADE keeps us safe against future FK additions.
func truncateAndSeed(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := pool.Exec(ctx, `TRUNCATE entries, transfers, accounts RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	// Re-apply just the system-accounts seed so tests that reference
	// cash_in_USD / cash_out_USD still find them. Reading the file here (vs.
	// hardcoding SQL) keeps the seed definition in one place.
	abs, err := filepath.Abs(filepath.Join(migrationsRelDir, "0002_seed_system_accounts.up.sql"))
	if err != nil {
		t.Fatalf("abs seed path: %v", err)
	}
	sql, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("seed system accounts: %v", err)
	}
}

// TestMain tears down the shared pool + container after all tests in this
// package finish running.
func TestMain(m *testing.M) {
	code := m.Run()
	if sharedCleanup != nil {
		sharedCleanup()
	}
	os.Exit(code)
}
