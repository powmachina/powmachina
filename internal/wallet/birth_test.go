package wallet

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"powmachina/internal/chain"
	"powmachina/internal/wallet/wallettest"
)

// A reorg may put a new wallet's first payment into a block below the tip it was created at.
func TestAPaymentBelowTheTipAtCreationIsSeen(t *testing.T) {
	n := wallettest.NewNode()
	for range chain.ReorgLimit + 20 {
		n.Mine(nil, nil)
	}
	tip, _, _ := n.Tip()
	if b := NewBirth(tip); b != 20 {
		t.Fatalf("birth %d at tip %d", b, tip)
	}
	w, _, err := Create(filepath.Join(t.TempDir(), "w"), "p", params, NewBirth(tip))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	pk := pubOf(t, w, must(w.NewAddress("")))
	mustSync(t, w, n)
	n.Fork(int(tip) - 1)
	n.Mine(&pk, nil)
	for range 5 {
		n.Mine(nil, nil)
	}
	mustSync(t, w, n)
	if got := w.Balance(1).Immature; got != 40*chain.POWM {
		t.Fatalf("the payment below the birth: %d", got)
	}
}

// A birth above the chain (the node that gave it was wrong) must not leave the wallet blind.
func TestABirthAboveTheChainIsBroughtDown(t *testing.T) {
	n := wallettest.NewNode()
	w, _, err := Create(filepath.Join(t.TempDir(), "w"), "p", params, 4_000_000_000)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	pk := pubOf(t, w, must(w.NewAddress("")))
	n.Mine(&pk, nil)
	mustSync(t, w, n)
	if got := w.Balance(1).Immature; got != 40*chain.POWM {
		t.Fatalf("the wallet does not see its payment: %d", got)
	}
}

// A password change that could not be written has not happened, also for the saves after it.
func TestAFailedPasswordChangeKeepsTheOldPassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dir", "w")
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	w, _, err := Create(path, "old", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.path = filepath.Join(path, "not-a-directory") // a write that fails, whoever runs the test
	if err := w.ChangePassword("old", "new"); err == nil {
		t.Fatal("the save did not fail")
	}
	w.path = path
	if !w.CheckPassword("old") {
		t.Error("the wallet no longer takes the old password")
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, "new", params); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("the password that was refused opens the file: %v", err)
	}
	if w, err = Open(path, "old", params); err != nil {
		t.Fatal(err)
	}
	w.Close()
}

// A wallet opened through a link is written to the file behind it, and the link stays a link.
func TestALinkedWalletFileIsWrittenThrough(t *testing.T) {
	dir := t.TempDir()
	target, link := filepath.Join(dir, "vault"), filepath.Join(dir, "wallet.dat")
	w, _, err := Create(target, "p", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := os.Symlink("vault", link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("no right to make symbolic links")
		}
		t.Fatal(err)
	}
	if w, err = Open(link, "p", params); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(target, "p", params); !errors.Is(err, ErrLocked) {
		t.Errorf("the file and its link are open at once: %v", err)
	}
	a := must(w.NewAddress("x"))
	w.Close()
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the save replaced the link")
	}
	if w, err = Open(target, "p", params); err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if as := w.Addresses(); len(as) != 1 || as[0].Address != a {
		t.Errorf("the file behind the link is out of date: %+v", as)
	}
	if err := os.Symlink("missing", link+"2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Create(link+"2", "p", params, 0); !errors.Is(err, ErrExists) {
		t.Errorf("creating over a link to a missing file: %v", err)
	}
}
