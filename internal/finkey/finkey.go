// Package finkey is a finality key on disk: the Ed25519 key a miner signs finality checkpoints with
// (the finality spec) and the record of the last block it signed. The node holds one in its datadir;
// a miner on somebody else's stratum holds its own (the stratum spec, `attest`), so that the vote of
// its work stays with it and not with whoever runs the stratum.
package finkey

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"powmachina/internal/chain"
)

// Signer is a finality key and the record of the last block it signed.
type Signer struct {
	mu   sync.Mutex
	priv ed25519.PrivateKey
	// Pub is the public key, the one that goes into the share commitment.
	Pub [32]byte
	// genesisID is the chain the signatures are bound to (chain.AttestationMessage).
	genesisID [32]byte
	// path is where the last signed height is recorded; empty for a key in memory.
	path       string
	lastHeight uint64
	lastID     [32]byte
	signed     bool
	// pace, when set, is the limit on how far ahead the key signs (SetPace); nil = none.
	pace *pace
	// paceHeight and paceAt are the point the limit is measured from: a height the key signed and
	// when, by this machine's clock. paced says there is one.
	paceHeight uint64
	paceAt     int64
	paced      bool
	// RecordIgnored says why Load did not take the record of the last signed block ("" = it did,
	// or there was none). The caller logs it.
	RecordIgnored string
}

// New makes a signer of a key bound to the chain `genesisID` roots; recordPath "" keeps the record in
// memory only.
func New(priv ed25519.PrivateKey, genesisID [32]byte, recordPath string) *Signer {
	s := &Signer{priv: priv, genesisID: genesisID, path: recordPath}
	copy(s.Pub[:], priv.Public().(ed25519.PublicKey))
	return s
}

// Priv is the private key (for tests that need to sign by hand).
func (s *Signer) Priv() ed25519.PrivateKey { return s.priv }

// Load opens the key at keyPath, making one the first time (created reports that), and reads what
// it signed last from recordPath.
func Load(keyPath, recordPath string, genesisID [32]byte) (s *Signer, created bool, err error) {
	raw, err := os.ReadFile(keyPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		seed := make([]byte, ed25519.SeedSize)
		if _, err := rand.Read(seed); err != nil {
			return nil, false, err
		}
		if err := WriteFileSync(keyPath, []byte(hex.EncodeToString(seed)+"\n"), 0o600); err != nil {
			return nil, false, fmt.Errorf("the finality key cannot be written: %w", err)
		}
		raw, created = []byte(hex.EncodeToString(seed)), true
	case err != nil:
		return nil, false, fmt.Errorf("the finality key cannot be read: %w", err)
	}
	seed, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, false, fmt.Errorf("%s is not a finality key (64 hex characters)", keyPath)
	}
	s = New(ed25519.NewKeyFromSeed(seed), genesisID, recordPath)

	// What it signed last. Without this a restart after a deep reorg could sign a second block at
	// a height it already signed — the one thing a key must never do.
	//
	// The record names the chain it belongs to. A height means nothing on another chain: after a
	// testnet reset the heights start from zero again, and a record from the old chain made the key
	// refuse every height below the old tip — on 15 December 2026 almost half the quorum's weight sat
	// there mining and not signing for eight hours. A record without a chain was written before the
	// field existed, on a chain there is no way to tell, so it is not taken either.
	if raw, err := os.ReadFile(recordPath); err == nil {
		var rec struct {
			Height     uint64 `json:"height"`
			Block      string `json:"block"`
			Genesis    string `json:"genesis"`
			PaceHeight uint64 `json:"pace_height"`
			PaceTime   int64  `json:"pace_time"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, false, fmt.Errorf("%s: %w", recordPath, err)
		}
		id, err := hex.DecodeString(rec.Block)
		if err != nil || len(id) != 32 {
			return nil, false, fmt.Errorf("%s: the block is not an id", recordPath)
		}
		switch rec.Genesis {
		case hex.EncodeToString(genesisID[:]):
			s.lastHeight, s.signed = rec.Height, true
			copy(s.lastID[:], id)
			if rec.PaceTime > 0 {
				s.paceHeight, s.paceAt, s.paced = rec.PaceHeight, rec.PaceTime, true
			}
		case "":
			s.RecordIgnored = fmt.Sprintf("%s names no chain (an older version wrote it) — ignored, height %d is not a limit here",
				recordPath, rec.Height)
		default:
			s.RecordIgnored = fmt.Sprintf("%s is from another chain (genesis %.8s…) — ignored, height %d is not a limit here",
				recordPath, rec.Genesis, rec.Height)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, false, err
	}
	return s, created, nil
}

// ErrRefused: the key has signed another block at that height or anything above it.
var ErrRefused = errors.New("finality: the key already signed another block at that height or above")

// ErrTooFar: the height is further ahead than the chain can have come by this machine's clock.
var ErrTooFar = errors.New("finality: the height is further than the chain can have come")

const (
	// PaceFactor is how many times faster than its target block time a chain is allowed to have
	// run. The difficulty holds a chain near the target; a mainnet in its first week, with the
	// hashrate growing daily, was 6 % ahead of it.
	PaceFactor = 2
	// PaceMargin is how many blocks above that the key still signs: room for a burst of blocks and
	// for a clock that was set a few hours back (720 blocks are six hours at 30 s).
	PaceMargin = 720
)

// pace is what the limit is counted from: when the chain started, its target block time, the clock.
type pace struct {
	genesis time.Time
	block   time.Duration
	now     func() time.Time
}

// SetPace makes the key refuse a height the chain cannot have reached yet (ErrTooFar).
//
// It is for a key that signs what somebody else names — a miner's key on a stratum server
// (docs/STRATUM.md, `attest`). The key never signs below the last height it signed, so a height far
// ahead, signed once, silences it until the chain gets there. A node signs its own chain and sets
// none.
//
// Nothing the server says goes into the limit, only the clock: a chain that started at `genesis`
// with the block time `block` is taken to have at most PaceFactor blocks a block time since then,
// and as many since a height the key itself signed, plus PaceMargin. The second is the tight one —
// every signature of a height below the line moves the line down to it — and it holds across
// restarts, because the point it is counted from is in the record. A key that was away for a week
// finds the line two weeks of blocks higher and the chain one. now nil is time.Now.
//
// What is left to whoever names the heights: PaceMargin blocks ahead at once, and one block more
// for every block time the key goes on signing for them. A key that has signed nothing yet has
// only the limit from the genesis, which is as high again as the chain.
func (s *Signer) SetPace(genesis time.Time, block time.Duration, now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pace = &pace{genesis: genesis, block: block, now: now}
}

// steps is how many blocks the limit allows in d.
func (p *pace) steps(d time.Duration) uint64 {
	if d <= 0 || p.block <= 0 {
		return 0
	}
	return PaceFactor * uint64(d/p.block)
}

func satAdd(a, b uint64) uint64 {
	if a+b < a {
		return ^uint64(0)
	}
	return a + b
}

// ceilingLocked is the highest height the key signs at `now`. A clock behind the moment the point
// was taken says nothing about how long ago that was; the point is then the last signed height, now.
func (s *Signer) ceilingLocked(now time.Time) uint64 {
	top := satAdd(s.pace.steps(now.Sub(s.pace.genesis)), PaceMargin)
	if !s.paced {
		return top
	}
	if now.Unix() < s.paceAt {
		s.paceHeight, s.paceAt = s.lastHeight, now.Unix()
	}
	line := satAdd(s.paceHeight, s.pace.steps(now.Sub(time.Unix(s.paceAt, 0))))
	if c := satAdd(line, PaceMargin); c < top {
		top = c
	}
	return top
}

// Sign signs a block unless the key has signed another block at that height or anything above it,
// or the height is further ahead than SetPace allows.
//
// The record goes to disk before the signature exists: after a crash an attestation is missing,
// never a second one made. The same block again is signed again — Ed25519 is deterministic, so it
// is the same signature, and it is how finality catches up after the whole network restarted.
func (s *Signer) Sign(height uint64, id [32]byte) (chain.Attestation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signed && (height < s.lastHeight || height == s.lastHeight && id != s.lastID) {
		return chain.Attestation{}, ErrRefused
	}
	if !s.signed || height != s.lastHeight {
		paceHeight, paceAt, paced := s.paceHeight, s.paceAt, s.paced
		if s.pace != nil {
			now := s.pace.now()
			if top := s.ceilingLocked(now); height > top {
				return chain.Attestation{}, fmt.Errorf("%w (%d at most by this machine's clock)", ErrTooFar, top)
			}
			// The point moves only down: to a height below the line the old point allows by now.
			// One on the line or above it would move the limit up with every signature.
			paceHeight, paceAt = s.paceHeight, s.paceAt // ceilingLocked may have moved it
			if !paced || height < satAdd(paceHeight, s.pace.steps(now.Sub(time.Unix(paceAt, 0)))) {
				paceHeight, paceAt, paced = height, now.Unix(), true
			}
		}
		if s.path != "" {
			rec := map[string]any{"height": height, "block": hex.EncodeToString(id[:]),
				"genesis": hex.EncodeToString(s.genesisID[:])}
			if paced {
				rec["pace_height"], rec["pace_time"] = paceHeight, paceAt
			}
			raw, _ := json.Marshal(rec)
			if err := WriteFileSync(s.path, raw, 0o600); err != nil {
				return chain.Attestation{}, fmt.Errorf("finality: the signed height cannot be recorded, not signing: %w", err)
			}
		}
		s.lastHeight, s.lastID, s.signed = height, id, true
		s.paceHeight, s.paceAt, s.paced = paceHeight, paceAt, paced
	}
	return chain.Sign(s.priv, s.genesisID, height, id), nil
}

// WriteFileSync writes a file whole or not at all: a temporary file, fsync, rename, and an fsync of
// the directory.
//
// The rename is an entry in the directory, and a directory is written out on its own: without the
// last step a power loss right after can bring the old file back — for the signer that is the record
// of a lower signed height than the one it has already signed.
func WriteFileSync(path string, data []byte, perm os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// syncDir writes a directory out to the disk. Where a directory cannot be synced at all — Windows
// has no such call, some filesystems refuse it — that is not an error: there is nothing more to do
// there. A variable, so that the tests can see the call.
var syncDir = func(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}
