package explorer

// The reward schedule, as the consensus has it (internal/chain/subsidy.go).
//
// It is written out here because importing the chain would bring RandomX and cgo into the explorer,
// which is a static binary without either. TestScheduleMatchesTheChain compares it with the chain
// block by block, so the two cannot part.
const (
	initialSubsidyCogs = 10 * cogsPerCoin
	tailSubsidyCogs    = 24_975_000
	slowStartBlocks    = 20_000
	halvingInterval    = 4_200_000
	devFeeBps          = 500
	devFeeEndHeight    = 2_100_000
	targetSpacing      = 30 // seconds between blocks
)

// subsidyAt is what the block at a height adds to the supply, in cogs.
func subsidyAt(h uint64) int64 {
	if h == 0 {
		return 0
	}
	var base int64
	if n := h / halvingInterval; n < 63 {
		base = initialSubsidyCogs >> n
	}
	if h < slowStartBlocks {
		return base * int64(max(h+1, slowStartBlocks/100)) / slowStartBlocks
	}
	return max(base, tailSubsidyCogs)
}

// devFeeAt is the part of the subsidy that is the dev fee.
func devFeeAt(h uint64) int64 {
	if h >= devFeeEndHeight {
		return 0
	}
	return subsidyAt(h) * devFeeBps / 10_000
}

// minedAt is everything mined up to a height, that block included.
func minedAt(h uint64) int64 {
	var sum int64
	for i := uint64(1); i <= min(h, slowStartBlocks-1); i++ {
		sum += subsidyAt(i)
	}
	// From there on the subsidy only changes at the halvings.
	for from := uint64(slowStartBlocks); from <= h; {
		to := min(h, (from/halvingInterval+1)*halvingInterval-1)
		sum += int64(to-from+1) * subsidyAt(from)
		from = to + 1
	}
	return sum
}
