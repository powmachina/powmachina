package store

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble/v2"
)

// Marking invalid blocks.
//
// A block whose body failed validation into the UTXO set is invalid as a whole — and with it the
// whole branch above it (`chain/invalid.go`). The mark has to survive a restart: otherwise after
// startup the node would accept the same header again, download the body again and stall again.

// MarkInvalid marks a block invalid and throws away its body.
//
// The body is deleted for two reasons: it has nothing to be there for (it will never be applied) and
// otherwise the node hands it out to peers on request — it would be spreading an invalid block.
func (s *Store) MarkInvalid(id [32]byte) error {
	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.Set(keyWithID(prefixInvalid, id), nil, nil); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	if err := batch.Delete(keyWithID(prefixBody, id), nil); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return batch.Commit(pebble.Sync)
}

// DropBody throws away a block's body and keeps the header. It is for a copy of the body that failed
// validation through no fault of the block: the header stays where it is and the body is asked for again.
func (s *Store) DropBody(id [32]byte) error {
	if err := s.db.Delete(keyWithID(prefixBody, id), pebble.Sync); err != nil {
		return fmt.Errorf("store: %w", err)
	}
	return nil
}

// IsInvalid says whether a block is marked invalid.
func (s *Store) IsInvalid(id [32]byte) bool {
	_, err := s.get(keyWithID(prefixInvalid, id))
	return err == nil
}

// InvalidIDs returns every marked block — the restore reads them at startup.
func (s *Store) InvalidIDs() ([][32]byte, error) {
	lo := []byte{prefixInvalid}
	hi := []byte{prefixInvalid + 1}
	it, err := s.db.NewIter(&pebble.IterOptions{LowerBound: lo, UpperBound: hi})
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	defer it.Close()

	var out [][32]byte
	for it.First(); it.Valid(); it.Next() {
		k := it.Key()
		if len(k) != 33 {
			return nil, fmt.Errorf("store: a corrupted key of an invalid block (%d B)", len(k))
		}
		var id [32]byte
		copy(id[:], k[1:])
		out = append(out, id)
	}
	return out, it.Error()
}

// Marks made under other rules.
//
// A mark is the verdict of the binary that made it. A node that met the first block of a new
// rule on the old release marked it invalid — rightly, by the rules it had — and after the
// upgrade the mark was still there: every header of the upgraded chain grew out of an invalid
// block and the node stood at the fork height for good, with nothing but deleting the datadir
// to get it out. So the marks are kept together with a fingerprint of the rules they were made
// under, and a binary with other rules does not take them over.

// ReconsiderInvalid drops every mark when `rules` is not the fingerprint the marks were made
// under, and records `rules` for the marks to come. It returns how many it dropped. The bodies
// went with the marks, so the blocks are downloaded and checked again — and marked again if
// they still fail.
//
// A datadir from before the fingerprint was kept has none: its marks are dropped once.
func (s *Store) ReconsiderInvalid(rules []byte) (int, error) {
	stored, err := s.get(keyRules)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return 0, err
	}
	if err == nil && bytes.Equal(stored, rules) {
		return 0, nil
	}
	return s.clearInvalid(rules)
}

// ClearInvalid drops every mark whatever rules it was made under — the operator's way out when a
// block was refused for a reason that has passed. It returns how many it dropped.
func (s *Store) ClearInvalid() (int, error) { return s.clearInvalid(nil) }

// clearInvalid drops the marks and, with `rules` given, records the fingerprint in the same write.
func (s *Store) clearInvalid(rules []byte) (int, error) {
	ids, err := s.InvalidIDs()
	if err != nil {
		return 0, err
	}
	batch := s.db.NewBatch()
	defer batch.Close()
	if err := batch.DeleteRange([]byte{prefixInvalid}, []byte{prefixInvalid + 1}, nil); err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	if rules != nil {
		if err := batch.Set(keyRules, rules, nil); err != nil {
			return 0, fmt.Errorf("store: %w", err)
		}
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return 0, fmt.Errorf("store: %w", err)
	}
	return len(ids), nil
}
