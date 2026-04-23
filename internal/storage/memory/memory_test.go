package memory_test

import (
	"testing"

	"github.com/guevarnation/supercool-ledger/internal/ledger"
	"github.com/guevarnation/supercool-ledger/internal/storage/memory"
	"github.com/guevarnation/supercool-ledger/internal/storage/storagetest"
)

// TestMemoryStore_Suite runs the shared conformance suite against a fresh
// in-memory store on each subtest.
func TestMemoryStore_Suite(t *testing.T) {
	storagetest.RunSuite(t, func() ledger.Store { return memory.New() })
}
