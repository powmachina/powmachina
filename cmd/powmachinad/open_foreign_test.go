package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/store"
)

// A testnet reset changes the genesis. A node updated across one must not refuse its datadir: the
// old chain is moved aside, never deleted, and the node starts on the new genesis.
func TestOpenReplacesDatadirFromBeforeAReset(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "regtest")

	old := *chain.RegtestGenesis()
	old.Time++ // another root on the same network = the chain from before a reset
	n, _, err := OpenNodeWithDag(chain.RegTest, &old, mh.TestProfile, dir, store.Options{}, dagLight)
	if err != nil {
		t.Fatal(err)
	}
	n.Close()

	n, height, movedTo, err := openNodeReplacingForeign(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile,
		dir, store.Options{}, dagLight)
	if err != nil {
		t.Fatalf("the datadir from before the reset was refused: %v", err)
	}
	if height != 0 {
		t.Fatalf("the new chain starts at height %d, expected 0", height)
	}
	if !strings.HasPrefix(movedTo, dir+".replaced-") {
		t.Fatalf("the old datadir moved to %q", movedTo)
	}
	if _, err := os.Stat(filepath.Join(movedTo, "chain")); err != nil {
		t.Fatalf("the old chain is not kept: %v", err)
	}
	if got := n.chain.GenesisID(); got != chain.RegtestGenesis().ID() {
		t.Fatalf("the node runs on genesis %x", got[:6])
	}

	// A datadir already on the right genesis is opened as it is, nothing is moved.
	n.Close()
	n2, _, movedTo, err := openNodeReplacingForeign(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile,
		dir, store.Options{}, dagLight)
	if err != nil {
		t.Fatal(err)
	}
	n2.Close()
	if movedTo != "" {
		t.Fatalf("a datadir on the right genesis was moved to %q", movedTo)
	}
}

// Mainnet's genesis never changes: a foreign chain there is a mistake to look at, so it is refused
// and left where it is.
func TestOpenRefusesForeignDatadirOnMainnet(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mainnet")
	params := chain.RegTest
	params.Magic = chain.MainNet.Magic

	old := *chain.RegtestGenesis()
	old.Time++
	n, _, err := OpenNodeWithDag(params, &old, mh.TestProfile, dir, store.Options{}, dagLight)
	if err != nil {
		t.Fatal(err)
	}
	n.Close()

	_, _, movedTo, err := openNodeReplacingForeign(params, chain.RegtestGenesis(), mh.TestProfile,
		dir, store.Options{}, dagLight)
	if !errors.Is(err, store.ErrForeignGenesis) {
		t.Fatalf("a foreign datadir on mainnet: err = %v, expected ErrForeignGenesis", err)
	}
	if movedTo != "" {
		t.Fatalf("a mainnet datadir was moved to %q", movedTo)
	}
	matches, _ := filepath.Glob(dir + ".replaced-*")
	if len(matches) != 0 {
		t.Fatalf("a mainnet datadir was moved aside: %v", matches)
	}
}
