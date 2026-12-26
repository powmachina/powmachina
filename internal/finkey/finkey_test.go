package finkey

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powmachina/internal/chain"
)

func load(t *testing.T, dir string) *Signer {
	t.Helper()
	s, _, err := Load(filepath.Join(dir, "finality.key"), filepath.Join(dir, "finality.signed"), [32]byte{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func sign(s *Signer, h uint64, id [32]byte) (chain.Attestation, bool) {
	a, err := s.Sign(h, id)
	return a, err == nil
}

// A signer never signs two blocks at one height, nor anything below what it signed —
// not even after a restart, which is why the record is on disk before the signature exists.
func TestTheSignerNeverSignsTwice(t *testing.T) {
	dir := t.TempDir()
	s := load(t, dir)
	a, ok := sign(s, 100, [32]byte{1})
	if !ok {
		t.Fatal("the first signature")
	}
	if _, ok := sign(s, 100, [32]byte{2}); ok {
		t.Fatal("a second block at the same height was signed")
	}
	if _, ok := sign(s, 99, [32]byte{3}); ok {
		t.Fatal("a height below the last one was signed")
	}
	again, ok := sign(s, 100, [32]byte{1})
	if !ok || string(again.Signature) != string(a.Signature) {
		t.Fatal("the same block again should give the same signature")
	}

	reopened := load(t, dir)
	if reopened.Pub != s.Pub {
		t.Fatal("the key changed across a restart")
	}
	if _, ok := sign(reopened, 100, [32]byte{2}); ok {
		t.Fatal("after a restart a second block at the same height was signed")
	}
	if _, ok := sign(reopened, 101, [32]byte{4}); !ok {
		t.Fatal("the next height was refused")
	}
	if fi, err := os.Stat(filepath.Join(dir, "finality.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("the key file: %v %v", fi.Mode(), err)
	}
}

// The record of the last signed block belongs to one chain. After a reset the heights start again
// from zero, and a record from the old chain must not stop the key from signing on the new one; on
// the same chain it still holds across a restart. A record that names no chain (an older version
// wrote it) is not taken either.
func TestTheRecordBelongsToItsChain(t *testing.T) {
	dir := t.TempDir()
	keyPath, recPath := filepath.Join(dir, "finality.key"), filepath.Join(dir, "finality.signed")
	oldChain, newChain := [32]byte{0xaa}, [32]byte{0xbb}
	open := func(g [32]byte) *Signer {
		t.Helper()
		s, _, err := Load(keyPath, recPath, g)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	old := open(oldChain)
	if _, ok := sign(old, 93_843, [32]byte{1}); !ok {
		t.Fatal("the first signature on the old chain")
	}
	if s := open(oldChain); s.RecordIgnored != "" {
		t.Fatalf("the record of the same chain was ignored: %s", s.RecordIgnored)
	} else if _, ok := sign(s, 2_881, [32]byte{2}); ok {
		t.Fatal("on the same chain a height below the record was signed after a restart")
	}

	reset := open(newChain)
	if reset.RecordIgnored == "" {
		t.Fatal("a record from another chain was taken without a word")
	}
	if reset.Pub != old.Pub {
		t.Fatal("the key changed")
	}
	if _, ok := sign(reset, 2_881, [32]byte{3}); !ok {
		t.Fatal("after a reset the key refused a height the old chain had passed")
	}
	// What it signed now is the record of the new chain, and it holds.
	if s := open(newChain); s.RecordIgnored != "" {
		t.Fatalf("the new chain's own record was ignored: %s", s.RecordIgnored)
	} else if _, ok := sign(s, 2_881, [32]byte{4}); ok {
		t.Fatal("a second block at the same height was signed on the new chain")
	}

	// A record from before the field existed: no chain in it.
	if err := os.WriteFile(recPath, []byte(`{"height":93843,"block":"`+strings.Repeat("01", 32)+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacy := open(newChain)
	if legacy.RecordIgnored == "" {
		t.Fatal("a record without a chain was taken")
	}
	if _, ok := sign(legacy, 2_882, [32]byte{5}); !ok {
		t.Fatal("a record without a chain still limited the key")
	}
}

// A rename is an entry in the directory, and the directory is written out on its own. Without that
// last step a power loss can bring the old file back — the record of a lower signed height. The
// directory is synced after the rename, and when that fails the write has failed.
func TestWriteFileSyncSyncsTheDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "finality.last")
	if err := os.WriteFile(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// The real thing, on a real directory.
	if err := WriteFileSync(path, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}

	real := syncDir
	defer func() { syncDir = real }()
	var synced []string
	syncDir = func(d string) error {
		// By now the new file has to be under its name: the sync is of the rename.
		got, err := os.ReadFile(path)
		if err != nil || string(got) != "second" {
			t.Errorf("the directory was synced before the rename: %q, %v", got, err)
		}
		synced = append(synced, d)
		return nil
	}
	if err := WriteFileSync(path, []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(synced) != 1 || synced[0] != dir {
		t.Fatalf("the directory %s was synced %d times: %v", dir, len(synced), synced)
	}

	failed := errors.New("the disk is gone")
	syncDir = func(string) error { return failed }
	if err := WriteFileSync(path, []byte("third"), 0o600); !errors.Is(err, failed) {
		t.Fatalf("a directory that cannot be written out answered %v", err)
	}
}
