package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/finkey"
	"powmachina/internal/p2p"
)

// Finality on the node's side (the finality spec).
//
// Every node has a finality key. It goes into the coinbase of every block built from the node's
// templates — its own -mine, its stratum port, a pool on its RPC — and every block mined with it is
// a seat in the quorum for the day that follows. The node signs the block at the finality depth by
// itself whenever it holds a seat; nobody has to run anything else, and nobody has to hand a key
// to anybody.

const (
	finalityKeyFile    = "finality.key"
	finalitySignedFile = "finality.signed"
	finalityStateFile  = "finality.json"
)

// loadFinalitySigner opens the node's key in the datadir, making one the first time. genesisID binds
// the signatures to this chain (chain.AttestationMessage).
func loadFinalitySigner(datadir string, genesisID [32]byte) (*finkey.Signer, error) {
	keyPath := filepath.Join(datadir, finalityKeyFile)
	s, created, err := finkey.Load(keyPath, filepath.Join(datadir, finalitySignedFile), genesisID)
	if err != nil {
		return nil, err
	}
	if created {
		log.Printf("finality: a new key in %s", keyPath)
	}
	if s.RecordIgnored != "" {
		log.Printf("finality: %s", s.RecordIgnored)
	}
	return s, nil
}

// writeFileSync writes a file whole or not at all: a temporary file, fsync, rename.
func writeFileSync(path string, data []byte, perm os.FileMode) error {
	return finkey.WriteFileSync(path, data, perm)
}

// FinalityKey is the node's finality key, the one that goes into the coinbase (nil = none).
func (n *Node) FinalityKey() *[32]byte {
	if n.finality == nil || n.signer == nil {
		return nil
	}
	k := n.signer.Pub
	return &k
}

// seatOf reads the seat of a block: its lane from the header, its key from the coinbase. A block's
// seat never changes, so it is cached by id.
func (n *Node) seatOf(id [32]byte) (chain.Seat, bool) {
	n.seatMu.Lock()
	s, ok := n.seats[id]
	n.seatMu.Unlock()
	if ok {
		return s, true
	}
	h, ok := n.chain.HeaderByID(id)
	if !ok {
		return chain.Seat{}, false
	}
	blk, err := n.store.Block(id)
	if err != nil || len(blk.Txs) == 0 {
		return chain.Seat{}, false
	}
	s = chain.Seat{Lane: h.Lane}
	s.Key, s.HasKey = blk.FinalityKey()
	n.seatMu.Lock()
	// A few windows' worth is plenty; a reorg or a long run just starts the cache over.
	if len(n.seats) > 4*int(n.params.FinalityWindow)+64 {
		clear(n.seats)
	}
	n.seats[id] = s
	n.seatMu.Unlock()
	return s, true
}

// quorumAt is the quorum for the block at a height of the active chain, nil while it cannot be
// computed. It depends only on the blocks below that block, so it is cached by the block's id.
//
// The blocks below are the block's own ancestors, followed by PrevBlock from its id — not whatever
// the active chain holds at those heights while the quorum is being counted. Read by height, a
// reorganization in the middle of the count gave a quorum with seats of two branches, and it stayed
// in the cache under the id of a block it does not belong to.
func (n *Node) quorumAt(height uint64) *chain.Quorum {
	if n.finality == nil {
		return nil
	}
	id, ok := n.chain.BlockIDAt(height)
	if !ok {
		return nil
	}
	n.seatMu.Lock()
	q, ok := n.quorums[id]
	n.seatMu.Unlock()
	if ok {
		return q
	}
	window := n.params.FinalityWindow
	if window == 0 || height <= window {
		return nil
	}
	// below[i] is the ancestor at height-window+i.
	below := make([][32]byte, window)
	at := id
	for i := window; i > 0; i-- {
		h, ok := n.chain.HeaderByID(at)
		if !ok {
			return nil
		}
		at = h.PrevBlock
		below[i-1] = at
	}
	first := height - window
	q = chain.QuorumFor(height, window, n.params.FinalityActive, func(h uint64) (chain.Seat, bool) {
		if h < first || h >= height {
			return chain.Seat{}, false
		}
		return n.seatOf(below[h-first])
	})
	if q == nil {
		return nil
	}
	n.seatMu.Lock()
	n.quorums[id] = q
	if len(n.quorums) > quorumCacheMin {
		floor := n.quorumFloor()
		for k, old := range n.quorums {
			if old.Height < floor {
				delete(n.quorums, k)
			}
		}
	}
	n.seatMu.Unlock()
	return q
}

// quorumCacheMin is the number of cached quorums below which none is dropped.
const quorumCacheMin = 256

// quorumFloor is the lowest height somebody may still ask the quorum of (addAttestation,
// acceptEquivocation). A quorum takes tens of kilobytes with hundreds of keys, so those below it go.
func (n *Node) quorumFloor() uint64 {
	_, tip, _ := n.chain.Tip()
	floor := uint64(0)
	if span := n.params.FinalityWindow + chain.FinalityDepth; tip > span {
		floor = tip - span
	}
	if fin, _, ok := n.finality.Finalized(); ok && fin > chain.FinalityDepth {
		floor = max(floor, fin-chain.FinalityDepth)
	}
	return floor
}

// acceptAttestation verifies a finality attestation, files it and relays it on.
//
// The key has to have a seat in the quorum of that height on our chain — otherwise the attestation
// is dropped and not relayed, so nobody can flood the network with made-up keys. A node that is
// behind asks for what it missed later (pollAttestations).
func (n *Node) acceptAttestation(att chain.Attestation, from string) error {
	_ = n.addAttestation(att, from)
	return nil // not a reason to ban: the peer may be on another branch or ahead of us
}

// attestationFrom is acceptAttestation for an attestation a peer sent, and the one place the peer
// pays for it.
//
// Only a bad signature costs anything, and it is an instant ban like a header with invalid PoW:
// the signature does not depend on the branch or the height the node is at, a node passes on only
// what it verified itself, and the check comes after the seat — so a peer that sends one made it
// up, and without a price it could send the same one again and again, a verification each time.
// Everything else stays free: a key without a seat here, an attestation the node already has, one
// above its tip or below what is final are what honest peers on another branch or ahead send.
func (n *Node) attestationFrom(peer *p2p.Peer, att chain.Attestation) error {
	err := n.addAttestation(att, addrOf(peer))
	if errors.Is(err, chain.ErrBadSignature) {
		n.peers.Charge(peer, p2p.MisbehaviorBadSignature, fmt.Sprintf("an attestation for height %d with an invalid signature", att.Height))
		return err
	}
	return nil
}

// addAttestation is acceptAttestation that says why an attestation was not taken — for a miner
// signing through the stratum port, who is told.
func (n *Node) addAttestation(att chain.Attestation, from string) error {
	if n.finality == nil {
		return errors.New("the network does not use finality")
	}
	// Cheap gates before the expensive quorum. quorumAt walks the whole FinalityWindow and reads
	// blocks from disk, and the seat check cannot run first because it needs that quorum. So an
	// unsolicited attestation must not be able to drive a quorum build for an arbitrary height:
	// a peer could otherwise spray far-apart heights and make the node burn CPU and disk — thrashing
	// the quorum cache and the chain lock — at no cost to itself. Here we drop, before any quorum,
	// every attestation the node would never act on anyway: above our tip, at or below the finalized
	// height, or so far below the tip that its height can no longer be reached by finality. What is
	// left is a bounded band near the tip, so the set of heights (and the quorum cache) is bounded.
	//
	// The band floor keeps a full FinalityWindow below the pending height (tip − FinalityDepth), so
	// a legitimate attestation is never dropped — including on regtest, where the depth is larger
	// than the window.
	_, tip, _ := n.chain.Tip()
	if att.Height > tip {
		return errors.New("the attestation is for a height above our tip")
	}
	if fin, _, ok := n.finality.Finalized(); ok && att.Height <= fin {
		return chain.ErrDuplicateAttestation // finalized heights are never recomputed
	}
	if att.Height+n.params.FinalityWindow+chain.FinalityDepth < tip {
		return errors.New("the attestation is too far below the tip to still matter")
	}
	ev, err := n.finality.Add(att, n.quorumAt(att.Height))
	if ev != nil {
		log.Printf("PROOF OF DOUBLE SIGNING: %v", ev)
		n.saveFinality()
		if payload, encErr := p2p.EncodeEquivocation(ev); encErr == nil {
			n.announceRaw(p2p.CmdEquivocation, payload, "")
		}
		return errors.New("the key signed two blocks at that height")
	}
	if err != nil {
		return err
	}
	n.updateFinality(att.Height)
	if payload, err := p2p.EncodeAttestation(att); err == nil {
		n.announceRaw(p2p.CmdAttestation, payload, from)
	}
	return nil
}

// AttestDue implements stratum.Backend: the block at the finality depth below the tip, when the
// key has a seat in its quorum — what a miner with its own key should sign now.
func (n *Node) AttestDue(key [32]byte) (uint64, [32]byte, bool) {
	if n.finality == nil {
		return 0, [32]byte{}, false
	}
	_, tip, _ := n.chain.Tip()
	if tip < chain.FinalityDepth {
		return 0, [32]byte{}, false
	}
	target := tip - chain.FinalityDepth
	id, ok := n.chain.BlockIDAt(target)
	if !ok || n.quorumAt(target).Weight(key) == 0 {
		return 0, [32]byte{}, false
	}
	return target, id, true
}

// SubmitAttestation implements stratum.Backend: a miner's signature from the stratum port.
// One the node already has — or a height already final — is not the miner's mistake.
//
// It has to be the block of that height on the node's chain: the port asks for those and takes
// nothing else, so it is not a way to put a signature of another branch into the network.
func (n *Node) SubmitAttestation(a chain.Attestation) error {
	if id, ok := n.chain.BlockIDAt(a.Height); !ok || id != a.BlockID {
		n.stats.inc(&n.stats.attests, "refused")
		return errors.New("not the block of that height on this node's chain")
	}
	if err := n.addAttestation(a, ""); err != nil && !errors.Is(err, chain.ErrDuplicateAttestation) {
		n.stats.inc(&n.stats.attests, "refused")
		return err
	}
	n.stats.inc(&n.stats.attests, "accepted")
	return nil
}

// acceptEquivocation files a proof of double signing from the network and passes it on once. The
// error is a proof that proves nothing: no honest node relays one.
//
// The same cheap gates as for an attestation go before the quorum: a key already known, a height
// above the tip or one nobody asks the quorum of any more, a signature that does not hold.
func (n *Node) acceptEquivocation(ev *chain.Equivocation, from string) error {
	if n.finality == nil || n.finality.IsCaught(ev.Key) {
		return nil
	}
	if _, tip, _ := n.chain.Tip(); ev.Height > tip || ev.Height < n.quorumFloor() {
		return nil
	}
	if err := ev.Verify(n.chain.GenesisID()); err != nil {
		return err
	}
	if !n.finality.AddEquivocation(ev, n.quorumAt(ev.Height)) {
		return nil
	}
	log.Printf("PROOF OF DOUBLE SIGNING from the network: %v", ev)
	n.saveFinality()
	if payload, err := p2p.EncodeEquivocation(ev); err == nil {
		n.announceRaw(p2p.CmdEquivocation, payload, from)
	}
	return nil
}

// How many of the newest attested heights an attestation makes the node look at, and how many it
// goes through once per finalitySweepEvery: a height can reach its depth, or come back in a reorg,
// after its signatures arrived.
const (
	finalityNewest     = 4
	finalitySweep      = 128
	finalitySweepEvery = 30 * time.Second
)

// updateFinality recomputes the finalized height after an attestation for the height `at` and
// records it when it moved.
func (n *Node) updateFinality(at uint64) {
	newest := finalityNewest
	last, now := n.finalitySwept.Load(), time.Now().UnixNano()
	if now-last >= int64(finalitySweepEvery) && n.finalitySwept.CompareAndSwap(last, now) {
		newest = finalitySweep
	}
	before, _, hadFinal := n.finality.Finalized()
	_, height, _ := n.chain.Tip()
	// Only a block the node has held for a while can become final here: a branch that came in one
	// piece carries its own quorum, and the node must hear the rest of the network first.
	held := func(h uint64) ([32]byte, bool) { return n.chain.BlockIDAtHeld(h, n.params.FinalityHold) }
	n.finality.UpdateNewest(height, at, newest, held, n.quorumAt, n.chain.HoldActive)
	if after, id, ok := n.finality.Finalized(); ok && (!hadFinal || after > before) {
		log.Printf("finality advanced to height %d (%x)", after, id[:6])
		n.saveFinality()
	}
}

// attestTip signs the block at the finality depth below a new tip if the node has a seat in its
// quorum. Only at the tip: a node catching up has nothing to say about blocks the network
// finalized long ago.
func (n *Node) attestTip(applied *chain.Block) {
	if n.finality == nil || n.signer == nil || n.noAttest || applied == nil {
		return
	}
	height := uint64(applied.Header.Height)
	if _, tip, _ := n.chain.Tip(); tip != height || height < chain.FinalityDepth {
		return
	}
	target := height - chain.FinalityDepth
	id, ok := n.chain.BlockIDAt(target)
	if !ok {
		return
	}
	if n.quorumAt(target).Weight(n.signer.Pub) == 0 {
		return
	}
	att, err := n.signer.Sign(target, id)
	if err != nil {
		if !errors.Is(err, finkey.ErrRefused) {
			log.Printf("⚠ %v", err)
		}
		return
	}
	_ = n.acceptAttestation(att, "")
}

// finalityRecord is what survives a restart: how far the chain is final and the keys caught signing twice.
type finalityRecord struct {
	Height uint64   `json:"height"`
	Block  string   `json:"block"`
	Caught []string `json:"caught,omitempty"` // proofs of double signing, hex of the wire form
}

// saveFinality records the finality state in the datadir. Before this the state lived only in
// memory, and a restart of the whole network lost it until the next blocks were signed.
func (n *Node) saveFinality() {
	if n.datadir == "" || n.finality == nil {
		return
	}
	height, id, ok := n.finality.Finalized()
	rec := finalityRecord{}
	if ok {
		rec.Height, rec.Block = height, hex.EncodeToString(id[:])
	}
	for _, ev := range n.finality.Caught() {
		if raw, err := p2p.EncodeEquivocation(ev); err == nil {
			rec.Caught = append(rec.Caught, hex.EncodeToString(raw))
		}
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	n.finalityMu.Lock()
	defer n.finalityMu.Unlock()
	if err := writeFileSync(filepath.Join(n.datadir, finalityStateFile), raw, 0o644); err != nil {
		log.Printf("⚠ finality: the state cannot be recorded: %v", err)
	}
}

// loadFinality puts back what saveFinality recorded. A finalized block that is not on the chain
// the node has is not taken back — the datadir changed under it, and finality will come again.
func (n *Node) loadFinality() {
	if n.datadir == "" || n.finality == nil {
		return
	}
	raw, err := os.ReadFile(filepath.Join(n.datadir, finalityStateFile))
	if err != nil {
		return
	}
	var rec finalityRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		log.Printf("⚠ finality: %s cannot be read: %v", finalityStateFile, err)
		return
	}
	for _, h := range rec.Caught {
		if b, err := hex.DecodeString(h); err == nil {
			if ev, err := p2p.DecodeEquivocation(b); err == nil {
				// The same check as from the network: it also drops proofs of keys without a seat
				// that a node before the fix kept.
				n.finality.AddEquivocation(ev, n.quorumAt(ev.Height))
			}
		}
	}
	id, err := hex.DecodeString(rec.Block)
	if err != nil || len(id) != 32 {
		return
	}
	var want [32]byte
	copy(want[:], id)
	if have, ok := n.chain.BlockIDAt(rec.Height); ok && have == want {
		n.finality.Restore(rec.Height, want)
		log.Printf("finality: final up to height %d (from the datadir)", rec.Height)
	}
}
