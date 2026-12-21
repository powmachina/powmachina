package main

import (
	"errors"
	"fmt"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
	"powmachina/internal/stratum"
	"powmachina/internal/work"
)

// The node as the backend of the stratum server (-stratum): miners connect to the node and
// mine solo, every device with its own coinbase. the stratum spec.

// WorkTemplate implements stratum.Backend. The stratum server takes work below the tip (workParent):
// it pushes new jobs itself when the tip is applied (TipID, onBlockApplied), so a device never stays
// on the lower block longer than the body takes.
func (n *Node) WorkTemplate(lane mh.Lane) (*work.Template, error) {
	t, err := n.template(lane, true, true)
	if err != nil {
		return nil, err
	}
	payouts := make([]work.Payout, len(t.Payouts))
	for i, p := range t.Payouts {
		payouts[i] = work.Payout{Value: p.Value, Script: p.Script}
	}
	return &work.Template{Height: t.Height, Lane: t.Lane, Bits: t.Bits, PrevBlock: t.PrevBlock,
		MinTime: t.MinTime, Version: t.Version, Fees: t.Fees, Txs: t.Txs, FinalityKey: t.FinalityKey,
		Settlement: t.Settlement, Payouts: payouts, CreditRoot: t.CreditRoot, TakesShares: t.TakesShares,
		NoBlock: t.NoBlock}, nil
}

// TipID implements stratum.Backend: the tip the node has applied, which is the one its templates
// build on. The header tip runs ahead of it until the body comes; new jobs follow when the block
// is applied (onBlockApplied kicks the server).
func (n *Node) TipID() [32]byte {
	if st, err := n.store.Tip(); err == nil {
		return st.ID
	}
	_, _, id := n.chain.Tip()
	return id
}

// PoWHash implements stratum.Backend. The result is kept among the recent share hashes: a device's
// share that is a Sharepool share too comes back through SubmitStratumShare at once, and its
// CheckShare takes the hash from there instead of computing it a second time.
func (n *Node) PoWHash(h *chain.Header) ([32]byte, error) {
	return n.sharePoW.via(epochHasher{c: n.epochs}).PoWHash(h)
}

// SetStratum attaches a running stratum server (for getstratuminfo).
func (n *Node) SetStratum(s *stratum.Server) {
	n.mu.Lock()
	n.stratum = s
	n.mu.Unlock()
	n.stratumKick.Store(s)
	// Its watch loop and its connections build templates out of the store: Close stops the
	// server and waits for them before the store closes.
	n.stopOnClose(s.Close)
}

// ChecksEveryShare implements rpc.Backend: a node with the full DAG verifies every share.
func (n *Node) ChecksEveryShare() bool { return n.epochs.isFull() }

// StratumInfo implements rpc.Backend.
func (n *Node) StratumInfo() (any, error) {
	n.mu.Lock()
	s := n.stratum
	n.mu.Unlock()
	if s == nil {
		return nil, errors.New("stratum is off (start the node with -stratum)")
	}
	workers := s.Stats()
	var hc, hg float64
	for _, w := range workers {
		hc += w.HashrateC
		hg += w.HashrateG
	}
	return map[string]any{"workers": workers, "count": len(workers),
		"hashrate_c": fmt.Sprintf("%.0f", hc), "hashrate_g": fmt.Sprintf("%.0f", hg)}, nil
}

var _ stratum.Backend = (*Node)(nil)
