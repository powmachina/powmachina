// Package work is the job for a miner: the header without a nonce, the target and the lane — and, when
// the coinbase is assembled by whoever produced the job (a miner solo against a node, the stratum server
// in a node), the block's transactions too. One piece of code for both sides, so a block from a miner
// and a block from stratum are assembled the same way.
package work

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// Template is a block template from gettemplate.
type Template struct {
	Height    uint64 `json:"height"`
	Lane      string `json:"lane"`
	Bits      string `json:"bits"`
	PrevBlock string `json:"prev_block"`
	MinTime   uint32 `json:"min_time"`
	// Version is the header version the node wants on the block (the fork signal bits). A node
	// that does not send it gets the base version.
	Version uint32   `json:"version"`
	Fees    int64    `json:"fees"`
	Txs     []string `json:"txs"`
	// FinalityKey is the node's finality key (hex), carried in the share commitment so that the
	// block gives the node a seat in the finality quorum (the finality spec). Empty = no key.
	FinalityKey string `json:"finality_key,omitempty"`
	// Settlement is the settlement body the block carries (hex, chain.Settlement): the shares it
	// pays. Empty = none.
	Settlement string `json:"settlement,omitempty"`
	// Payouts are the credits the coinbase pays after the dev fee, in this order — the front of
	// the payout queue (the Sharepool spec §5.2). A coinbase that pays anything else is invalid.
	Payouts []Payout `json:"payouts,omitempty"`
	// CreditRoot is the root of the credit state the block builds on (hex), which the coinbase
	// commits to.
	CreditRoot string `json:"credit_root"`
	// TakesShares: the node takes shares through submitshare (BuildShares).
	TakesShares bool `json:"takes_shares"`
	// NoBlock: the lane may not have the next block (the rotation rule) — the job is for
	// Sharepool shares only, and a hash that meets the block's target is a share too.
	NoBlock bool `json:"no_block,omitempty"`
}

// Payout is one output of the coinbase's payouts.
type Payout struct {
	Value  int64  `json:"value"`
	Script string `json:"script"` // the payout program, hex
}

// coinbasePayouts reads a template's payouts and credit root.
func coinbasePayouts(t *Template) ([]chain.TxOut, [32]byte, error) {
	var root [32]byte
	raw, err := hex.DecodeString(t.CreditRoot)
	if err != nil || len(raw) != 32 {
		return nil, root, errors.New("work: template has an invalid credit_root")
	}
	copy(root[:], raw)
	outs := make([]chain.TxOut, len(t.Payouts))
	for i, p := range t.Payouts {
		script, err := hex.DecodeString(p.Script)
		if err != nil || len(script) != 32 || p.Value <= 0 {
			return nil, root, fmt.Errorf("work: template payout %d is invalid", i)
		}
		outs[i] = chain.TxOut{Value: p.Value, ScriptVersion: chain.ScriptVersionBasic, Script: script}
	}
	return outs, root, nil
}

// Job is work for a miner.
type Job struct {
	ID     string // the job's identifier (stratum); empty when mining solo
	Lane   mh.Lane
	Height uint64
	Epoch  uint64
	Target [32]byte             // what the miner is looking for: the block's target, or an easier share target
	PoW    [mh.HeaderBytes]byte // the header without a nonce — the PoW input

	// Only when the job was produced by whoever assembles the block:
	Header      chain.Header
	Share       chain.ShareCommit
	BlockTarget [32]byte
	// BodyRoot is what the header's merkle root commits to besides the share commitment.
	BodyRoot [32]byte
	// ShareTarget is the Sharepool target of the job's share weight (BuildShares). Target starts
	// as it; a stratum server sets its own on top.
	ShareTarget [32]byte
	// Shares: every hash that meets Target is a share of weight Share.Weight for submitshare,
	// and one that also meets BlockTarget is the block (BuildShares). Otherwise Target is the
	// block's.
	Shares bool
	// NoBlock: the lane may not have the next block (Template.NoBlock); every hit is a share.
	NoBlock bool

	// The block's body: what the template carries, shared with every other job of it, and this
	// job's extranonce, from which its coinbase is built again when a block is found. A stratum
	// server holds thousands of jobs of a few templates.
	base  *Prepared
	extra [32]byte
}

// Prepared is a template decoded once, for any number of jobs: a stratum server gives every device
// a job of its own on the same template. Nothing in it changes after Prepare, so jobs share it
// between goroutines.
type Prepared struct {
	// Template is the template without the parts decoded below (Txs, Settlement, Payouts).
	Template   Template
	PrevBlock  [32]byte
	Bits       uint32
	Target     [32]byte // the block's target
	params     chain.NetParams
	payouts    []chain.TxOut
	creditRoot [32]byte
	txs        []*chain.Tx // without the coinbase
	settlement chain.Settlement
}

// ErrChainAhead: the chain's time is ahead of the clock by more than the node allows — it would refuse the block.
var ErrChainAhead = errors.New("chain time is ahead of the clock — waiting")

// ErrSyncing: the node's tip is old and its peers report a longer chain, or the tip sits below the
// finalized block — it is still catching up and has no work until it gets there.
var ErrSyncing = errors.New("the node is still syncing — no work until it reaches the tip")

// ErrTipNotApplied: the node has the new tip's header but not yet its body applied, so it has no
// work on that tip for a few moments. Whoever has a job on the block below keeps mining it —
// that is the last block the node verified — and takes a new one once the tip is applied.
var ErrTipNotApplied = errors.New("the state is not at the tip yet — no work until the tip is applied")

// ErrBlockBeside: a block found on the applied block while the tip's body was on its way. It is
// valid, stored and announced beside the tip, and becomes the tip only if the tip's body never comes.
// The node returns it together with its own "stale" error, so a miner that knows only that one still
// takes a new template; the stratum server tells the two apart, because this one is no failure.
var ErrBlockBeside = errors.New("valid and stored beside the tip; it becomes the tip only if the tip's body does not come")

// Prepare decodes a template and checks everything about it that does not depend on the job.
func Prepare(t *Template, params chain.NetParams) (*Prepared, error) {
	// A header carries its height in 32 bits. A template past that cannot become a block, and its
	// epoch is not one anything can be built for.
	if t.Height > math.MaxUint32 {
		return nil, fmt.Errorf("work: template height %d does not fit a header", t.Height)
	}
	p := &Prepared{Template: *t, params: params}
	p.Template.Txs, p.Template.Settlement, p.Template.Payouts = nil, "", nil
	var err error
	if p.Bits, err = ParseBits(t.Bits); err != nil {
		return nil, err
	}
	if p.Target, err = chain.CompactToTarget(p.Bits); err != nil {
		return nil, err
	}
	prev, err := hex.DecodeString(t.PrevBlock)
	if err != nil || len(prev) != 32 {
		return nil, errors.New("work: template has an invalid prev_block")
	}
	copy(p.PrevBlock[:], prev)
	if p.payouts, p.creditRoot, err = coinbasePayouts(t); err != nil {
		return nil, err
	}
	p.txs = make([]*chain.Tx, 0, len(t.Txs))
	for i, h := range t.Txs {
		raw, err := hex.DecodeString(h)
		if err != nil {
			return nil, fmt.Errorf("work: template transaction %d is not hex", i)
		}
		tx, used, err := chain.DeserializeTx(raw)
		if err != nil || used != len(raw) {
			return nil, fmt.Errorf("work: template transaction %d cannot be decoded", i)
		}
		p.txs = append(p.txs, tx)
	}
	if t.Settlement != "" {
		raw, err := hex.DecodeString(t.Settlement)
		if err != nil {
			return nil, errors.New("work: template settlement is not hex")
		}
		s, used, err := chain.DeserializeSettlement(raw)
		if err != nil || used != len(raw) {
			return nil, fmt.Errorf("work: template settlement cannot be decoded: %v", err)
		}
		p.settlement = *s
	}
	return p, nil
}

// blockTxs is the block's transaction list with the coinbase of the given extranonce. The coinbase
// is new at every call, the rest is the template's.
func (p *Prepared) blockTxs(extra [32]byte) []*chain.Tx {
	txs := make([]*chain.Tx, 0, 1+len(p.txs))
	txs = append(txs, chain.BuildCoinbase(p.Template.Height, p.payouts, extra, p.params))
	txs = append(txs, p.txs...)
	chain.SealCoinbase(txs, p.creditRoot)
	return txs
}

// Build assembles a job from a template: the coinbase to `payout` with a random extranonce (two jobs with
// the same address never hash the same thing), the transactions from the template, the share
// commitment, the merkle root, the header. The job looks for a block, the share of the heaviest
// weight.
func Build(t *Template, payout []byte, params chain.NetParams) (*Job, error) {
	if t.NoBlock {
		return nil, fmt.Errorf("work: lane %s may not have the next block (a template for shares only)", t.Lane)
	}
	p, err := Prepare(t, params)
	if err != nil {
		return nil, err
	}
	return p.build(payout, chain.MaxShareWeight, t.FinalityKey)
}

// BuildShares is Build for a miner that publishes its shares (the Sharepool spec §2.2): the share
// commitment carries `weight`, and the job's Target is the share target of that weight. A node that
// takes no shares (Template.TakesShares) gets a job that looks for the block alone.
func BuildShares(t *Template, payout []byte, weight uint8, params chain.NetParams) (*Job, error) {
	p, err := Prepare(t, params)
	if err != nil {
		return nil, err
	}
	return p.BuildShares(payout, weight, t.FinalityKey)
}

// BuildShares is BuildShares on a template already decoded; finalityKey (hex, empty = none) is the
// key the share commitment carries.
func (p *Prepared) BuildShares(payout []byte, weight uint8, finalityKey string) (*Job, error) {
	if !p.Template.TakesShares {
		if p.Template.NoBlock {
			return nil, fmt.Errorf("work: lane %s may not have the next block and the node takes no shares", p.Template.Lane)
		}
		return p.build(payout, chain.MaxShareWeight, finalityKey)
	}
	if weight > chain.MaxShareWeight {
		return nil, fmt.Errorf("work: share weight %d is above %d", weight, chain.MaxShareWeight)
	}
	j, err := p.build(payout, weight, finalityKey)
	if err != nil {
		return nil, err
	}
	if j.ShareTarget, err = chain.ShareTarget(j.Header.Bits, weight); err != nil {
		return nil, err
	}
	j.Target, j.Shares, j.NoBlock = j.ShareTarget, true, p.Template.NoBlock
	return j, nil
}

func (p *Prepared) build(payout []byte, weight uint8, finalityKey string) (*Job, error) {
	t := &p.Template
	// The payout is under the PoW (the share commitment), and a commitment carries the program of a
	// version 0 address: 32 B.
	if len(payout) != 32 {
		return nil, fmt.Errorf("work: the payout program is %d B, a version 0 address has 32", len(payout))
	}
	// A block with a time past the bound is refused by the node ("the time is too far in the future"). It
	// only happens when blocks come faster than the clock (regtest, a sharp rise in hashrate before a
	// retarget); 10 s of margin for a clock difference.
	if limit := time.Now().Add(p.params.FutureDrift(t.Height) - 10*time.Second).Unix(); int64(t.MinTime) > limit {
		return nil, ErrChainAhead
	}
	var commit chain.ShareCommit
	copy(commit.Payout[:], payout)
	commit.Weight = weight
	if finalityKey != "" {
		raw, err := hex.DecodeString(finalityKey)
		if err != nil || len(raw) != 32 {
			return nil, errors.New("work: template has an invalid finality_key")
		}
		copy(commit.FinalityKey[:], raw)
	}
	lane := mh.LaneC
	if t.Lane == "G" {
		lane = mh.LaneG
	}
	j := &Job{Lane: lane, Height: t.Height, Epoch: chain.EpochForHeight(t.Height), Target: p.Target,
		BlockTarget: p.Target, Share: commit, base: p}
	if _, err := rand.Read(j.extra[:]); err != nil {
		return nil, err
	}
	version := t.Version
	if version == 0 {
		version = chain.VersionBase
	}
	j.BodyRoot = chain.BodyRoot(p.blockTxs(j.extra), &p.settlement)
	j.Header = chain.Header{Version: version, Bits: p.Bits, Height: uint32(t.Height), Lane: lane,
		PrevBlock: p.PrevBlock, MerkleRoot: chain.ShareRoot(j.BodyRoot, &commit), Time: max(uint32(time.Now().Unix()), t.MinTime)}
	j.PoW = j.Header.PoWInput()
	return j, nil
}

// Block assembles the block with the nonce found (only for a job with its own coinbase).
func (j *Job) Block(nonce uint64) *chain.Block {
	h := j.Header
	h.Nonce = nonce
	return &chain.Block{Header: &h, Share: j.Share, Settlement: j.base.settlement, Txs: j.base.blockTxs(j.extra)}
}

// Coinbase is the coinbase of the job's block, nil for a job somebody else assembled.
func (j *Job) Coinbase() *chain.Tx {
	if j.base == nil {
		return nil
	}
	return j.base.blockTxs(j.extra)[0]
}

// ShareAt is the share the nonce found (only for a job with its own coinbase).
func (j *Job) ShareAt(nonce uint64) *chain.Share {
	h := j.Header
	h.Nonce = nonce
	return &chain.Share{Header: h, BodyRoot: j.BodyRoot, Commit: j.Share}
}

// ParseBits reads a compact target in hex ("1f00ffff").
func ParseBits(s string) (uint32, error) {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 4 {
		return 0, fmt.Errorf("work: invalid bits %q", s)
	}
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]), nil
}
