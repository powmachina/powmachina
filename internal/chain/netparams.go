package chain

import (
	"encoding/hex"
	"math/big"
	"time"

	"powmachina/internal/mh"
)

// NetParams are the parameters of a particular network. A node has to know which network it runs
// on — otherwise regtest and mainnet would share the difficulty floor and the magic bytes, which
// is a source of silent bugs.
//
// Consensus values that are the same for every network (emission, block time, the lane rules)
// stay in params.go as constants.
type NetParams struct {
	Name string
	// Magic distinguishes the networks on the wire.
	Magic [4]byte
	// PowLimitBits is the lowest allowed difficulty of this network (the floor).
	PowLimitBits uint32
	// GenesisLaneBits seeds each lane's first block (indexed by mh.Lane: [LaneC, LaneG]) before the
	// lane has mined one, in place of the single genesis difficulty. A launch sets it so lane C (CPU)
	// and lane G (GPU), whose hashrates differ by orders of magnitude, each start near their own pace
	// instead of ramping there from one shared seed. A zero entry falls back to the genesis block's
	// own Bits, so a network that leaves it unset is unchanged.
	GenesisLaneBits [2]uint32
	// The ports follow one scheme: the base is **7696 = "POWM" on a phone
	// keypad**, testnet has a 1 in front of it, regtest a 2, and the last digit picks the service —
	// 6 P2P, 7 RPC, 8 the HTTP block mirror, 9 stratum. Monero uses the same prefix scheme.
	//
	// All of them are **below 32768**. The previous ports (41337, 39777, 33771) were in the range
	// Linux assigns outgoing connections from (32768–60999) — after a restart a random connection
	// could take them and the node would not start. The TestPortScheme test guards this.
	P2PPort     uint16
	RPCPort     uint16
	BlocksPort  uint16 // the HTTP mirror of block bodies (-serve-blocks)
	StratumPort uint16 // mining
	// DagProfile are the sizes of lane G's DAG. Zero = the mainnet profile (1 GiB and growing);
	// regtest has the test one (8 MiB) so it can be mined and verified on anything. Both the node
	// and the miner take it from here.
	DagProfile mh.DagProfile
	// WalletRPCPort is powmachina-wallet-rpc — one below the base (7695), so the P2P…stratum
	// scheme stays untouched.
	WalletRPCPort uint16
	// DNSSeeds are the names that return node addresses. They have to be **on different domains
	// and with different people** (SECURITY.md §5) — one domain for every seed fails all at once.
	DNSSeeds []string
	// FixedSeeds are addresses baked into the binary in case DNS fails or is censored.
	FixedSeeds []string

	// Bech32HRP is the address prefix. It is visible on every address, so it carries the network
	// name: `powm1…` on mainnet, `tpowm1…` on testnet, `rpowm1…` on regtest.
	// The prefix is also a protection — an address from another network is refused on decoding.
	Bech32HRP string
	// FinalityWindow is how many blocks below a height make up the quorum that finalizes it
	// (the finality spec). 0 = finality is off and the chain runs on plain PoW.
	FinalityWindow uint64
	// FinalityActive is how recently a key has to have mined to keep its seat (QuorumFor); 0 keeps
	// every key of the window.
	FinalityActive uint64
	// FinalityHold is how long the node has to have held a block before it counts it final
	// (HeaderChain.BlockIDAtHeld); 0 = no wait.
	FinalityHold time.Duration

	// MinChainWork is the smallest cumulative chainwork a chain has to have for the node to treat
	// it as trustworthy (hex, empty = not checked).
	//
	// What it is for: the first blocks of every network are at the difficulty floor, so they can be
	// produced cheaply. A node connecting for the first time has no way to know whether it is
	// getting the real history or a branch somebody ground out on one card in an hour. A checkpoint
	// **refuses** that; MinChainWork is the second safeguard: the node does not report a chain below
	// it as synced, so neither an exchange nor a wallet starts working on it.
	MinChainWork string
	// Checkpoints are blocks baked into the binary at release time: the header at a given height
	// has to have exactly this ID. They protect a new node during its first sync — an attacker
	// cannot slip it a cheap fake chain, because it hits the first checkpoint. Empty before the
	// genesis; every release adds a checkpoint deep below the tip (a fixed one, not a rolling one).
	Checkpoints []Checkpoint
	// VerifyAllShares makes a full node verify the PoW of every settled share, those below a
	// checkpoint too (-verify-all-shares). A node's own choice, not a rule of the network.
	VerifyAllShares bool
	// Forks are the consensus rules added after the genesis and the height each starts at on this
	// network (forks.go). A rule that is not listed is not active here.
	Forks []ForkAt

	// DevFeeKey is the 32-byte key the dev fee is paid to (SPEC §2.1): the first output of every
	// coinbase while the fee lasts. On mainnet it is one key, generated offline and never on a
	// server; it is filled in before the genesis.
	DevFeeKey []byte
	// DevFeeScript is what the dev fee was paid to before ForkStrictOutputs, when an output did
	// not have to be a key: a placeholder nobody could spend. A network that starts with the fork
	// on never uses it (DevFeeScriptAt).
	DevFeeScript []byte

	// NoRetarget pins every block to the difficulty floor (PowLimitBits) and turns the lane
	// retarget off. It is a regtest-only test convenience: ASERT otherwise makes a lane that mines
	// ahead of its pace harder, so a harness that produces blocks on demand (generatetoaddress)
	// slows to minutes per block and its timings stop meaning anything. With this on, every lane
	// stays trivial for the whole run. It changes consensus, so every node in a regtest cluster
	// has to run with it — bits are validated by exact match (headerchain.go). Never set outside
	// regtest. Default off, so no network changes behaviour unless a node asks for it.
	NoRetarget bool
}

var (
	MainNet = NetParams{
		Name:          "mainnet",
		Magic:         [4]byte{'P', 'W', 'M', '1'},
		PowLimitBits:  MaxTargetBits,
		P2PPort:       7696,
		RPCPort:       7697,
		BlocksPort:    7698,
		StratumPort:   7699,
		WalletRPCPort: 7695,
		Bech32HRP:     "powm",
		// Each lane starts near the pace the testnet ran at before the launch (cmd/powm-genesis,
		// SPEC §5). A seed set too high is the worse mistake: the lane would stand still until
		// ASERT (an hour's half-life) brings it down; one set too low only gives a fast first hour
		// at the slow-start reward.
		// Set from the testnet pace on 2026-12-15: lane C ≈ 28 kH/s, lane G ≈ 1.76 MH/s.
		GenesisLaneBits: [2]uint32{0x1e09fe7f, 0x1d28bdf0}, // [LaneC, LaneG]
		// The seeds are on one domain and under one operator for now — SECURITY.md §5 wants 3–5
		// domains at different people, and seeds are not consensus, so more come in later releases
		// (AUDIT.md). The records have to be DNS only (the grey cloud), as on testnet.
		DNSSeeds: []string{"seed-1.powmachina.com", "seed-2.powmachina.com"},
		// Filled in once the public mainnet nodes run.
		FixedSeeds: nil,
		// The dev fee key (SPEC §2.1): the program of powm1q58h0h063px0k0eslmvujwhumupfuvqmcq0gpmeclcw66ufldt88quz7ywy.
		// The wallet was made on a workstation, not on a server, and checked on 2026-12-15 (it
		// opens, restores from its words and signs a spend of an output with exactly this script
		// that consensus accepts); no server holds it.
		DevFeeKey: mustKey("a1eefbbf51099f67e61fdb39275f9be053c6037803d01de71fc3b5ae27ed59ce"),
		// The finality quorum is the miners of the last FinalityWindow blocks (the finality spec):
		// nobody hands out keys.
		FinalityWindow: FinalityWindow,
		FinalityActive: FinalityActive,
		FinalityHold:   FinalityHold,
		// Printed by scripts/bake-checkpoint.sh at height 15832 (2026-12-26) and re-baked before every
		// release; what the two values are for is said at the fields above and at TestNet below.
		MinChainWork: "1eaae7d8d831",
		Checkpoints: []Checkpoint{
			{Height: 1520, ID: mustID("3d822d6406be685d260c8b0a2175b63ceb76c3b9113fe8619c3a469d4ef68611")},
			{Height: 2892, ID: mustID("1a6b3a350ee15ff386cb25d1ae96e6c591f7657abd7ec2bae8d2551b2e21f4c0")},
			{Height: 9280, ID: mustID("5a371ad96cceefbf9464aed9a77465000bb2444818c5f65ac356b33f09a0d4cd")},
			{Height: 13832, ID: mustID("81bf9ab6ca04edfee3b135666303d5a2148d7272c4df9f18daca1c20db838cac")},
		},
		// A new network starts with every rule on.
		Forks: []ForkAt{
			{Fork: ForkWitnessCommitment, Height: 0},
			{Fork: ForkSignedNetwork, Height: 0},
			{Fork: ForkLockTime, Height: 0},
			{Fork: ForkStrictOutputs, Height: 0},
			{Fork: ForkLaneDifficulty, Height: 0},
		},
	}

	TestNet = NetParams{
		Name:          "testnet",
		Magic:         [4]byte{'P', 'W', 'M', 'T'},
		PowLimitBits:  MaxTargetBits,
		P2PPort:       17696,
		RPCPort:       17697,
		BlocksPort:    17698,
		StratumPort:   17699,
		WalletRPCPort: 17695,
		Bech32HRP:     "tpowm",
		// The lanes' seed difficulties are what the testnet ran at before this genesis (lane C
		// ≈ 12.7 kH/s, lane G ≈ 478 kH/s), so each lane starts near its own pace — the same
		// mechanism mainnet launches with (cmd/powm-genesis).
		GenesisLaneBits: [2]uint32{0x1e146b71, 0x1e00943d}, // [LaneC, LaneG]
		// The testnet seeds are on one domain and under one administrator — on mainnet it must not
		// be like that (SECURITY.md §5), here it is deliberately simple. The records have to be
		// **DNS only**, never proxied: behind a proxying CDN the peers would get the CDN's addresses
		// and try to open a P2P connection to them.
		DNSSeeds: []string{"seed-t1.powmachina.com", "seed-t2.powmachina.com"},
		// Baked-in addresses are the fallback when DNS fails. They are public nodes that rotate, so
		// they can become invalid — which is why they are only used when DNS gives nothing.
		FixedSeeds:   []string{"2.28.131.131:17696", "37.27.149.235:17696"},
		DevFeeScript: []byte("testnet-dev-fee-placeholder"),
		DevFeeKey:    placeholderKey("testnet"),
		// The same window as mainnet, so testnet exercises exactly those paths (the finality spec).
		FinalityWindow: FinalityWindow,
		FinalityActive: FinalityActive,
		FinalityHold:   FinalityHold,
		// Both values are produced by `scripts/bake-checkpoint.sh` and are re-baked before every
		// release: the deeper the checkpoint, the less history can be slipped to a node syncing
		// for the first time. The checkpoint sits on a block the finality quorum confirmed and
		// at least ReorgLimit below the tip at baking time — any shallower and a reorg that
		// nodes may still legitimately make would split old binaries from new ones.
		// MinChainWork is taken from the tip, not from the checkpoint: the question it answers
		// is "does this chain have at least as much work as the network had when this binary
		// was made". Until a chain has both, the node does not defend it (anchoredLocked).
		//
		// Empty until the chain is old enough to bake them.
		MinChainWork: "",
		Checkpoints:  nil,
		// A new network starts with every rule on.
		Forks: []ForkAt{
			{Fork: ForkWitnessCommitment, Height: 0},
			{Fork: ForkSignedNetwork, Height: 0},
			{Fork: ForkLockTime, Height: 0},
			{Fork: ForkStrictOutputs, Height: 0},
			{Fork: ForkLaneDifficulty, Height: 0},
		},
	}

	// RegTest has a trivial difficulty so it can be tested without waiting for blocks.
	RegTest = NetParams{
		Name:           "regtest",
		Magic:          [4]byte{'P', 'W', 'M', 'R'},
		PowLimitBits:   RegtestTargetBits,
		P2PPort:        27696,
		RPCPort:        27697,
		BlocksPort:     27698,
		StratumPort:    27699,
		WalletRPCPort:  27695,
		Bech32HRP:      "rpowm",
		DevFeeScript:   []byte("regtest-dev-fee"),
		DevFeeKey:      placeholderKey("regtest"),
		FinalityWindow: RegtestFinalityWindow,
		DagProfile:     mh.TestProfile,
		Forks: []ForkAt{
			{Fork: ForkWitnessCommitment, Height: 0},
			{Fork: ForkSignedNetwork, Height: 0},
			{Fork: ForkLockTime, Height: 0},
			{Fork: ForkStrictOutputs, Height: 0},
			{Fork: ForkLaneDifficulty, Height: 0},
		},
	}
)

// DevFeeScriptAt returns the script the dev fee output has to carry in a block at this height.
func (p *NetParams) DevFeeScriptAt(height uint64) []byte {
	if p.Active(ForkStrictOutputs, height) {
		return p.DevFeeKey
	}
	return p.DevFeeScript
}

// placeholderKey is a dev fee "key" for a network whose coins are worth nothing: 32 bytes that
// are a hash and not a key anybody generated, so whatever is paid there stays there.
func placeholderKey(network string) []byte {
	h := mh.TaggedHash("PowMachina/dev-fee-placeholder/v0", []byte(network))
	return h[:]
}

// MinWork returns MinChainWork as a number. Empty or corrupted = no check.
func (p NetParams) MinWork() *big.Int {
	if p.MinChainWork == "" {
		return nil
	}
	w, ok := new(big.Int).SetString(p.MinChainWork, 16)
	if !ok {
		return nil
	}
	return w
}

// Checkpoint is a baked-in block: a height and its ID.
type Checkpoint struct {
	Height uint64
	ID     [32]byte
}

// mustID converts the hex form of a block ID into bytes — for baking checkpoints into the source.
//
// It panics on bad input on purpose: the value is a literal in the source, so a typo should stop
// startup rather than show up a month later as "the block does not match the checkpoint". The byte
// order is the one RPC and `Header.ID()` print — nothing is reversed anywhere.
func mustID(s string) [32]byte {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		panic("netparams: bad checkpoint ID " + s)
	}
	var id [32]byte
	copy(id[:], b)
	return id
}

// mustKey converts the hex form of a 32-byte key into bytes — for baking the dev fee key into the
// source. Like mustID it panics on a typo, so a bad literal stops startup instead of paying the dev
// fee to a key nobody holds.
func mustKey(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != PubkeyBytes {
		panic("netparams: bad key " + s)
	}
	return b
}

func (p NetParams) checkpointAt(height uint64) ([32]byte, bool) {
	for _, cp := range p.Checkpoints {
		if cp.Height == height {
			return cp.ID, true
		}
	}
	return [32]byte{}, false
}
