package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/store"
)

// A snapshot taken while the node is mining is a whole chain: it replays from the genesis, a new
// node starts from it and goes on, and nothing of the node it came from is in it.
func TestSnapshotOfARunningNodeStartsAnother(t *testing.T) {
	open := func(dir string, opt store.Options) *Node {
		t.Helper()
		n, _, err := OpenNodeWithDag(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile, dir, opt, dagFull)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	dir := t.TempDir()
	node := open(filepath.Join(dir, "a", "regtest"), store.Options{TxIndex: true, AddrIndex: true})
	defer func() { node.Close() }()
	if _, _, _, err := node.SaveSnapshot(); err == nil {
		t.Fatal("a node without -snapshot-dir took a snapshot")
	}
	node.snapshots.dir = filepath.Join(dir, "snap")
	if err := node.store.ReindexTxs(nil); err != nil {
		t.Fatal(err)
	}
	if err := node.MineBlocks(12); err != nil {
		t.Fatal(err)
	}
	if err := node.SubmitBlock(mineBlockWith(t, node, nil, shareOn(t, node, 1, 11), shareOn(t, node, 2, 12))); err != nil {
		t.Fatal(err)
	}

	mined := make(chan error, 1)
	go func() { mined <- node.MineBlocks(25) }()
	path, height, _, err := node.SaveSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-mined; err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := node.SaveSnapshot(); err == nil || !strings.Contains(err.Error(), "still holds") {
		t.Fatalf("a second snapshot beside the first: %v", err)
	}

	if err := store.StripSnapshot(path); err != nil {
		t.Fatal(err)
	}
	tip, err := store.VerifySnapshot(path, chain.RegTest, nil)
	if err != nil {
		t.Fatal(err)
	}
	if id, ok := node.chain.BlockIDAt(tip.Height); tip.Height < height || !ok || id != tip.ID {
		t.Fatalf("the snapshot ends at %d, the node was at %d or is on another branch", tip.Height, height)
	}
	st, err := store.OpenWith(path, store.Options{TxIndex: true, AddrIndex: true})
	if err != nil {
		t.Fatal(err)
	}
	if st.TxIndexReady() || st.AddrIndexReady() {
		t.Error("the snapshot claims to have indexes")
	}
	st.Close()

	// A new node: the snapshot is its `chain` directory and there is nothing else beside it.
	fresh := filepath.Join(dir, "b", "regtest")
	copyTree(t, path, filepath.Join(fresh, "chain"))
	b := open(fresh, store.Options{})
	defer b.Close()
	if _, h, id := b.chain.Tip(); h != tip.Height || id != tip.ID {
		t.Fatalf("the new node starts at %d, expected %d", h, tip.Height)
	}
	if err := b.MineBlocks(3); err != nil {
		t.Fatal(err)
	}

	// One coin that no block created, and the check refuses the snapshot.
	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddCoin(chain.Outpoint{TxID: [32]byte{1}}, chain.Coin{Value: 5, Script: make([]byte, 32)}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if _, err := store.VerifySnapshot(path, chain.RegTest, nil); err == nil {
		t.Fatal("a snapshot with a made-up coin passed the check")
	}
}

func copyTree(t *testing.T, from, to string) {
	t.Helper()
	if err := os.CopyFS(to, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
}
