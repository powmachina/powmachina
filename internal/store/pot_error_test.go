package store

import (
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"

	"powmachina/internal/chain"
)

// A pot that cannot be read is an error of the disk. Validation has to see it as one, not as a pot
// of zero under a root no block commits to — that would mark a valid block invalid for good.
func TestAnUnreadablePotIsAnError(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if pot, root, err := s.PotState(); err != nil || pot != 0 || root != chain.CreditsRoot(0, nil) {
		t.Fatalf("an empty state: %d %x %v", pot, root[:4], err)
	}
	if err := s.db.Set(keyPot, []byte{1, 2, 3}, pebble.NoSync); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.PotState(); err == nil {
		t.Fatal("a corrupted pot was read as a value")
	}
	if _, err := chain.CreditStep(5, &chain.ShareCommit{}, &chain.Settlement{}, 0, s); err == nil {
		t.Fatal("a block was settled over a pot that cannot be read")
	}
}
