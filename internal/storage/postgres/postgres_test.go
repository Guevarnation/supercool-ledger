//go:build integration

package postgres_test

import (
	"testing"

	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/storage/postgres"
	"github.com/guevarnation/supercool-ledger/internal/storage/storagetest"
)

// TestPostgresStore_Suite runs the shared storage conformance suite against
// a Postgres-backed Store. Every subtest gets a freshly-truncated schema
// with the system-account seed re-applied, so subtests are hermetic despite
// sharing one container.
func TestPostgresStore_Suite(t *testing.T) {
	pool, cleanup := newTestPool(t)
	defer cleanup()

	storagetest.RunSuite(t, func() ledger.Store {
		truncateAndSeed(t, pool)
		return postgres.New(pool)
	})
}
