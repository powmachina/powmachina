package stratum

import (
	"errors"
	"fmt"
	"testing"

	"powmachina/internal/chain"
)

// refusingNode refuses every Sharepool share with `err`.
type refusingNode struct {
	*cheapNode
	err error
}

func (r *refusingNode) SubmitStratumShare(s *chain.Share, ip string) (bool, error) {
	return false, r.err
}

// A share the node refuses is answered with the stale code and counted rejected — it used to be
// answered OK, and the miner counted shares that paid nothing. One that waits for its block is
// not refused.
func TestShareTheNodeRefusesIsStale(t *testing.T) {
	for _, tc := range []struct {
		err   error
		stale bool
	}{
		{fmt.Errorf("%w: it builds on 10, the tip is 20", chain.ErrShareExpired), true},
		{errors.New("a share that is invalid on any branch"), true},
		{chain.ErrUnknownParent, false},
		{nil, false},
	} {
		// Nonce 7 hashes to zero (cheapNode) and the lane may close no block (noBlock), so it
		// goes to the node as a Sharepool share.
		node := &refusingNode{cheapNode: &cheapNode{fakeNode: &fakeNode{tip: chain.RegtestGenesis().ID(),
			takesShares: true, noBlock: true}, good: map[uint64]bool{7: true}}, err: tc.err}
		c, job := loggedIn(t, node)
		res, e := submitNow(c, job, FormatNonce(7))
		st := c.stat()
		if tc.stale {
			if e == nil || e.Code != ErrCodeStale {
				t.Fatalf("%v: reply %+v %v, want the stale code", tc.err, res, e)
			}
			if st.Accepted != 0 || st.Rejected != 1 {
				t.Fatalf("%v: accepted %d rejected %d, want 0 and 1", tc.err, st.Accepted, st.Rejected)
			}
			c.mu.Lock()
			invalid := c.invalid
			c.mu.Unlock()
			if invalid != 0 {
				t.Fatalf("%v: a refused share counts towards the disconnect", tc.err)
			}
			continue
		}
		if e != nil || res.Status != "OK" || st.Accepted != 1 || st.Rejected != 0 {
			t.Fatalf("%v: reply %+v %v, accepted %d rejected %d; want OK", tc.err, res, e, st.Accepted, st.Rejected)
		}
	}
}
