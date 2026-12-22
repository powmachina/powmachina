package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// snapshots is the RPC method savesnapshot: a copy of the running node's chain that another node
// can start from. cmd/powm-chainsnap turns the copy into what gets published.
type snapshots struct {
	// dir is -snapshot-dir; empty = the method is off.
	dir string
	mu  sync.Mutex
}

// SaveSnapshot implements rpc.Backend. It returns the copy's directory and the block it is applied
// up to at least. The node keeps one copy at a time: every copy holds on to tables the node would
// otherwise delete, so calling the method in a loop must not fill the disk.
func (n *Node) SaveSnapshot() (string, uint64, [32]byte, error) {
	var none [32]byte
	s := &n.snapshots
	if s.dir == "" {
		return "", 0, none, errors.New("snapshots are off (start the node with -snapshot-dir)")
	}
	if n.datadir == "" {
		return "", 0, none, errors.New("the chain is in memory only (start the node with -datadir)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return "", 0, none, fmt.Errorf("-snapshot-dir: %w", err)
	}
	old, err := os.ReadDir(s.dir)
	if err != nil {
		return "", 0, none, fmt.Errorf("-snapshot-dir: %w", err)
	}
	if len(old) > 0 {
		return "", 0, none, fmt.Errorf("%s still holds %s — move it away first", s.dir, old[0].Name())
	}
	tip, err := n.store.Tip()
	if err != nil {
		return "", 0, none, err
	}
	path := filepath.Join(s.dir, n.params.Name+"-"+time.Now().UTC().Format("20060102T150405Z"))
	if err := n.store.Checkpoint(path); err != nil {
		_ = os.RemoveAll(path) // half a copy would block the next one
		return "", 0, none, err
	}
	return path, tip.Height, tip.ID, nil
}
