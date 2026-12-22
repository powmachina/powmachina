package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"

	"powmachina/internal/chain"
)

// A chain snapshot is a copy of this storage that another node starts from instead of syncing from
// block 1. It is taken from a running node (Checkpoint), reduced to what every node keeps
// (StripSnapshot) and replayed from the genesis before anybody publishes it (VerifySnapshot).
//
// Only the storage is copied. The node's finality key, its ban list and its peers are files beside
// it and never get in.

// Checkpoint writes a consistent copy of the open storage into `dir`, which must not exist yet.
// The node keeps running: the tables are immutable and are hard-linked, only the log is copied. It
// is the state after a whole batch, the same a crash at this moment would leave behind.
func (s *Store) Checkpoint(dir string) error {
	if err := s.db.Checkpoint(dir, pebble.WithFlushedWAL()); err != nil {
		return fmt.Errorf("store: checkpoint: %w", err)
	}
	return nil
}

// StripSnapshot removes from the copy in `dir` what belongs to the node it was taken from: the
// optional indexes with their marks and the list of blocks it found invalid.
//
// The indexes have to go, not just for the size. A node without -txindex would add blocks to such a
// directory without indexing them, the mark would stay, and the index turned on later would claim
// to cover blocks it has never seen.
func StripSnapshot(dir string) error {
	s, err := Open(dir)
	if err != nil {
		return err
	}
	defer s.db.Close()
	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.DeleteRange([]byte{prefixTxLoc}, []byte{prefixInvalid + 1}, nil); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	for _, k := range [][]byte{keyTxIndexed, keyAddrIndexed} {
		if err := batch.Delete(k, nil); err != nil {
			return fmt.Errorf("store: %w", err)
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	// Without the compaction the deleted records would still be in the files.
	if err := s.db.Compact(context.Background(), []byte{0}, []byte{prefixMeta, 0xFF}, true); err != nil {
		return fmt.Errorf("store: compact: %w", err)
	}
	return nil
}

// VerifySnapshot replays the chain in `dir` from the genesis and compares the result with the state
// that is stored: every coin, the credits' root and the pot. Every block is validated the way a node
// does it, except for the proof of work of the headers and the shares; the caller compares the
// block IDs with a node that has checked it. It returns the block the state is applied up to.
func VerifySnapshot(dir string, params chain.NetParams, progress func(height, tip uint64)) (Tip, error) {
	s, err := Open(dir)
	if err != nil {
		return Tip{}, err
	}
	defer s.db.Close()
	tip, err := s.Tip()
	if err != nil {
		return Tip{}, err
	}
	genesis := chain.Genesis(params)
	prev, err := s.BlockIDAt(0)
	if err != nil {
		return Tip{}, err
	}
	if genesis == nil || prev != genesis.ID() {
		return Tip{}, ErrForeignGenesis
	}
	// The genesis is a header only (InitGenesis): it has no body and creates no coins.
	utxo := chain.NewUTXOSet()
	for h := uint64(1); h <= tip.Height; h++ {
		id, err := s.BlockIDAt(h)
		if err != nil {
			return Tip{}, fmt.Errorf("store: the index of height %d: %w", h, err)
		}
		b, err := s.Block(id)
		if err != nil {
			return Tip{}, fmt.Errorf("store: the block at height %d: %w", h, err)
		}
		hdr, err := s.Header(id)
		if err != nil {
			return Tip{}, fmt.Errorf("store: the header at height %d: %w", h, err)
		}
		if b.Header.ID() != id || hdr.ID() != id || b.Header.PrevBlock != prev || uint64(b.Header.Height) != h {
			return Tip{}, fmt.Errorf("store: the block at height %d is not the one the index names", h)
		}
		if err := b.ValidateBlock(utxo, params); err != nil {
			return Tip{}, fmt.Errorf("store: the block at height %d: %w", h, err)
		}
		if _, err := utxo.Apply(b); err != nil {
			return Tip{}, fmt.Errorf("store: applying height %d: %w", h, err)
		}
		// Without its undo data a node could not step back over the block in a reorg.
		if _, err := s.get(keyWithID(prefixUndo, id)); err != nil {
			return Tip{}, fmt.Errorf("store: the undo data of height %d: %w", h, err)
		}
		prev = id
		if progress != nil && (h%1000 == 0 || h == tip.Height) {
			progress(h, tip.Height)
		}
	}
	if prev != tip.ID {
		return Tip{}, errors.New("store: the tip mark does not match the height index")
	}
	return tip, s.matches(utxo)
}

// matches compares the stored state with a replayed one.
func (s *Store) matches(utxo *chain.UTXOSet) error {
	n := 0
	err := s.ForEachCoin(func(op chain.Outpoint, c chain.Coin) error {
		n++
		want, ok := utxo.Get(op)
		if !ok || want.Value != c.Value || want.ScriptVersion != c.ScriptVersion || want.Height != c.Height ||
			want.Coinbase != c.Coinbase || string(want.Script) != string(c.Script) {
			return fmt.Errorf("store: the coin %x:%d does not follow from the blocks", op.TxID[:6], op.Index)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if n != utxo.Len() {
		return fmt.Errorf("store: %d coins stored, %d follow from the blocks", n, utxo.Len())
	}
	credits := make(map[[32]byte]chain.Credit)
	if err := s.ForEachCredit(func(p [32]byte, c chain.Credit) error { credits[p] = c; return nil }); err != nil {
		return err
	}
	replayed := 0
	if err := utxo.ForEachCredit(func(p [32]byte, c chain.Credit) error {
		replayed++
		if have, ok := credits[p]; !ok || have != c {
			return fmt.Errorf("store: the credit of %x does not follow from the blocks", p[:6])
		}
		return nil
	}); err != nil {
		return err
	}
	if replayed != len(credits) || s.Pot() != utxo.Pot() || s.CreditsRoot() != utxo.CreditsRoot() {
		return errors.New("store: the credit state does not follow from the blocks")
	}
	return nil
}
