package wallet

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/wallet/wallettest"
)

// strict is a node that, like the real one, refuses what spends an output it does not know.
type strict struct {
	*wallettest.Node
	behind bool // it reports itself as not synced
}

func (s *strict) Synced() (bool, error) { return !s.behind, nil }

func (s *strict) Broadcast(tx *chain.Tx) error {
	have := make(map[chain.Outpoint]bool)
	add := func(t *chain.Tx) {
		for _, in := range t.Inputs {
			delete(have, chain.Outpoint{TxID: in.PrevTxID, Index: in.PrevIndex})
		}
		for i := range t.Outputs {
			have[chain.Outpoint{TxID: t.TxID(), Index: uint32(i)}] = true
		}
	}
	for _, b := range s.Chain {
		for _, t := range b.Txs {
			add(t)
		}
	}
	for _, t := range s.Pool {
		add(t)
	}
	for _, in := range tx.Inputs {
		if !have[chain.Outpoint{TxID: in.PrevTxID, Index: in.PrevIndex}] {
			return missingParent{}
		}
	}
	return s.Node.Broadcast(tx)
}

// anyAge makes the wallet offer every unconfirmed payment at once: the fake chain is dated in the future.
func anyAge(t *testing.T) {
	t.Helper()
	old := PendingGrace
	PendingGrace = -200_000 * time.Hour
	t.Cleanup(func() { PendingGrace = old })
}

// paidOut is a wallet with a payout of 80 confirmed ten times. It spent two coins: an old one and a
// deposit younger than the block `snap`.
func paidOut(t *testing.T) (w *Wallet, n *strict, tx *chain.Tx, snap int) {
	t.Helper()
	w, base := fundedWallet(t)
	n = &strict{Node: base}
	self := pubOf(t, w, must(w.NewAddress("")))
	snap = len(base.Chain)
	base.Mine(nil, []*chain.Tx{{Version: 1, Inputs: []chain.TxIn{{PrevTxID: [32]byte{9}}},
		Outputs: []chain.TxOut{{Value: 60 * chain.POWM, Script: self[:]}}}})
	mustSync(t, w, n)
	tx, _, err := w.Send(n, []Payment{{To: [32]byte{1}, Amount: 80 * chain.POWM}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for range 10 {
		base.Mine(nil, nil)
	}
	mustSync(t, w, n)
	anyAge(t)
	return w, n, tx, snap
}

// The node was put back to an older copy of its data. The wallet has to keep a confirmed payout: a
// caller that is told it does not exist pays again, from older coins, and both payments are valid.
func TestANodeBehindTheWalletChangesNothing(t *testing.T) {
	w, n, tx, snap := paidOut(t)
	before := w.Balance(1)
	full := n.Chain
	n.Chain = full[:snap]
	for range 3 {
		if _, err := w.Sync(n); !errors.Is(err, ErrNodeBehind) {
			t.Fatalf("sync with a node that is behind: %v", err)
		}
	}
	if v, ok := w.Transaction(tx.TxID()); !ok || v.Confirmations != 10 {
		t.Fatalf("a confirmed payout, seen while the node is behind: known %v, %+v", ok, v)
	}
	if b := w.Balance(1); b != before {
		t.Fatalf("the balance changed: %+v, before %+v", b, before)
	}
	n.Chain = full
	n.Mine(nil, nil)
	mustSync(t, w, n)
	if v, _ := w.Transaction(tx.TxID()); v.Confirmations != 11 || v.Raw == nil {
		t.Fatalf("after the node caught up: %+v", v)
	}
}

// headersOnly is a node whose tip is ahead of the block bodies it has.
type headersOnly struct {
	*strict
	tip *chain.Block
}

func (h headersOnly) Tip() (uint64, [32]byte, error) {
	return uint64(h.tip.Header.Height), h.tip.Header.ID(), nil
}

func TestANodeWithoutTheBodiesChangesNothing(t *testing.T) {
	w, n, tx, snap := paidOut(t)
	tip := n.Mine(nil, nil)
	n.Chain = n.Chain[:snap]
	if _, err := w.Sync(headersOnly{n, tip}); !errors.Is(err, ErrNodeBehind) {
		t.Fatalf("sync: %v", err)
	}
	if v, _ := w.Transaction(tx.TxID()); v.Confirmations != 10 {
		t.Fatalf("the payout: %+v", v)
	}
}

// A reorg is a reorg even onto a branch that is shorter (more work in fewer blocks), and the payout
// goes back among the unconfirmed ones and into the next block.
func TestAReorgOntoAShorterBranchRollsBack(t *testing.T) {
	w, n, tx, _ := paidOut(t)
	h := w.Status().Height
	n.Fork(int(h) - 4) // the payout's own block stays
	n.Mine(nil, []*chain.Tx{{Version: 1, Inputs: []chain.TxIn{{PrevTxID: [32]byte{8}}}}})
	res := mustSync(t, w, n)
	if res.RolledBack != 5 || w.Status().Height != h-4 {
		t.Fatalf("rolled back %d, height %d of %d", res.RolledBack, w.Status().Height, h)
	}
	if v, _ := w.Transaction(tx.TxID()); v.Confirmations != 6 {
		t.Fatalf("the payout: %+v", v)
	}
}

func TestAReorgPutsAPayoutBackAndSendsItAgain(t *testing.T) {
	w, n, tx, snap := paidOut(t)
	n.Fork(snap + 1) // the deposit stays, the payout's block goes
	n.Mine(nil, []*chain.Tx{{Version: 1, Inputs: []chain.TxIn{{PrevTxID: [32]byte{8}}}}})
	mustSync(t, w, n)
	if v, ok := w.Transaction(tx.TxID()); !ok || v.Confirmations != 0 {
		t.Fatalf("after the reorg: known %v, %+v", ok, v)
	}
	if n.Pool[tx.TxID()] == nil {
		t.Fatal("the payout was not sent again")
	}
	n.Mine(nil, nil)
	mustSync(t, w, n)
	if v, _ := w.Transaction(tx.TxID()); v.Confirmations != 1 {
		t.Fatalf("mined again: %+v", v)
	}
}

// A reorg took the payout's block and the deposit it spent. The refusal "an input is missing" is not
// enough to forget a payment that was confirmed once, also across a restart; it is let go when one of
// its coins went elsewhere, or when the chain is past what a reorg can reach.
func TestAPayoutThatWasConfirmedIsNotForgottenForAMissingInput(t *testing.T) {
	setup := func(t *testing.T) (*Wallet, *strict, *chain.Tx) {
		w, n, tx, snap := paidOut(t)
		n.Fork(snap)
		for range 3 {
			n.Mine(nil, []*chain.Tx{{Version: 1, Inputs: []chain.TxIn{{PrevTxID: [32]byte{8}}}}})
		}
		mustSync(t, w, n)
		if v, ok := w.Transaction(tx.TxID()); !ok || v.Confirmations != 0 {
			t.Fatalf("after the reorg: known %v, %+v", ok, v)
		}
		return w, n, tx
	}
	t.Run("restart", func(t *testing.T) {
		w, n, tx := setup(t)
		path := w.Path()
		w.Close()
		w, err := Open(path, "password", params)
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		mustSync(t, w, n)
		if _, ok := w.Transaction(tx.TxID()); !ok {
			t.Fatal("forgotten after a restart")
		}
	})
	t.Run("past the reorg limit", func(t *testing.T) {
		w, n, tx := setup(t)
		for range chain.ReorgLimit + 20 {
			n.Mine(nil, nil)
		}
		mustSync(t, w, n)
		if _, ok := w.Transaction(tx.TxID()); ok {
			t.Fatal("a payment that cannot come back holds its coins for ever")
		}
	})
	t.Run("its coin was spent", func(t *testing.T) {
		w, n, tx := setup(t)
		var other chain.TxIn // a coin of the payout that is still there, spent by somebody with the same words
		w.mu.Lock()
		for _, in := range tx.Inputs {
			if c, ok := w.coins[chain.Outpoint{TxID: in.PrevTxID, Index: in.PrevIndex}]; ok && c.Height != 0 {
				other = in
			}
		}
		w.mu.Unlock()
		if other == (chain.TxIn{}) {
			t.Fatal("the payout spent the deposit alone")
		}
		n.Mine(nil, []*chain.Tx{{Version: 1, Inputs: []chain.TxIn{other}}})
		mustSync(t, w, n)
		if _, ok := w.Transaction(tx.TxID()); ok {
			t.Fatal("a payment whose coin another transaction spent is still pending")
		}
	})
}

// While the node says it is not synced, a refusal proves nothing about a payment that never confirmed.
func TestNothingIsForgottenWhileTheNodeIsNotSynced(t *testing.T) {
	w, base := fundedWallet(t)
	n := &strict{Node: base, behind: true}
	tx, _, err := w.Send(n, []Payment{{To: [32]byte{1}, Amount: chain.POWM}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	anyAge(t)
	n.Pool = make(map[[32]byte]*chain.Tx)
	n.Reject = true
	mustSync(t, w, n)
	if _, ok := w.Transaction(tx.TxID()); !ok {
		t.Fatal("forgotten on the word of a node that is not synced")
	}
	n.behind = false
	mustSync(t, w, n)
	if _, ok := w.Transaction(tx.TxID()); ok {
		t.Fatal("a payment a synced node refuses for good is still pending")
	}
}

// A file with the fields of v1.0.5 loads in v1.0.4 and back: they are additions the older version skips.
func TestNewFieldsKeepTheFileVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "w")
	w, _, err := Create(path, "p", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	plain, err := w.marshalPayload()
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"lookahead", "was_at"} {
		if strings.Contains(string(plain), field) {
			t.Errorf("%s is written although it is not set", field)
		}
	}
	if !strings.Contains(string(plain), `"version":1,`) {
		t.Error("the content version changed: v1.0.4 would refuse the file")
	}
}
