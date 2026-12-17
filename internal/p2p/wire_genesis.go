package p2p

import "errors"

// CmdGenesis tells a peer which chain this node stands on and which release it runs. It is sent
// once, right after the handshake.
//
// The version message cannot carry it: its length is checked exactly, so a longer one would be
// refused by every node released before this message existed, and they would lose all their
// peers. A message of its own is ignored by them instead (unknown messages are skipped).
//
// Why it exists: the testnet's genesis changes with every reset. Without it a node from before a
// reset shakes hands with the new network (the same magic), cannot use a single block from it and
// says nothing — its owner goes on mining a chain nobody else follows. With it the new nodes drop
// the old one, and a node that learns the network moved on can tell its owner to update.
const CmdGenesis Command = "genesis"

// MaxReleaseBytes bounds the release string — "v1.2.3" with room for a suffix, not room for data.
const MaxReleaseBytes = 32

var ErrBadGenesisMsg = errors.New("p2p: a corrupted genesis message")

// GenesisMsg is the content of CmdGenesis: 32 bytes of the genesis ID, one byte of length and the
// release (printable ASCII, may be empty for an unstamped build).
type GenesisMsg struct {
	ID      [32]byte
	Release string
}

func (g *GenesisMsg) Encode() ([]byte, error) {
	if len(g.Release) > MaxReleaseBytes || !printable(g.Release) {
		return nil, ErrBadGenesisMsg
	}
	out := make([]byte, 0, 33+len(g.Release))
	out = append(out, g.ID[:]...)
	out = append(out, byte(len(g.Release)))
	out = append(out, g.Release...)
	return out, nil
}

// DecodeGenesis reads the message from a foreign peer — untrusted bytes.
func DecodeGenesis(payload []byte) (*GenesisMsg, error) {
	if len(payload) < 33 {
		return nil, ErrBadGenesisMsg
	}
	n := int(payload[32])
	if n > MaxReleaseBytes || len(payload) != 33+n {
		return nil, ErrBadGenesisMsg
	}
	rel := string(payload[33:])
	if !printable(rel) {
		return nil, ErrBadGenesisMsg
	}
	g := &GenesisMsg{Release: rel}
	copy(g.ID[:], payload[:32])
	return g, nil
}

func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}
