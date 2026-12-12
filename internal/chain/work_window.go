package chain

import (
	"math/big"
	"powmachina/internal/mh"
)

// Consensus window is unchanged: include the parent and up to 1439 ancestors,
// including genesis when it lies in that window. Invalid bits occupy a slot but
// do not contribute work or a count, exactly as in the original full traversal.
const normalizedWorkWindow = 1440

type workSample struct {
	lane mh.Lane
	work *big.Int
}
type rollingWorkWindow struct {
	parent     *node
	ring       [normalizedWorkWindow]workSample
	head, size int
	sum        map[mh.Lane]*big.Int
	count      map[mh.Lane]int64
}

func (w *rollingWorkWindow) append(n *node) {
	if w.size == normalizedWorkWindow {
		old := w.ring[w.head]
		if old.work != nil {
			w.sum[old.lane].Sub(w.sum[old.lane], old.work)
			w.count[old.lane]--
		}
	} else {
		w.size++
	}
	value, err := Work(n.header.Bits)
	if err != nil {
		value = nil
	}
	w.ring[w.head] = workSample{n.header.Lane, value}
	w.head = (w.head + 1) % normalizedWorkWindow
	if value != nil {
		if w.sum[n.header.Lane] == nil {
			w.sum[n.header.Lane] = new(big.Int)
		}
		w.sum[n.header.Lane].Add(w.sum[n.header.Lane], value)
		w.count[n.header.Lane]++
	}
	w.parent = n
}

// The cache follows the actual requested parent, never the active tip. Extending
// one branch needs one addition/removal. A fork, reorg or out-of-order load
// rebuilds at most one window, keeping memory bounded regardless of chain size.
func (hc *HeaderChain) prepareWorkWindowLocked(parent *node) {
	w := &hc.workWindow
	if w.parent == parent && w.sum != nil {
		return
	}
	if parent != nil && w.parent != nil && hc.byID[parent.header.PrevBlock] == w.parent && parent.id != hc.genesis {
		w.append(parent)
		return
	}
	*w = rollingWorkWindow{sum: make(map[mh.Lane]*big.Int), count: make(map[mh.Lane]int64)}
	var ancestry [normalizedWorkWindow]*node
	size := 0
	for n := parent; n != nil && size < len(ancestry); n = hc.byID[n.header.PrevBlock] {
		ancestry[size] = n
		size++
		if n.id == hc.genesis {
			break
		}
	}
	for i := size - 1; i >= 0; i-- {
		w.append(ancestry[i])
	}
}
