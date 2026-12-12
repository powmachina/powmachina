package main

import (
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/store"
)

// Opening a datadir applies the blocks stored but not applied yet, and their PoW needs an epoch.
// A -dag=light node has to build it light there too: the full DAG got a 2 GB machine killed
// for the memory on every start.
func TestOpenNodeWithDagLightBeforeVerifying(t *testing.T) {
	dir := t.TempDir()
	n, _, err := OpenNodeWithDag(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir, store.Options{}, dagLight)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if n.epochs.mode != dagLight {
		t.Fatalf("the DAG mode after opening is %v, expected light", n.epochs.mode)
	}
	if _, err := n.epochs.forHeight(0); err != nil {
		t.Fatal(err)
	}
	if n.epochs.isFull() {
		t.Fatal("a -dag=light node built the full DAG while opening its datadir")
	}
}
