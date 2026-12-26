package chain

import (
	"math/rand/v2"
	"reflect"
	"testing"
)

// Programs that differ in their last bit only stand at the very bottom of the tree. The tree kept
// up to date has to come to the root and the nodes of the tree built from the whole state for
// them as for any others — in every order the entries come, change and go.
func TestCreditTreeOfNeighbouringPrograms(t *testing.T) {
	var zero, one, far, high, highOdd [32]byte
	one[31] = 1
	far[0] = 0x55
	for i := range high {
		high[i], highOdd[i] = 0xff, 0xff
	}
	high[31] = 0xfe
	mid, midOdd := far, far
	mid[31], midOdd[31] = 0x80, 0x81
	keys := [][32]byte{zero, one, far, high, highOdd, mid, midOdd}

	rng := rand.New(rand.NewPCG(7, 256))
	for round := 0; round < 400; round++ {
		m := newMemCredits()
		for step := 0; step < 40; step++ {
			changed := make(map[[32]byte]*Credit)
			for n := 1 + rng.IntN(3); n > 0; n-- {
				p := keys[rng.IntN(len(keys))]
				if _, has := m.credits[p]; has && rng.IntN(3) == 0 {
					changed[p] = nil
					continue
				}
				c := randomCredit(rng, uint64(step), false)
				changed[p] = &c
			}
			tree, nodes, err := creditTreeUpdate(m, changed)
			if err != nil {
				t.Fatalf("round %d step %d: %v", round, step, err)
			}
			for p, c := range changed {
				m.PutCredit(p, c)
			}
			for k, h := range nodes {
				m.PutCreditNode(k, h)
			}
			state := make([]CreditEntry, 0, len(m.credits))
			for p, c := range m.credits {
				state = append(state, CreditEntry{p, c})
			}
			if want := CreditsRoot(0, m.credits); creditsRootFromTree(0, tree) != want {
				t.Fatalf("round %d step %d: the kept tree has another root than the whole state (%d entries)", round, step, len(state))
			}
			if want := CreditTreeNodes(state); !reflect.DeepEqual(m.nodes, want) {
				t.Fatalf("round %d step %d: the kept nodes are not those of the whole state (%d kept, %d expected)",
					round, step, len(m.nodes), len(want))
			}
		}
	}
}
