package wallet

import (
	"path/filepath"
	"testing"

	"powmachina/internal/chain"
)

// A payment the node refuses uses up no change address: whatever number of them goes before one that is
// taken, the wallet restored from the words shows the same balance.
func TestRefusedSendsUseUpNoChangeAddress(t *testing.T) {
	w, n := fundedWallet(t)
	m := w.Mnemonic()
	pay := []Payment{{To: [32]byte{1}, Amount: chain.POWM}}
	want := must(w.ChangeAddress())
	n.Reject = true
	for range changeLookahead + 50 {
		if _, _, err := w.Send(n, pay, 0); err == nil {
			t.Fatal("not refused")
		}
	}
	n.Reject = false
	if got := must(w.ChangeAddress()); got != want {
		t.Fatal("refused payments moved the change address")
	}
	if _, _, err := w.Send(n, pay, 0); err != nil {
		t.Fatal(err)
	}
	if got := must(w.ChangeAddress()); got == want {
		t.Fatal("a payment that was taken has to move the change address")
	}
	// A refusal after it does not take the used address back.
	next := must(w.ChangeAddress())
	n.Reject = true
	_, _, _ = w.Send(n, pay, 0)
	n.Reject = false
	if got := must(w.ChangeAddress()); got != next {
		t.Fatal("a refused payment gave back the address of a payment that was taken")
	}
	n.Mine(nil, nil)
	mustSync(t, w, n)
	r, err := Restore(filepath.Join(t.TempDir(), "r"), "x", m, params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustSync(t, r, n)
	if a, b := w.Balance(1).Spendable, r.Balance(1).Spendable; a != b {
		t.Fatalf("the wallet has %s, restored from its words %s", FormatAmount(a), FormatAmount(b))
	}
}

// A payment the node gave no answer about may be in the network: its change address stays used.
func TestAnUnknownOutcomeKeepsTheChangeAddress(t *testing.T) {
	w, n := fundedWallet(t)
	before := must(w.ChangeAddress())
	n.Silent = true
	if tx, _, err := w.Send(n, []Payment{{To: [32]byte{1}, Amount: chain.POWM}}, 0); tx == nil {
		t.Fatal(err)
	}
	if must(w.ChangeAddress()) == before {
		t.Fatal("the change address of a pending payment would be used twice")
	}
}

// A wallet from before the fix with a gap wider than the default comes back whole with a wider
// lookahead, and the setting survives a restart in the middle of the scan.
func TestLookaheadFindsCoinsBeyondAWideGap(t *testing.T) {
	w, n := fundedWallet(t)
	m := w.Mnemonic()
	w.mu.Lock()
	w.nextChange = changeLookahead + 500
	_ = w.extendLocked()
	w.mu.Unlock()
	if _, _, err := w.Send(n, []Payment{{To: [32]byte{1}, Amount: chain.POWM}}, 0); err != nil {
		t.Fatal(err)
	}
	n.Mine(nil, nil)
	mustSync(t, w, n)
	want := w.Balance(1).Spendable

	path := filepath.Join(t.TempDir(), "r")
	r, err := Restore(path, "x", m, params, 0)
	if err != nil {
		t.Fatal(err)
	}
	mustSync(t, r, n)
	if r.Balance(1).Spendable == want {
		t.Fatal("the gap is not wider than the default — the test tests nothing")
	}
	if err := r.SetLookahead(MaxLookahead + 1); err == nil {
		t.Fatal("a lookahead without a limit")
	}
	if err := r.SetLookahead(2000); err != nil {
		t.Fatal(err)
	}
	if err := r.Rescan(0); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if r, err = Open(path, "x", params); err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	mustSync(t, r, n)
	if got := r.Balance(1).Spendable; got != want {
		t.Fatalf("with a wider lookahead %s, expected %s", FormatAmount(got), FormatAmount(want))
	}
}
