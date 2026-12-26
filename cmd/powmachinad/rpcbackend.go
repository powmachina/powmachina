package main

import (
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	"powmachina/internal/address"
	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/rpc"
	"powmachina/internal/store"
	"powmachina/internal/work"
)

// Node implements rpc.Backend — RPC has no view of the state of its own, it only exposes the node's.

func (n *Node) Params() chain.NetParams { return n.params }

// NodeName is the label the operator chose at startup (-nodename). Empty if they chose none.
func (n *Node) NodeName() string { return n.nodeName }

func (n *Node) Tip() (*chain.Header, uint64, [32]byte) { return n.chain.Tip() }

func (n *Node) ChainWork() *big.Int { return n.chain.Work() }

// UTXOCount is counted once per applied tip (utxocount.go), not on every call.
func (n *Node) UTXOCount() int { return n.cachedCoinCount() }

func (n *Node) MempoolStats() (int, int) { return n.mempool.Len(), n.mempool.Bytes() }

func (n *Node) MempoolIDs() [][32]byte { return n.mempool.IDs() }

func (n *Node) Block(id [32]byte) (*chain.Block, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	b, err := n.store.Block(id)
	ok := err == nil
	return b, ok
}

func (n *Node) HeaderAt(height uint64) ([32]byte, bool) { return n.chain.BlockIDAt(height) }

// Header implements rpc.Backend: a verified header, even when its body has not arrived yet.
func (n *Node) Header(id [32]byte) (*chain.Header, bool) { return n.chain.HeaderByID(id) }

// TrustedWork says whether the chain meets the network's minimum chain work.
func (n *Node) TrustedWork() bool { return n.chain.TrustedWork() }

// Finality reports the highest finalized height, or "not finalized" when the network has no quorum (the finality spec).
func (n *Node) Finality() (uint64, [32]byte, bool) {
	if n.finality == nil {
		return 0, [32]byte{}, false
	}
	return n.finality.Finalized()
}

// liveSignerSpan is how many heights a key has to have signed one of to count as live: an hour, long
// enough for a slow signer to make it into the first two thirds at least once.
const liveSignerSpan = 120

// FinalityStatus implements rpc.Backend: the quorum of the block the network is signing now.
func (n *Node) FinalityStatus() rpc.FinalityStatus {
	if n.finality == nil {
		return rpc.FinalityStatus{}
	}
	st := rpc.FinalityStatus{Enabled: true, Window: n.params.FinalityWindow, Active: n.params.FinalityActive, Key: n.FinalityKey(),
		Caught: len(n.finality.Caught())}
	_, tip, _ := n.chain.Tip()
	if tip < chain.FinalityDepth {
		return st
	}
	st.PendingHeight = tip - chain.FinalityDepth
	id, ok := n.chain.BlockIDAt(st.PendingHeight)
	q := n.quorumAt(st.PendingHeight)
	if !ok || q == nil {
		return st
	}
	st.PendingBlock = id
	st.Members, st.Total, st.Largest = q.Members(), q.Total(), q.Largest()
	st.Signed = n.finality.Signed(st.PendingHeight, id, q)
	st.Live, st.LiveKnown = n.finality.LiveSigners(q, liveSignerSpan)
	if st.Key != nil {
		st.Own = q.Weight(*st.Key)
	}
	return st
}

// SubmitTx puts a transaction into the mempool and relays it to the network. The validation
// (including the signatures) is done by the mempool — RPC is not more trustworthy than a peer.
func (n *Node) SubmitTx(tx *chain.Tx) error {
	_, height, _ := n.chain.Tip()
	if _, err := n.mempool.Accept(tx, n.store, height+1); err != nil {
		return err
	}
	n.announce([]p2p.InvItem{{Type: p2p.InvTx, ID: tx.TxID()}}, "")
	return nil
}

func (n *Node) AllowedLanes() []mh.Lane { return n.chain.AllowedLanesNow(time.Now()) }

// SyncState is the sync state for the wallet: peers, an estimate of the target and the
// finished UTXO set.
//
// `bestKnown` is how far the chain reaches according to the peers this node chose — their median,
// not the highest any peer claims (Manager.NetworkHeight). It is a number from strangers, so it
// cannot be relied on when deciding about the chain — but without it progress cannot be
// expressed: the node knows its own tip, not the end. getinfo's `synced` is measured against it,
// which is why one peer must not be able to set it.
func (n *Node) SyncState() (int, uint64, uint64) {
	peers, _ := n.peers.PeerHeights()
	best := n.peers.NetworkHeight()
	var applied uint64
	if tip, err := n.store.Tip(); err == nil {
		applied = tip.Height
	}
	return peers, best, applied
}

// staleTipAge is how old the tip may be before a peer that reports more makes the node one that is
// catching up. With a block every 30 s and the rotation relief at 15 min, an hour without a block
// is a node that has fallen behind or a network that has stopped.
const staleTipAge = time.Hour

// behindTheNetwork says whether the node is still catching up: its tip is old and its peers report a
// longer chain. Work on such a tip is wasted — a block found on it loses to the chain the node has
// not downloaded yet, and its shares never settle.
//
// Both conditions, so a network that has stopped can start again: its tip is old too, but nobody
// reports more. The height comes from strangers, so it is the median of the peers the node chose
// (Manager.NetworkHeight): one peer that lies holds nothing back, whatever it claims.
func (n *Node) behindTheNetwork(now time.Time) bool {
	tip, height, _ := n.chain.Tip()
	if now.Sub(tip.Timestamp()) < staleTipAge {
		return false
	}
	return n.peers.NetworkHeight() > height
}

// HashrateSeries implements rpc.Backend.
func (n *Node) HashrateSeries(blocks, window, points int) chain.HashrateSeries {
	return n.chain.HashrateSeries(blocks, window, points)
}

// Generate mines blocks to an address. Regtest only — on mainnet and testnet it is the miner
// that mines and not the node, and RPC able to produce blocks has no business being there.
func (n *Node) Generate(count int, addr string) ([][32]byte, error) {
	if n.params.Magic != chain.RegTest.Magic {
		return nil, errors.New("generatetoaddress is regtest only")
	}
	n.genMu.Lock()
	defer n.genMu.Unlock()
	n.mu.Lock()
	prev := n.minerKey
	n.mu.Unlock()
	defer func() { n.mu.Lock(); n.minerKey = prev; n.mu.Unlock() }()
	if err := n.SetMinerAddress(addr); err != nil {
		return nil, err
	}
	_, start, _ := n.chain.Tip()
	if err := n.MineBlocks(count); err != nil {
		return nil, err
	}
	var ids [][32]byte
	for h := start + 1; h <= start+uint64(count); h++ {
		if id, ok := n.chain.BlockIDAt(h); ok {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// Template assembles a template for a miner or a pool.
//
// The whole thing runs under applyMu.RLock: the tip, the next difficulty and the selected
// transactions have to come from **one** state. Without it a template can catch the moment
// between "the block is applied" and "the mempool is cleaned", take a transaction the new tip
// has already confirmed, and the block the miner finds from it is rejected by the node —
// see the comment on Node.applyMu.
func (n *Node) Template(lane mh.Lane) (*rpc.Template, error) { return n.template(lane, false, false) }

// TemplateBelowTip is Template for a caller that can take work on the applied block while the tip's
// body is on its way (workParent): gettemplate with below_tip, which the miner from v1.0.3 sends.
// Plain gettemplate keeps answering ErrTipNotApplied then, because a miner from before v1.0.3 marks
// whatever template it gets as the job for the current tip and would not ask again for up to 20 s
// after the body came — hashing on the old block all that time.
func (n *Node) TemplateBelowTip(lane mh.Lane) (*rpc.Template, error) {
	return n.template(lane, false, true)
}

// template is Template; sharesOnly lets a lane the rotation rule blocks have a template all the
// same, marked NoBlock, when the node takes shares: a share does not depend on the rotation (it
// is work on its parent, and the Sharepool pays it), so the devices on the node's stratum port go
// on mining shares instead of standing still until the other lane's block. belowTip lets the
// template build on the applied block while the tip's body is missing (workParent).
func (n *Node) template(lane mh.Lane, sharesOnly, belowTip bool) (*rpc.Template, error) {
	n.applyMu.RLock()
	defer n.applyMu.RUnlock()
	if n.storeClosed {
		return nil, errNodeClosing
	}

	// The parent is read once, here, and everything below asks about **that** block by its id:
	// headers come in without applyMu, so "the tip" read a second time can already be another
	// block, and a job would pair one parent with another block's rotation or difficulty.
	//
	// Normally the parent is the tip. While the tip's body is on its way it is the last block the
	// node applied, if that is close enough below (workParent); `ready` is false when there is no
	// parent the state can build on, and the template then ends with ErrTipNotApplied — at the
	// same point it always did, so a lane the rotation blocks still says so first.
	tip, height, tipID := n.chain.Tip()
	parent, parentHeight, parentID, ready := n.workParent(tip, height, tipID, belowTip)
	allowed, err := n.chain.AllowedLanesOn(parentID, time.Now())
	if err != nil {
		return nil, err
	}
	ok := false
	for _, l := range allowed {
		if l == lane {
			ok = true
			break
		}
	}
	noBlock := false
	if !ok {
		if !sharesOnly || !n.epochs.isFull() {
			return nil, fmt.Errorf("lane %s is currently blocked by the rotation rule", lane)
		}
		noBlock = true
	}

	// No work is handed out on a chain that has not reached the checkpoints or the work the
	// network is known to have: it is either still being downloaded or it is not the network's.
	if !n.chain.Anchored() {
		return nil, errors.New("the chain is below the network's checkpoints — no work until it has synced")
	}
	if n.behindTheNetwork(time.Now()) {
		return nil, work.ErrSyncing
	}
	// A parent below the finalized block: the tip stepped down when a body was parked. A block
	// mined there is refused when it comes back — the only block the node takes at or below that
	// height is the one that leads to the finalized block — so the work would be thrown away.
	if n.finality != nil {
		if final, _, ok := n.finality.Finalized(); ok && parentHeight < final {
			return nil, work.ErrSyncing
		}
	}

	// Everything below — the credit payouts, the settlement's branch, the mempool — reads the
	// applied state, so the parent has to be the block the UTXO set stands on.
	if !ready {
		return nil, work.ErrTipNotApplied
	}
	bits, err := n.chain.NextBitsOn(parentID, lane)
	if err != nil {
		return nil, err
	}
	next := parentHeight + 1

	// The coinbase keeps its own cap; the rest of the block belongs to transactions.
	txs := n.mempool.Select(chain.MaxBlockBytes-chain.MaxCoinbaseBytes,
		chain.MaxBlockStorageMass-chain.CoinbaseStorageMassReserve)
	// The mempool accepts transactions for the block above the header tip (SubmitTx). The block we
	// are building may be lower than that — below the tip while its body is on its way, or back on a
	// tip that stepped down when a block was parked or found invalid and the pool was not revalidated.
	// In every one of those cases a transaction whose lock time, maturity or new-rule signature fits
	// only the higher height would make our own block invalid, so always drop what does not fit `next`.
	txs = n.fitForHeight(txs, next)
	ids := make([]string, 0, len(txs))
	raws := make([]string, 0, len(txs))
	var fees int64
	for _, tx := range txs {
		if e, found := n.mempool.Get(tx.TxID()); found {
			fees += e.Fee
		}
		id := tx.TxID()
		ids = append(ids, fmt.Sprintf("%x", id))
		raws = append(raws, fmt.Sprintf("%x", tx.Serialize()))
	}

	minTime, err := n.chain.MinTimeOn(parentID)
	if err != nil {
		return nil, err
	}
	if !n.params.Active(chain.ForkLaneDifficulty, next) && parent.Time >= minTime {
		minTime = parent.Time + 1
	}
	t := &rpc.Template{
		Height:    next,
		Lane:      lane.String(),
		Bits:      fmt.Sprintf("%08x", bits),
		PrevBlock: fmt.Sprintf("%x", parentID),
		MinTime:   minTime,
		Version:   n.params.BlockVersion(next),
		Subsidy:   chain.Subsidy(next),
		DevFee:    chain.DevFee(next),
		Fees:      fees,
		TxIDs:     ids,
		Txs:       raws,
		SizeLimit: chain.MaxBlockBytes - chain.MaxCoinbaseBytes,
	}
	if key := n.FinalityKey(); key != nil {
		t.FinalityKey = fmt.Sprintf("%x", key[:])
	}
	settlement, err := n.templateSettlement(parentID, parentHeight)
	if err != nil {
		return nil, err
	}
	if t.Shares = len(settlement.Shares); t.Shares > 0 {
		t.Settlement = fmt.Sprintf("%x", settlement.Serialize())
	}
	// The coinbase pays what the credit state of the parent owes (workParent made sure the
	// applied state is the parent's).
	payouts, err := chain.CreditPayouts(next, n.store)
	if err != nil {
		return nil, err
	}
	for _, o := range payouts {
		t.Payouts = append(t.Payouts, rpc.Payout{Value: o.Value, Script: fmt.Sprintf("%x", o.Script)})
	}
	root := n.store.CreditsRoot()
	t.CreditRoot = fmt.Sprintf("%x", root[:])
	t.TakesShares = n.epochs.isFull()
	t.NoBlock = noBlock
	return t, nil
}

// Work on the last applied block while the tip's body is on its way.
//
// When a block is found, its header usually travels faster than its body, and on mainnet launch
// day the body often took tens of seconds (a finder on v1.0.1 sending to a slow peer). Until it
// came the node had no template at all: a device that already had a job kept it, but one without
// a job — a miner that just logged in, a lane whose previous job had failed — was told "paused by
// server: the state is not at the tip yet" and stood still.
//
// The applied block is the last one the node verified, and everything a template needs is the
// state of exactly that block: the UTXO set and the credits (the store stands on it), the mempool
// (cleaned against it under applyMu), the settlement's branch and the difficulty, rotation and
// minimum time asked about it by id (HeaderChain.*On). So a template on it is built the same way
// as one on the tip, just one or two blocks lower; it is what every device with an older job is
// hashing on anyway. A block found there is valid: it is a sibling of the tip, or of a block
// below it, and it wins if the tip's body never comes and the tip is parked (bodysync.go).
//
// Only a small lag qualifies. Two blocks is a header that arrived with the next one right behind
// it; more than that is a node that is catching up, where ErrTipNotApplied stays the answer and
// nobody should be hashing on a block the network has left behind.
const workParentLag = 2

// workParent is the block a template builds on: the tip when its body is applied, otherwise — when
// belowTip allows it — the applied block while it qualifies (appliedStandIn). ready is false when
// neither can be built on. Called under applyMu (read or write).
func (n *Node) workParent(tip *chain.Header, height uint64, tipID [32]byte, belowTip bool) (*chain.Header, uint64, [32]byte, bool) {
	st, err := n.store.Tip()
	if err != nil {
		return tip, height, tipID, false
	}
	if st.ID == tipID {
		return tip, height, tipID, true
	}
	if !belowTip {
		return tip, height, tipID, false
	}
	if h, ok := n.appliedStandIn(st, height); ok {
		return h, st.Height, st.ID, true
	}
	return tip, height, tipID, false
}

// appliedStandIn returns the header of the applied block when it may stand in for a header tip at
// tipHeight whose body is missing. Every condition is one under which the applied state would not
// be a consistent base for the next block:
//
//   - the lag is 1..workParentLag (above: a node catching up; zero or negative: not this case);
//   - no reorg is half done: the UTXO set may already stand on the new branch while the mempool is
//     still the old branch's until settleMempool runs at the end of applying (n.reorged);
//   - the applied block is on the active branch — the tip builds on it, so work on it is a sibling
//     of the tip and not a block on a branch the node itself has left;
//   - no fork activates between the applied block's child and the block above the tip: the mempool
//     was checked against the rules of the latter (onBlockApplied revalidates only when the next
//     block's rules change), and a transaction valid there could be invalid lower down.
//
// What varies with the height without a fork — a lock time, a coinbase's maturity — is checked per
// transaction (fitForHeight). Called under applyMu.
func (n *Node) appliedStandIn(st store.Tip, tipHeight uint64) (*chain.Header, bool) {
	if st.Height >= tipHeight || tipHeight-st.Height > workParentLag {
		return nil, false
	}
	if n.reorged {
		return nil, false
	}
	if id, ok := n.chain.BlockIDAt(st.Height); !ok || id != st.ID {
		return nil, false
	}
	for h := st.Height + 2; h <= tipHeight+1; h++ {
		if n.params.RulesChangeAt(h) {
			return nil, false
		}
	}
	return n.chain.HeaderByID(st.ID)
}

// fitForHeight drops from a template's transactions those that cannot go into a block at `height`,
// and with them every one that spends their outputs.
//
// The mempool accepts a transaction for the block above the header tip (SubmitTx, the relay), so a
// lock time of that height, or a coinbase output that matures exactly there, is fine for it — and
// one or two blocks lower it is not: the block the miner finds would be invalid. Select returns
// parents before their children, so one pass sees every parent before anything that spends it.
func (n *Node) fitForHeight(txs []*chain.Tx, height uint64) []*chain.Tx {
	rules := n.params.At(height)
	dropped := make(map[[32]byte]bool)
	out := make([]*chain.Tx, 0, len(txs))
	for _, tx := range txs {
		fits := tx.CheckRules(rules) == nil
		for _, in := range tx.Inputs {
			if !fits {
				break
			}
			if dropped[in.PrevTxID] {
				fits = false
				break
			}
			coin, found := n.store.Get(chain.Outpoint{TxID: in.PrevTxID, Index: in.PrevIndex})
			if found && coin.Coinbase && height < coin.Height+chain.CoinbaseMaturity {
				fits = false
			}
		}
		if !fits {
			dropped[tx.TxID()] = true
			continue
		}
		out = append(out, tx)
	}
	return out
}

// Tx finds a transaction by txid. It needs the index on (-txindex); without it, it returns
// store.ErrNoTxIndex so the caller can tell a missing index from a missing transaction.
func (n *Node) Tx(txid [32]byte) (*chain.Tx, *chain.Block, uint32, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	loc, err := n.store.TxLocation(txid)
	if err != nil {
		return nil, nil, 0, err
	}
	blk, err := n.store.Block(loc.BlockID)
	if err != nil {
		return nil, nil, 0, err
	}
	if int(loc.Index) >= len(blk.Txs) {
		return nil, nil, 0, fmt.Errorf("the txindex points at transaction %d, the block has %d",
			loc.Index, len(blk.Txs))
	}
	return blk.Txs[loc.Index], blk, loc.Index, nil
}

// AddressOf translates an output script into a network address.
func (n *Node) AddressOf(scriptVersion uint8, script []byte) (string, error) {
	return address.Encode(n.params.Bech32HRP, scriptVersion, script)
}

// Address returns a summary of an address and its history. The address is first decoded into a
// script, which gives the index key — the index knows nothing about addresses, only scripts.
func (n *Node) Address(addr string, before uint64, limit int) (store.AddrSummary, []store.AddrEntry, error) {
	version, program, err := address.Decode(n.params.Bech32HRP, addr)
	if err != nil {
		return store.AddrSummary{}, nil, fmt.Errorf("invalid address: %w", err)
	}
	sk := store.ScriptKeyFor(version, program)

	n.mu.Lock()
	defer n.mu.Unlock()
	sum, err := n.store.AddrSummary(sk)
	if err != nil {
		return store.AddrSummary{}, nil, err
	}
	entries, err := n.store.AddrHistory(sk, before, limit)
	if err != nil {
		return store.AddrSummary{}, nil, err
	}
	return sum, entries, nil
}

// RichList returns the richest addresses and the total supply.
//
// The supply comes from the sum of the UTXO set, not from the emission curve: the curve says
// how much should have come into existence, the UTXO set says how much really exists. For a
// share of the rich list the latter is the right one.
//
// Both walks run under applyMu.RLock, so the list and the supply are of one applied tip. They used
// to run under n.mu, the lock of the connection table: for as long as the UTXO set took to read,
// nothing could be announced or relayed and no connection could come or go.
func (n *Node) RichList(limit int) ([]store.RichEntry, int64, error) {
	n.applyMu.RLock()
	defer n.applyMu.RUnlock()
	if n.storeClosed {
		return nil, 0, errNodeClosing
	}
	entries, err := n.store.RichList(limit)
	if err != nil {
		return nil, 0, err
	}
	var supply int64
	if err := n.store.ForEachCoin(func(_ chain.Outpoint, c chain.Coin) error {
		supply += c.Value
		return nil
	}); err != nil {
		return nil, 0, err
	}
	return entries, supply, nil
}

// Mined is how much the chain has created up to its applied tip: the sum of the block rewards
// (chain.Subsidy, the dev fee included) from height 1. The rich list's supply counts only coins;
// what the miners earned and the Sharepool has not paid out yet is a credit in the chain's state,
// not a coin, and about a day of emission sits there (the Sharepool spec §5.2). Mined minus the
// supply is that part, the pot included, so a rich list can say what share of everything mined
// an address holds and not only of what was paid out.
func (n *Node) Mined() (height uint64, mined int64, err error) {
	n.mu.Lock()
	tip, err := n.store.Tip()
	n.mu.Unlock()
	if err != nil {
		return 0, 0, err
	}
	return tip.Height, n.minedSum.through(tip.Height), nil
}

// DevFeeAddress is the address the dev fee is paid to (SPEC §2.1), so a rich list can name it.
func (n *Node) DevFeeAddress() string {
	if len(n.params.DevFeeKey) != 32 {
		return ""
	}
	a, err := address.Encode(n.params.Bech32HRP, chain.ScriptVersionBasic, n.params.DevFeeKey)
	if err != nil {
		return ""
	}
	return a
}

// minedCache keeps the last sum of the rewards, so a rich list does not add up the whole chain
// at every request: going up it adds the new blocks, after a reorg below it starts over.
type minedCache struct {
	mu     sync.Mutex
	height uint64
	sum    int64
}

func (c *minedCache) through(height uint64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if height < c.height {
		c.height, c.sum = 0, 0
	}
	for h := c.height + 1; h <= height; h++ {
		c.sum += chain.Subsidy(h)
	}
	c.height = height
	return c.sum
}

// LaneStats is the state of the individual lanes.
func (n *Node) LaneStats() chain.LaneStats { return n.chain.LaneStats() }

// ForkStatus implements rpc.Backend.
func (n *Node) ForkStatus() chain.ForkStatus {
	st := n.chain.ForkStatus()
	st.Network = append(n.genesisWarnings(), n.releaseWarnings()...)
	st.Network = append(st.Network, n.heldForkWarnings(st)...)
	return st
}

// heldForkWarnings keeps the loud unknown-fork warning once it has been raised.
//
// The warning is counted over the recent blocks of the chain the node follows. After the fork a
// node that does not know it is on its own branch, whose blocks do not carry the bit: a signal
// window later the warning would be gone, on the very node it was written for, and the node would
// report an abandoned chain as if nothing had happened. So a bit that reached the warning is
// remembered until the process ends — a restart with software that knows the fork clears it — and
// while the chain does not show it any more, the node says so itself.
func (n *Node) heldForkWarnings(st chain.ForkStatus) []chain.UpgradeWarning {
	live := map[chain.Fork]bool{}
	n.heldForksMu.Lock()
	defer n.heldForksMu.Unlock()
	for _, f := range st.UnknownForksWarned() {
		live[f] = true
		if n.heldForks == nil {
			n.heldForks = map[chain.Fork]bool{}
		}
		n.heldForks[f] = true
	}
	var out []chain.UpgradeWarning
	for f := chain.Fork(0); f < chain.MaxForks; f++ {
		if n.heldForks[f] && !live[f] {
			out = append(out, chain.HeldUnknownFork(f))
		}
	}
	return out
}

// Coin returns an unspent output if it still exists.
func (n *Node) Coin(op chain.Outpoint) (chain.Coin, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.store.Coin(op)
}
