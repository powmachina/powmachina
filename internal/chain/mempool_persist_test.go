package chain

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

// Dumping and loading: after a restart the pool has to hold the same thing it held before.
func TestMempoolDumpLoadRoundTrip(t *testing.T) {
	m, u, sk, pk, op, coin := poolSetup(t)
	parent := signedSpend(t, sk, op, coin, []TxOut{{Value: 900_000, Script: pk}})
	if _, err := m.Accept(parent, u, 10); err != nil {
		t.Fatal(err)
	}
	// A child, so the order is exercised too: on loading the parent has to pass first, otherwise the
	// child would look like an orphan and the whole chain would be lost.
	pid := parent.TxID()
	childCoin := Coin{Value: 900_000, Script: pk, Height: 10}
	child := signedSpend(t, sk, Outpoint{TxID: pid, Index: 0}, childCoin,
		[]TxOut{{Value: 800_000, Script: pk}})
	if _, err := m.Accept(child, u, 10); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	count, err := m.Dump(&buf)
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("%d transactions written, expected 2", count)
	}

	fresh := NewMempool(RegTest)
	loaded, dropped, err := fresh.Load(bytes.NewReader(buf.Bytes()), u, 10, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if loaded != 2 || dropped != 0 {
		t.Fatalf("%d loaded, %d dropped — expected 2 and 0", loaded, dropped)
	}
	for _, want := range [][32]byte{pid, child.TxID()} {
		if _, ok := fresh.Get(want); !ok {
			t.Errorf("the transaction %x was not found in the pool after loading", want[:6])
		}
	}
	if fresh.Bytes() != m.Bytes() {
		t.Errorf("the pool size %d != %d", fresh.Bytes(), m.Bytes())
	}
}

// A chain of transactions accepted within one second. The dump keeps the time only to the
// second, so after the first restart they all carry the same time and the next dump puts them in
// txid order — children before parents. Every one of them has to survive two restarts.
func TestMempoolDumpLoadChainSameSecond(t *testing.T) {
	const n = 25
	m, u, sk, pk, op, coin := poolSetup(t)
	value := coin.Value
	ids := make([][32]byte, 0, n)
	for i := 0; i < n; i++ {
		value -= 10_000
		tx := signedSpend(t, sk, op, coin, []TxOut{{Value: value, Script: pk}})
		if _, err := m.Accept(tx, u, 10); err != nil {
			t.Fatalf("tx %d: %v", i, err)
		}
		id := tx.TxID()
		ids = append(ids, id)
		op = Outpoint{TxID: id, Index: 0}
		coin = Coin{Value: value, Script: pk, Height: 10}
	}
	same := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, id := range ids {
		e, _ := m.Get(id)
		e.Added = same
	}

	pool := m
	for restart := 1; restart <= 2; restart++ {
		var buf bytes.Buffer
		if _, err := pool.Dump(&buf); err != nil {
			t.Fatal(err)
		}
		fresh := NewMempool(RegTest)
		loaded, dropped, err := fresh.Load(bytes.NewReader(buf.Bytes()), u, 10, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if loaded != n || dropped != 0 {
			t.Fatalf("restart %d: %d loaded, %d dropped — expected %d and 0", restart, loaded, dropped, n)
		}
		pool = fresh
	}
	for i, id := range ids {
		if _, ok := pool.Get(id); !ok {
			t.Errorf("tx %d (%x) is missing after two restarts", i, id[:6])
		}
	}
}

// A child whose parent is not in the file nor in the chain is dropped, and counted as dropped.
func TestMempoolLoadDropsChildWithoutParent(t *testing.T) {
	m, u, sk, pk, op, coin := poolSetup(t)
	parent := signedSpend(t, sk, op, coin, []TxOut{{Value: 900_000, Script: pk}})
	if _, err := m.Accept(parent, u, 10); err != nil {
		t.Fatal(err)
	}
	child := signedSpend(t, sk, Outpoint{TxID: parent.TxID(), Index: 0},
		Coin{Value: 900_000, Script: pk, Height: 10}, []TxOut{{Value: 800_000, Script: pk}})
	if _, err := m.Accept(child, u, 10); err != nil {
		t.Fatal(err)
	}
	// Only the child goes into the file.
	only := NewMempool(RegTest)
	only.entries[child.TxID()] = &MempoolEntry{Tx: child, TxID: child.TxID(), Added: time.Now()}
	var buf bytes.Buffer
	if _, err := only.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	fresh := NewMempool(RegTest)
	loaded, dropped, err := fresh.Load(bytes.NewReader(buf.Bytes()), u, 10, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if loaded != 0 || dropped != 1 || fresh.Len() != 0 {
		t.Fatalf("%d loaded, %d dropped, %d in the pool — expected 0, 1, 0", loaded, dropped, fresh.Len())
	}
}

// The time of acceptance has to be carried over. If a restart made it young again, a transaction
// would stay in the pool forever: expiry would be counted from scratch at every restart.
func TestMempoolLoadKeepsAddedTime(t *testing.T) {
	m, u, sk, pk, op, coin := poolSetup(t)
	tx := signedSpend(t, sk, op, coin, []TxOut{{Value: 900_000, Script: pk}})
	e, err := m.Accept(tx, u, 10)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * time.Hour).Truncate(time.Second)
	e.Added = old

	var buf bytes.Buffer
	if _, err := m.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	fresh := NewMempool(RegTest)
	if _, _, err := fresh.Load(bytes.NewReader(buf.Bytes()), u, 10, time.Now()); err != nil {
		t.Fatal(err)
	}
	got, ok := fresh.Get(tx.TxID())
	if !ok {
		t.Fatal("the transaction was not loaded")
	}
	if !got.Added.Equal(old) {
		t.Fatalf("the time of acceptance is %v, expected %v", got.Added, old)
	}
}

// A transaction that sat in the file longer than MempoolExpiry is not loaded.
func TestMempoolLoadDropsExpired(t *testing.T) {
	m, u, sk, pk, op, coin := poolSetup(t)
	tx := signedSpend(t, sk, op, coin, []TxOut{{Value: 900_000, Script: pk}})
	e, err := m.Accept(tx, u, 10)
	if err != nil {
		t.Fatal(err)
	}
	e.Added = time.Now().Add(-MempoolExpiry - time.Hour)

	var buf bytes.Buffer
	if _, err := m.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	fresh := NewMempool(RegTest)
	loaded, dropped, err := fresh.Load(bytes.NewReader(buf.Bytes()), u, 10, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if loaded != 0 || dropped != 1 {
		t.Fatalf("%d loaded, %d dropped — expected 0 and 1", loaded, dropped)
	}
}

// The file is input like any other: a transaction in it gets no privilege. The signature is
// verified again, so a planted transaction does not get into the pool.
func TestMempoolLoadVerifiesSignatures(t *testing.T) {
	m, u, sk, pk, op, coin := poolSetup(t)
	tx := signedSpend(t, sk, op, coin, []TxOut{{Value: 900_000, Script: pk}})
	if _, err := m.Accept(tx, u, 10); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := m.Dump(&buf); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()

	// Flip one byte of the signature (it is at the end of the transaction, in the witness).
	raw[len(raw)-1] ^= 0xFF

	fresh := NewMempool(RegTest)
	loaded, dropped, err := fresh.Load(bytes.NewReader(raw), u, 10, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if loaded != 0 || dropped != 1 {
		t.Fatalf("a planted transaction passed: %d loaded, %d dropped", loaded, dropped)
	}
}

func TestMempoolLoadRejectsGarbage(t *testing.T) {
	_, u, _, _, _, _ := poolSetup(t)
	for name, raw := range map[string][]byte{
		"empty":         {},
		"foreign magic": []byte("XXXXXXXX\x00\x00\x00\x00"),
		"short":         append([]byte("POWMMP01"), 1, 0, 0, 0),
	} {
		fresh := NewMempool(RegTest)
		if _, _, err := fresh.Load(bytes.NewReader(raw), u, 10, time.Now()); !errors.Is(err, ErrMempoolDumpFormat) {
			t.Errorf("%s: expected ErrMempoolDumpFormat, got %v", name, err)
		}
		if fresh.Len() != 0 {
			t.Errorf("%s: the pool should be empty, it holds %d", name, fresh.Len())
		}
	}
}

// A header reporting a nonsensical count must not cause an allocation — not even an attempt to read.
func TestMempoolLoadRejectsAbsurdCount(t *testing.T) {
	_, u, _, _, _, _ := poolSetup(t)
	raw := append([]byte("POWMMP01"), 0xFF, 0xFF, 0xFF, 0xFF)
	fresh := NewMempool(RegTest)
	if _, _, err := fresh.Load(bytes.NewReader(raw), u, 10, time.Now()); !errors.Is(err, ErrMempoolDumpFormat) {
		t.Fatalf("expected ErrMempoolDumpFormat, got %v", err)
	}
}

// Expiry takes the descendants too: a child without its parent is invalid.
func TestMempoolExpireTakesDescendants(t *testing.T) {
	m, u, sk, pk, op, coin := poolSetup(t)
	parent := signedSpend(t, sk, op, coin, []TxOut{{Value: 900_000, Script: pk}})
	pe, err := m.Accept(parent, u, 10)
	if err != nil {
		t.Fatal(err)
	}
	pid := parent.TxID()
	child := signedSpend(t, sk, Outpoint{TxID: pid, Index: 0},
		Coin{Value: 900_000, Script: pk, Height: 10}, []TxOut{{Value: 800_000, Script: pk}})
	if _, err := m.Accept(child, u, 10); err != nil {
		t.Fatal(err)
	}
	// Only the parent is old; the child has to leave with it.
	pe.Added = time.Now().Add(-MempoolExpiry - time.Minute)

	if dropped := m.ExpireBefore(time.Now().Add(-MempoolExpiry)); dropped != 2 {
		t.Fatalf("%d removed, expected 2 (the parent and the child)", dropped)
	}
	if m.Len() != 0 || m.Bytes() != 0 {
		t.Fatalf("the pool is not empty: %d transactions, %d bytes", m.Len(), m.Bytes())
	}
}
