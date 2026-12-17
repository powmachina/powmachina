package chain

import "powmachina/internal/mh"

// The genesis blocks.
//
// MainnetGenesis is the mainnet's root. The time is 2026-12-21 09:00 UTC — the launch. Like the
// other networks it has no PoW and no body: it is the root of trust written into the binary, not a
// mined block. Each lane starts from its own seed difficulty (MainNet.GenesisLaneBits), not from this
// header's Bits, which is the floor. It comes from `cmd/powm-genesis -time 2026-12-21T09:00:00Z`;
// its ID is bfcc83e3…29d486c3 (TestMainnetGenesisIsPinned).
//
// The launch time holds: a block may not be dated before its parent, and a node refuses one dated
// more than MaxFutureDriftStrict ahead of its own clock, so block 1 can reach the network at most
// 30 s before 09:00 UTC.
func MainnetGenesis() *Header {
	return &Header{
		Version: 1,
		Time:    1_797_843_600, // 2026-12-21T09:00:00Z
		Bits:    MaxTargetBits,
		Height:  0,
		Nonce:   0,
		Lane:    mh.LaneC,
	}
}

// TestnetGenesis is the testnet's root. The time is 2026-12-14 12:00 UTC — the hour the network
// started, so the chain's age is readable from the chain itself. The header comes from
// `cmd/powm-genesis`, the tool the mainnet genesis comes from, and each lane starts from its own
// seed difficulty (TestNet.GenesisLaneBits) the way mainnet will. The root changes whenever
// consensus changes in a way no fork can carry, even though it would not have to: a node with the
// old binary and one with the new would otherwise shake hands (the same genesis and magic) and
// then reject each other's blocks. With a different root they do not connect and the reason is
// visible.
//
// The genesis has **no PoW and no body**, the same as on regtest: consensus does not verify it, it
// is the root of trust written into the binary (`HeaderChain` takes it as given). Searching for a
// nonce for it would be theatre — nobody would check it. From block 1 on, everything applies.
//
// It differs from regtest by the network magic (`PWMT`) and by the difficulty: testnet runs on the
// mainnet parameters, so it measures what will one day run for real.
func TestnetGenesis() *Header {
	return &Header{
		Version: 1,
		Time:    1_797_249_600, // 2026-12-14T12:00:00Z
		Bits:    MaxTargetBits,
		Height:  0,
		Nonce:   0,
		Lane:    mh.LaneC,
	}
}

// Genesis returns a given network's root, or nil for a network it does not know.
func Genesis(p NetParams) *Header {
	switch p.Magic {
	case MainNet.Magic:
		return MainnetGenesis()
	case TestNet.Magic:
		return TestnetGenesis()
	case RegTest.Magic:
		return RegtestGenesis()
	}
	return nil
}

// RegtestGenesis is the regtest network's root. It has no PoW and no reward; it is just a fixed
// point to count from.
func RegtestGenesis() *Header {
	return &Header{
		Version: 1,
		Time:    1_700_000_000,
		Bits:    RegtestTargetBits,
		Height:  0,
		Nonce:   0,
		Lane:    mh.LaneC,
	}
}
