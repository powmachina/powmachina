package finkey

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// clock is a clock the tests move by hand.
type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

const paceBlock = 30 * time.Second

var paceGenesis = time.Unix(1_800_000_000, 0)

// paced loads the key in dir with the limit on, at the clock c.
func paced(t *testing.T, dir string, c *clock) *Signer {
	t.Helper()
	s := load(t, dir)
	s.SetPace(paceGenesis, paceBlock, c.now)
	return s
}

func tooFar(s *Signer, h uint64) bool {
	_, err := s.Sign(h, [32]byte{byte(h), byte(h >> 8), 7})
	return errors.Is(err, ErrTooFar)
}

func mustSign(t *testing.T, s *Signer, h uint64) {
	t.Helper()
	if _, err := s.Sign(h, [32]byte{byte(h), byte(h >> 8), 7}); err != nil {
		t.Fatalf("height %d was not signed: %v", h, err)
	}
}

// A key that has signed nothing has only the clock against the genesis: twice the blocks the chain
// should have by now, and the margin. A height above is refused and leaves no record — a refused
// height must not become the last signed one.
func TestAKeyDoesNotSignPastWhatTheClockAllowsTheChain(t *testing.T) {
	dir := t.TempDir()
	c := &clock{paceGenesis.Add(1000 * paceBlock)}
	s := paced(t, dir, c)
	top := uint64(PaceFactor*1000 + PaceMargin)
	if !tooFar(s, ^uint64(0)) || !tooFar(s, top+1) {
		t.Fatal("a height the chain cannot have reached was signed")
	}
	if _, err := os.Stat(filepath.Join(dir, "finality.signed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused height left a record")
	}
	mustSign(t, s, top)
	// Without the limit — a node's key — the height is the chain's business alone.
	free := load(t, t.TempDir())
	if _, err := free.Sign(^uint64(0), [32]byte{1}); err != nil {
		t.Fatal(err)
	}
}

// Once the key has signed, the limit is counted from there, and signing at the limit does not move
// it: whoever names the heights gets the margin once, not once a signature.
func TestTheLimitDoesNotClimbWithWhatIsSigned(t *testing.T) {
	dir := t.TempDir()
	c := &clock{paceGenesis.Add(100_000 * paceBlock)}
	s := paced(t, dir, c)
	// The chain as it is: a block a block time, a few of them quicker.
	h := uint64(101_000)
	for i := 0; i < 500; i++ {
		mustSign(t, s, h)
		h++
		if i%7 != 0 {
			c.t = c.t.Add(paceBlock)
		}
	}
	h-- // the last height signed, one block time ago
	line := h + PaceFactor
	if !tooFar(s, line+PaceMargin+1) {
		t.Fatal("a height above the margin was signed")
	}
	mustSign(t, s, line+PaceMargin)
	// Again and again at the limit: it rises with the clock only.
	for i := 1; i <= 50; i++ {
		c.t = c.t.Add(paceBlock)
		top := line + PaceMargin + uint64(i)*PaceFactor
		if !tooFar(s, top+1) {
			t.Fatalf("round %d: the limit moved up with a signature", i)
		}
		mustSign(t, s, top)
	}
	// And the limit is in the record: a restart does not give the margin again.
	s = paced(t, dir, c)
	if !tooFar(s, line+PaceMargin+50*PaceFactor+1) {
		t.Fatal("after a restart the limit was higher")
	}
}

// A miner that was off for a week comes back to a chain a week of blocks higher — a little more,
// the chain runs ahead of its target — and signs it.
func TestAKeyAwayForAWeekSignsTheChainItComesBackTo(t *testing.T) {
	dir := t.TempDir()
	c := &clock{paceGenesis.Add(15_000 * paceBlock)}
	s := paced(t, dir, c)
	mustSign(t, s, 15_900)
	c.t = c.t.Add(paceBlock)
	mustSign(t, s, 15_901)

	week := uint64(7 * 24 * time.Hour / paceBlock)
	c.t = c.t.Add(7 * 24 * time.Hour)
	s = paced(t, dir, c)
	back := 15_901 + week + week*7/100
	mustSign(t, s, back)
	// The point came down to the chain again: the week's slack is gone with the first signature.
	if !tooFar(s, back+PaceMargin+1) {
		t.Fatal("the slack of the week away was still there after a signature")
	}
}

// A clock set back to before the last signature tells nothing about the time since; the key then
// signs from its last height on, within the margin, and goes on from there.
func TestAClockSetBackDoesNotStopTheKey(t *testing.T) {
	dir := t.TempDir()
	c := &clock{paceGenesis.Add(50_000 * paceBlock)}
	s := paced(t, dir, c)
	mustSign(t, s, 50_100)
	c.t = c.t.Add(-36 * time.Hour)
	if !tooFar(s, 50_100+PaceMargin+1) {
		t.Fatal("a height above the margin was signed")
	}
	for i := uint64(1); i <= 2000; i++ {
		c.t = c.t.Add(paceBlock)
		mustSign(t, s, 50_100+i)
	}
}

// A record written before the limit existed has no point to count from. The key takes its height as
// before, is held by the genesis alone until it signs, and writes the point with that signature.
func TestARecordWithoutAPointGetsOneWithTheNextSignature(t *testing.T) {
	dir := t.TempDir()
	load(t, dir) // makes the key
	old, _ := json.Marshal(map[string]any{"height": 9000, "block": "00000000000000000000000000000000000000000000000000000000000000aa",
		"genesis": "0000000000000000000000000000000000000000000000000000000000000000"})
	if err := os.WriteFile(filepath.Join(dir, "finality.signed"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &clock{paceGenesis.Add(30_000 * paceBlock)}
	s := paced(t, dir, c)
	if _, err := s.Sign(8999, [32]byte{1}); !errors.Is(err, ErrRefused) {
		t.Fatal("the height of the old record was not kept")
	}
	// It was off since height 9 000: far more than the margin, and still signed.
	mustSign(t, s, 31_000)
	var rec struct {
		PaceHeight uint64 `json:"pace_height"`
		PaceTime   int64  `json:"pace_time"`
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "finality.signed"))
	if json.Unmarshal(raw, &rec) != nil || rec.PaceHeight != 31_000 || rec.PaceTime != c.t.Unix() {
		t.Fatalf("the record has no point: %s", raw)
	}
	if !tooFar(s, 31_000+PaceMargin+1) {
		t.Fatal("the limit was not counted from the signature")
	}
}
