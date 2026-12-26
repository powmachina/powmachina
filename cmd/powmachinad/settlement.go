package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sync"
	"time"

	"powmachina/internal/address"
	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// The settlement bodies of the blocks a node applies (the Sharepool spec §3.1).
//
// A block's shares are checked against its own branch: each has to be a share found on one of the
// ShareExpiry blocks below it, and none may have been settled by one of them already. The chain
// keeps headers only, so what the recent blocks settled is kept here, by block id, filled as
// blocks are applied and rebuilt from the stored bodies after a restart.

// settledCap bounds the memory: a few hundred blocks' worth covers every branch within the expiry.
const settledCap = 1024

type settledIndex struct {
	mu  sync.Mutex
	ids map[[32]byte][][32]byte // block id → the ids of the shares it settled
}

// epochHasher computes a share's PoW with the epoch its height needs. urgent puts it ahead of the
// ordinary shares waiting for a hasher: the shares of a block being applied are.
type epochHasher struct {
	c      *epochCache
	urgent bool
}

func (e epochHasher) PoWHash(h *chain.Header) ([32]byte, error) {
	set, err := e.c.forHeight(uint64(h.Height))
	if err != nil {
		return [32]byte{}, err
	}
	return set.Hash(h, e.urgent)
}

// checkSettlement verifies a block's settlement body against its branch and remembers what it
// settled. The block's header has to be in the chain already, or at least its parent.
//
// An error wrapping chain.ErrSettlementUnchecked is the node's (a body it cannot read, an epoch
// it cannot build), not the block's; settlementFault tells the two apart.
func (n *Node) checkSettlement(b *chain.Block) error {
	id := b.Header.ID()
	if len(b.Settlement.Shares) == 0 {
		n.rememberSettled(id, nil)
		return nil
	}
	settled, err := n.settledBelow(b.Header.PrevBlock)
	if err != nil {
		return fmt.Errorf("%w: %w", chain.ErrSettlementUnchecked, err)
	}
	v, err := n.chain.SettlementViewOn(b.Header.PrevBlock, settled)
	if err != nil {
		return fmt.Errorf("%w: %w", chain.ErrSettlementUnchecked, err)
	}
	// A node without the full DAG cannot verify every share (the Sharepool spec §7): at 35–100 ms a
	// share a block's settlement would take minutes. For a block near the tip it verifies a few
	// shares it picks at random, so a block that pays made-up shares is caught by light nodes too,
	// not only by the full ones; deep in history it trusts the PoW of the blocks above.
	//
	// Below a checkpoint a full node takes the PoW of the shares on trust too: it is 98 % of the
	// time of a sync, days for a year of history. The release that baked the checkpoint in had
	// verified them, and the block's ID leaves no room for others. What the hash decides is only
	// whether a share is valid; the units paid come from its weight, which is checked as ever.
	var pow chain.PoWHasher
	switch {
	case !n.params.VerifyAllShares && n.chain.BelowCheckpoint(id):
	case n.epochs.isFull():
		pow = n.prefetchSettlement(b, v, n.shares.PoWHash(n.sharePoW.recentOr(epochHasher{n.epochs, true})))
	case time.Since(b.Header.Timestamp()) < lightSampleWithin:
		pow = newSampledPoW(epochHasher{n.epochs, true}, len(b.Settlement.Shares), lightSampleShares)
	}
	paid, err := b.CheckSettlement(v, pow, n.params)
	if err != nil {
		return err
	}
	ids := make([][32]byte, len(paid))
	for i, s := range paid {
		ids[i] = s.ID
	}
	n.rememberSettled(id, ids)
	return nil
}

func (n *Node) rememberSettled(block [32]byte, ids [][32]byte) {
	n.settled.mu.Lock()
	defer n.settled.mu.Unlock()
	if n.settled.ids == nil || len(n.settled.ids) >= settledCap {
		n.settled.ids = make(map[[32]byte][][32]byte)
	}
	n.settled.ids[block] = ids
}

// settledBelow answers whether a share was settled by `parent` or one of the blocks below it
// within the expiry — the blocks that could have included a share the next block includes.
func (n *Node) settledBelow(parent [32]byte) (func([32]byte) bool, error) {
	seen := make(map[[32]byte]bool)
	id := parent
	for d := 1; d <= chain.ShareExpiry; d++ {
		h, ok := n.chain.HeaderByID(id)
		if !ok || h.Height == 0 {
			break
		}
		ids, err := n.settledBy(id, h)
		if err != nil {
			return nil, err
		}
		for _, s := range ids {
			seen[s] = true
		}
		id = h.PrevBlock
	}
	return func(s [32]byte) bool { return seen[s] }, nil
}

// settledBy is what one applied block settled: from memory, or rebuilt from its body.
func (n *Node) settledBy(id [32]byte, h *chain.Header) ([][32]byte, error) {
	n.settled.mu.Lock()
	ids, ok := n.settled.ids[id]
	n.settled.mu.Unlock()
	if ok {
		return ids, nil
	}
	b, err := n.store.Block(id)
	if err != nil {
		return nil, fmt.Errorf("the body of %x: %w", id[:6], err)
	}
	if len(b.Settlement.Shares) > 0 {
		v, err := n.chain.SettlementViewOn(h.PrevBlock, nil)
		if err != nil {
			return nil, err
		}
		if ids, err = b.Settlement.ShareIDs(v); err != nil {
			return nil, err
		}
	}
	n.rememberSettled(id, ids)
	return ids, nil
}

// errBadShare marks a share that is wrong whoever looks at it: its PoW, its commitment, its bits.
// A peer that sends one is misbehaving. A share on a block we do not have, or one that expired on
// the way, is not that peer's fault.
var errBadShare = errors.New("a share that is invalid on any branch")

// errNoPayout: the share names the all-zero program, the address of nobody — an unset field of a
// miner, mostly. Its work would be credited where no key can take it out, so the node neither
// pools nor relays it. A rule of this node only: a block that settles such a share is a block.
var errNoPayout = errors.New("the share pays the all-zero program — set the payout address")

// errLightNode: the node runs without the full DAG and verifies no shares (-dag=full does).
var errLightNode = errors.New("this node verifies no shares — it runs without the full DAG (-dag=full)")

// acceptShare verifies a share from a miner or a peer, files it into the pool and pushes it to the
// other peers. `from` is the peer it came from, "" for a local miner.
//
// Only a node with the full DAG takes shares: a light one would spend 35–100 ms on each, a hundred
// a second. It neither pools nor relays them, and its templates settle none.
// acceptShare takes a share: from is the peer it came from (not relayed back there), origin the
// address it came in from, for the map of where shares come from (sharegeo.go).
func (n *Node) acceptShare(s *chain.Share, from, origin string) (err error) {
	known := false
	defer func() {
		if known {
			n.stats.inc(&n.stats.shares, "known")
		} else {
			n.stats.inc(&n.stats.shares, shareResult(err))
		}
	}()
	if !n.epochs.isFull() {
		return errLightNode
	}
	if n.shares.Has(s.ID()) {
		known = true
		return nil
	}
	if s.Commit.Payout == ([32]byte{}) {
		return errNoPayout
	}
	hash, err := n.chain.CheckShare(s, n.sharePoW.via(epochHasher{c: n.epochs}))
	if errors.Is(err, chain.ErrUnknownParent) {
		n.shareOrphans.add(s, from, origin, time.Now())
		return err
	}
	if err != nil {
		switch {
		case errors.Is(err, chain.ErrShareRoot), errors.Is(err, chain.ErrShareWeight),
			errors.Is(err, chain.ErrSharePoW), errors.Is(err, chain.ErrBadBits),
			errors.Is(err, chain.ErrBadLane), errors.Is(err, chain.ErrBadHeight):
			return fmt.Errorf("%w: %w", errBadShare, err)
		}
		return err
	}
	if !n.shares.Add(s, hash) {
		known = true
		return nil // the pool is full or another path filed it meanwhile
	}
	n.geo.note(origin)
	n.announceShare(s, from)
	// A vote for a sibling of the tip can make it the preferred one (the Sharepool spec §4).
	if n.chain.ReconsiderSibling(s.Header.PrevBlock) {
		log.Printf("switching to sibling %x: the tip no longer leads it by more than %d share units",
			s.Header.PrevBlock[:8], chain.SiblingVoteMargin)
		n.stats.siblingSwitched()
		return n.ApplyReadyBodies()
	}
	return nil
}

// SharePool sums the share pool for RPC getsharepool.
//
// It is what the next blocks may still settle: the shares on the applied tip's branch that no
// block of it has settled yet. The pool itself keeps a settled share until it expires (8 blocks,
// for the votes between siblings), so a tally of the whole pool barely moved when a block paid
// half of it, and the website's live view took the rest for new shares at every block.
func (n *Node) SharePool() (bool, map[[32]byte]chain.ShareTally) {
	full := n.epochs.isFull()
	n.applyMu.RLock()
	defer n.applyMu.RUnlock()
	if n.storeClosed {
		return full, nil
	}
	st, err := n.store.Tip()
	if err != nil {
		return full, n.shares.Tally()
	}
	branch := n.shareBranch(st.ID)
	settled, err := n.settledBelow(st.ID)
	if err != nil {
		return full, n.shares.Tally()
	}
	return full, n.shares.TallyWhere(func(id, prev [32]byte) bool {
		return branch[prev] && !branch[id] && !settled(id)
	})
}

// ShareWork is the work behind the shares on the applied tip's branch, by payout program and lane,
// and the seconds it was found over — for RPC getsharerates, the hashrate of every address mining
// on the network, whichever node its miner is connected to (the explorer's Rigs page).
//
// Unlike SharePool it counts settled shares too: a share a block has paid was work all the same.
// The window opens when the oldest block of the expiry was found — shares build on it or on a
// block after it — and is at least one block time, so a fresh tip does not divide by nothing.
func (n *Node) ShareWork() (bool, map[[32]byte]chain.ShareWork, float64) {
	full := n.epochs.isFull()
	n.applyMu.RLock()
	defer n.applyMu.RUnlock()
	if n.storeClosed {
		return full, nil, 0
	}
	st, err := n.store.Tip()
	if err != nil {
		return full, nil, 0
	}
	branch := n.shareBranch(st.ID)
	var oldest uint32
	for id := range branch {
		if h, ok := n.chain.HeaderByID(id); ok && (oldest == 0 || h.Time < oldest) {
			oldest = h.Time
		}
	}
	if oldest == 0 {
		return full, nil, 0
	}
	secs := max(time.Since(time.Unix(int64(oldest), 0)).Seconds(), chain.BlockTime.Seconds())
	return full, n.shares.WorkWhere(func(prev [32]byte) bool { return branch[prev] }), secs
}

// Credits is the credit state of the applied tip, for getcredits: one address's entry, or the
// most recent ones. It reads only what it answers, not the whole state.
func (n *Node) Credits(addr string, limit int) (int64, uint64, int, []chain.CreditEntry, error) {
	var program [32]byte
	one, holds := addr != "", true
	if one {
		version, prog, err := address.Decode(n.params.Bech32HRP, addr)
		if err != nil {
			return 0, 0, 0, nil, fmt.Errorf("invalid address: %w", err)
		}
		// Only a basic address of a 32-byte program can hold a credit.
		holds = version == chain.ScriptVersionBasic && len(prog) == len(program)
		copy(program[:], prog)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	tip, err := n.store.Tip()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	pot := n.store.Pot()
	if one {
		if !holds {
			return pot, tip.Height, 0, nil, nil
		}
		c, ok, err := n.store.Credit(program)
		if err != nil || !ok {
			return pot, tip.Height, 0, nil, err
		}
		return pot, tip.Height, 1, []chain.CreditEntry{{Payout: program, Credit: c}}, nil
	}
	count, err := n.store.CreditCount()
	if err != nil {
		return 0, 0, 0, nil, err
	}
	entries, err := n.store.RecentCredits(limit)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	return pot, tip.Height, count, entries, nil
}

// SubmitShare takes a share from a local miner (RPC submitshare) and says whether it is a block
// too. The hash comes from the pool, which computed it on the way in.
func (n *Node) SubmitShare(s *chain.Share) (bool, error) { return n.submitShare(s, "") }

// SubmitStratumShare implements stratum.Backend: a device's share, with the device's address.
func (n *Node) SubmitStratumShare(s *chain.Share, ip string) (bool, error) {
	return n.submitShare(s, ip)
}

func (n *Node) submitShare(s *chain.Share, origin string) (bool, error) {
	if err := n.acceptShare(s, "", origin); err != nil {
		return false, err
	}
	hash, err := n.shares.PoWHash(n.sharePoW.via(epochHasher{c: n.epochs})).PoWHash(&s.Header)
	if err != nil {
		return false, err
	}
	target, err := chain.CompactToTarget(s.Header.Bits)
	if err != nil {
		return false, err
	}
	return mh.MeetsTarget(&hash, &target), nil
}

// shareBranch is the tip and the blocks below it within the expiry: the parents a share may have to
// be settled on top of the tip.
func (n *Node) shareBranch(tipID [32]byte) map[[32]byte]bool {
	branch := make(map[[32]byte]bool, chain.ShareExpiry)
	id := tipID
	for d := 1; d <= chain.ShareExpiry; d++ {
		h, ok := n.chain.HeaderByID(id)
		if !ok {
			break
		}
		branch[id] = true
		if h.Height == 0 {
			break
		}
		id = h.PrevBlock
	}
	return branch
}

// templateSettlement is the settlement body for the next block on the tip: the shares in the pool
// built on the tip or the blocks below it within the expiry, that none of them settled yet.
func (n *Node) templateSettlement(tipID [32]byte, tipHeight uint64) (*chain.Settlement, error) {
	branch := n.shareBranch(tipID)
	settled, err := n.settledBelow(tipID)
	if err != nil {
		return nil, err
	}
	shares := n.shares.Candidates(func(prev [32]byte) bool { return branch[prev] }, settled,
		chain.MaxSettlementShares)
	// A block of the branch is not a share to pay again (CheckSettlement); one that reached the
	// pool as a share before it was a block leaves it here.
	kept := shares[:0]
	for _, s := range shares {
		if !branch[s.ID()] {
			kept = append(kept, s)
		}
	}
	shares = kept
	for {
		s, err := chain.NewSettlement(shares, tipHeight+1)
		if err != nil {
			return nil, err
		}
		if len(s.Serialize()) <= chain.MaxSettlementBytes {
			return s, nil
		}
		// Too many distinct miners for the bytes: the newest tenth waits for the next block.
		shares = shares[:len(shares)*9/10]
	}
}

// How many of a block's shares a light node verifies, and for blocks how recent. Eight at
// 35–100 ms each is under a second per block, every 30 s; a block whose settlement is a tenth
// made up passes one light node's check with a probability of 0.9^8 ≈ 43 %, a quarter made up
// with 10 %, and every light node draws its own sample.
const (
	lightSampleShares = 8
	lightSampleWithin = 2 * time.Hour
)

// sampledPoW verifies the PoW of the shares it picked and takes the rest on trust.
type sampledPoW struct {
	chain.PoWHasher
	pick map[int]bool
}

func (s sampledPoW) Checks(i int) bool { return s.pick[i] }

// newSampledPoW picks k of n shares at random. The pick is the node's own: a miner cannot know
// which of its shares a light node will look at.
func newSampledPoW(h chain.PoWHasher, n, k int) sampledPoW {
	pick := make(map[int]bool, min(n, k))
	for _, i := range rand.Perm(n)[:min(n, k)] {
		pick[i] = true
	}
	return sampledPoW{h, pick}
}

// prefetchSettlement computes the PoW of a block's shares the pool does not have, on every hasher
// of the epoch, before CheckSettlement walks them one by one: a block is applied under applyMu,
// and with its shares hashed in a row a settlement of a thousand unknown shares took seconds on
// one core while everything else waited. The results go into a map for this block only (a
// settlement can hold more shares than the recent results keep); CheckSettlement then reads them
// and still decides everything, the PoW included — a hash that failed here is computed again
// there and its error reported as before.
//
// The work is bounded the way the check itself is: a block reaches this only with a valid header
// PoW, and a settlement it could make up cost the node the same hashes in a row before.
func (n *Node) prefetchSettlement(b *chain.Block, v *chain.SettlementView, pow chain.PoWHasher) chain.PoWHasher {
	threads := n.epochs.threads
	if threads <= 1 {
		return pow // -pow-threads 1: the check as it was
	}
	headers, err := b.Settlement.Headers(v)
	if err != nil {
		return pow // CheckSettlement reports it
	}
	var missing []*chain.Header
	for _, h := range headers {
		if !n.shares.Has(h.ID()) {
			missing = append(missing, h)
		}
	}
	if len(missing) < 2 {
		return pow
	}
	began := time.Now()
	found := make(map[[32]byte][32]byte, len(missing))
	var mu sync.Mutex
	var wg sync.WaitGroup
	next := make(chan *chain.Header)
	for range min(threads, len(missing)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for h := range next {
				if hash, err := pow.PoWHash(h); err == nil {
					mu.Lock()
					found[h.ID()] = hash
					mu.Unlock()
				}
			}
		}()
	}
	for _, h := range missing {
		next <- h
	}
	close(next)
	wg.Wait()
	took := time.Since(began)
	n.stats.prefetched(len(missing), took)
	if took > time.Second {
		id := b.Header.ID()
		log.Printf("settlement of %x: %d shares the pool did not have hashed ahead in %v on %d threads",
			id[:6], len(missing), took.Round(time.Millisecond), min(threads, len(missing)))
	}
	return prefetchedPoW{found, pow}
}

// prefetchedPoW answers from the hashes prefetchSettlement computed, and asks `rest` for any other.
type prefetchedPoW struct {
	found map[[32]byte][32]byte
	rest  chain.PoWHasher
}

func (p prefetchedPoW) PoWHash(h *chain.Header) ([32]byte, error) {
	if hash, ok := p.found[h.ID()]; ok {
		return hash, nil
	}
	return p.rest.PoWHash(h)
}
