package wallet

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func payloadVersionOf(t *testing.T, w *Wallet) int {
	t.Helper()
	w.mu.Lock()
	plain, err := w.marshalPayload()
	w.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(plain, &p); err != nil {
		t.Fatal(err)
	}
	return p.Version
}

func TestPassphraseWallet(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "with")
	w, m, err := CreateWithPassphrase(path, "password", "correct horse", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	a1, _ := w.NewAddress("")
	if !w.HasPassphrase() {
		t.Fatal("HasPassphrase is false for a wallet with a passphrase")
	}
	if v := payloadVersionOf(t, w); v != payloadVersionPassphrase {
		t.Fatalf("payload version %d, want %d", v, payloadVersionPassphrase)
	}
	w.Close()

	// Reopening keeps the passphrase: the same address, not the one of the bare words.
	w2, err := Open(path, "password", params)
	if err != nil {
		t.Fatal(err)
	}
	if got := w2.Addresses(); len(got) != 1 || got[0].Address != a1 || !w2.HasPassphrase() {
		t.Fatalf("after reopening: %+v, passphrase %v", got, w2.HasPassphrase())
	}
	w2.Close()

	// The words with the same passphrase restore the wallet …
	r1, err := RestoreWithPassphrase(filepath.Join(dir, "r1"), "x", m, "correct horse", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r1.Close()
	if a, _ := r1.NewAddress(""); a != a1 {
		t.Fatalf("restore with the passphrase gave %s, want %s", a, a1)
	}
	// … the words alone, or with another passphrase, are a different wallet.
	r2, err := Restore(filepath.Join(dir, "r2"), "x", m, params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r2.Close()
	if a, _ := r2.NewAddress(""); a == a1 {
		t.Fatal("the words without the passphrase gave the same address")
	}
	if r2.HasPassphrase() || payloadVersionOf(t, r2) != payloadVersion {
		t.Fatal("a wallet without a passphrase must stay payload version 1")
	}
	r3, err := RestoreWithPassphrase(filepath.Join(dir, "r3"), "x", m, "correct horsE", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r3.Close()
	if a, _ := r3.NewAddress(""); a == a1 {
		t.Fatal("another passphrase gave the same address")
	}
}

// An empty passphrase is exactly the old wallet: the same keys as Create/Restore.
func TestEmptyPassphraseIsTheOldWallet(t *testing.T) {
	dir := t.TempDir()
	w, m, err := Create(filepath.Join(dir, "a"), "password", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	a1, _ := w.NewAddress("")
	r, err := RestoreWithPassphrase(filepath.Join(dir, "b"), "x", m, "", params, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if a, _ := r.NewAddress(""); a != a1 {
		t.Fatalf("empty passphrase gave %s, want %s", a, a1)
	}
}

func TestPassphraseRejected(t *testing.T) {
	for _, c := range []struct {
		pass string
		want error
	}{
		{"hesloá", ErrPassphraseChars},
		{"tab\there", ErrPassphraseChars},
		{" lead", ErrPassphraseSpace},
		{"trail ", ErrPassphraseSpace},
	} {
		_, _, err := CreateWithPassphrase(filepath.Join(t.TempDir(), "w"), "password", c.pass, params, 0)
		if !errors.Is(err, c.want) {
			t.Errorf("%q: %v, want %v", c.pass, err, c.want)
		}
	}
	if err := CheckPassphrase("Inner spaces are fine, and punctuation!"); err != nil {
		t.Fatal(err)
	}
}

// A payload that says version 1 but carries a passphrase (or 2 without one) is not ours.
func TestPayloadVersionMustMatchPassphrase(t *testing.T) {
	w, _ := testWallet(t)
	w.mu.Lock()
	plain, _ := w.marshalPayload()
	w.mu.Unlock()
	var p map[string]any
	if err := json.Unmarshal(plain, &p); err != nil {
		t.Fatal(err)
	}
	p["version"] = payloadVersionPassphrase
	bad, _ := json.Marshal(p)
	if err := newWallet("", params, nil).loadPayload(bad); !errors.Is(err, ErrFileVersion) {
		t.Fatalf("version 2 without a passphrase: %v", err)
	}
	p["version"], p["passphrase"] = payloadVersion, "x"
	bad, _ = json.Marshal(p)
	if err := newWallet("", params, nil).loadPayload(bad); !errors.Is(err, ErrFileVersion) {
		t.Fatalf("version 1 with a passphrase: %v", err)
	}
}
