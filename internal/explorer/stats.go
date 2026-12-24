package explorer

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Hourly totals for the charts that look further back than the node's own calls do: who mined, how
// many miners there were, what was paid out.
//
// This is the one thing the explorer remembers, and it is still not a copy of the chain in the sense
// client.go warns about: the blocks only ever add up here, no page shows a balance or a transaction
// out of it, and the file can be deleted at any time — it is read again from the node block by
// block, which takes seconds per thousand blocks. The blocks of a branch that was replaced do not
// stay in it either: every block has to continue the one before it, otherwise everything is read
// again from the first one.

const (
	statsVersion = 1
	// statsBehind is how far behind the tip the totals stay, so that an ordinary reorganisation of the
	// last block or two does not throw them away.
	statsBehind = 6
	statsEvery  = 30 * time.Second
	statsSave   = 5 * time.Minute
	// statsMinersFor is how long the hours keep what each miner did. After that only their number stays.
	statsMinersFor = 26 * time.Hour
)

// hourStat is one hour of the chain by the blocks' timestamps.
type hourStat struct {
	T       int64 `json:"t"` // the hour's start
	BlocksC int   `json:"blocks_c"`
	BlocksG int   `json:"blocks_g"`
	Miners  int   `json:"miners"` // addresses with a settled share or a block
	// Work is the expected number of hashes behind the hour's blocks, Miner their reward without the
	// dev fee — a lane each. The ratio is what a hash earns.
	WorkC      float64 `json:"work_c"`
	WorkG      float64 `json:"work_g"`
	MinerCogsC int64   `json:"miner_cogs_c"`
	MinerCogsG int64   `json:"miner_cogs_g"`
	// Mined is the subsidy, DevFee its part that is the dev fee, Paid what the miners were paid out as
	// coins (the transaction fees that were in it taken off, so that everything adds up to Mined).
	MinedCogs  int64 `json:"mined_cogs"`
	DevFeeCogs int64 `json:"dev_fee_cogs"`
	PaidCogs   int64 `json:"paid_cogs"`
	// Units are the share units of each miner, only for the last hours.
	Units map[string]uint64 `json:"units,omitempty"`
}

func (h hourStat) blocks() int { return h.BlocksC + h.BlocksG }

type statsFile struct {
	Version int        `json:"version"`
	Height  uint64     `json:"height"` // the last block added
	ID      string     `json:"id"`
	Time    int64      `json:"time"`
	Hours   []hourStat `json:"hours"` // by time, without gaps
}

// Stats gathers the totals. The zero path keeps them in memory only.
type Stats struct {
	cli  *Client
	path string

	mu    sync.RWMutex
	f     statsFile
	ready bool // caught up with the chain at least once
	saved time.Time
}

// OpenStats loads the totals from a file. One that is missing, damaged or of another version is not
// an error: the totals are gathered again.
func OpenStats(cli *Client, path string) *Stats {
	s := &Stats{cli: cli, path: path, f: statsFile{Version: statsVersion}}
	if path == "" {
		return s
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("stats: %v", err)
		}
		return s
	}
	var f statsFile
	if err := json.Unmarshal(raw, &f); err != nil || f.Version != statsVersion {
		log.Printf("stats: %s is not usable, gathering again (%v)", path, err)
		return s
	}
	s.f = f
	return s
}

// Run keeps the totals up to date until the context ends.
func (s *Stats) Run(ctx context.Context) {
	tick := time.NewTicker(statsEvery)
	defer tick.Stop()
	failed := false
	for {
		err := s.catchUp(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && !failed {
			log.Printf("stats: %v", err) // once per outage, not every half a minute
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// catchUp adds the blocks between the last one added and the tip.
func (s *Stats) catchUp(ctx context.Context) error {
	call := func(method string, params, out any) error {
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return s.cli.Call(cctx, method, params, out)
	}
	var info Info
	if err := call("getinfo", nil, &info); err != nil {
		return err
	}
	for h := s.f.Height + 1; h+statsBehind <= info.Height; h++ {
		var b Block
		if err := call("getblock", map[string]any{"height": h}, &b); err != nil {
			return err
		}
		if len(b.Txs) == 0 {
			return nil // the body has not arrived yet
		}
		if s.f.ID != "" && b.PrevBlock != s.f.ID {
			log.Printf("stats: block %d does not continue %s, gathering again", h, Short(s.f.ID))
			s.mu.Lock()
			s.f, s.ready = statsFile{Version: statsVersion}, false
			s.mu.Unlock()
			return nil
		}
		var cb Tx
		if err := call("getrawtransaction", map[string]any{"txid": b.Txs[0]}, &cb); err != nil {
			return err
		}
		s.add(b, cb)
	}
	s.mu.Lock()
	s.ready = true
	s.mu.Unlock()
	if time.Since(s.saved) >= statsSave {
		s.saved = time.Now()
		return s.save()
	}
	return nil
}

// add puts one block into its hour. Only Run's goroutine writes, so reading s.f elsewhere in it
// needs no lock.
func (s *Stats) add(b Block, coinbase Tx) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.hour(b.Time)
	subsidy, dev := subsidyAt(b.Height), devFeeAt(b.Height)
	var fees int64
	if b.Reward != nil {
		fees = b.Reward.FeesCogs
	}
	work, _ := strconv.ParseFloat(b.Work, 64)
	if b.Lane == "C" {
		h.BlocksC++
		h.WorkC += work
		h.MinerCogsC += subsidy - dev
	} else {
		h.BlocksG++
		h.WorkG += work
		h.MinerCogsG += subsidy - dev
	}
	h.MinedCogs += subsidy
	h.DevFeeCogs += dev
	h.PaidCogs += coinbase.ValueOutCogs - dev - fees
	if h.Units == nil {
		h.Units = map[string]uint64{}
	}
	for _, m := range credited(b).Miners {
		h.Units[m.Address] += m.Units
	}
	h.Miners = max(h.Miners, len(h.Units))

	s.f.Height, s.f.ID = b.Height, b.ID
	s.f.Time = max(s.f.Time, b.Time)
	old := s.f.Time - int64(statsMinersFor/time.Second)
	for i := range s.f.Hours {
		if s.f.Hours[i].T < old {
			s.f.Hours[i].Units = nil
		}
	}
}

// hour is the hour a time falls into, added when it is not there yet. The hours in between are added
// too: an hour without a block is a zero, not a gap. A block's timestamp may be a little before its
// parent's, so the hour need not be the last one.
func (s *Stats) hour(t int64) *hourStat {
	t -= t % 3600
	if n := len(s.f.Hours); n == 0 {
		s.f.Hours = append(s.f.Hours, hourStat{T: t})
	} else {
		for last := s.f.Hours[n-1].T; last < t; {
			last += 3600
			s.f.Hours = append(s.f.Hours, hourStat{T: last})
		}
		for t < s.f.Hours[0].T {
			s.f.Hours = append([]hourStat{{T: s.f.Hours[0].T - 3600}}, s.f.Hours...)
		}
	}
	return &s.f.Hours[(t-s.f.Hours[0].T)/3600]
}

// save writes the file next to the old one and renames it, so that a stop half way leaves the old.
func (s *Stats) save() error {
	if s.path == "" {
		return nil
	}
	raw, err := json.Marshal(s.f)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".stats-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// statsView is what the pages read: the hours without the miners, and the miners of the last day.
type statsView struct {
	Height uint64
	Time   int64
	Hours  []hourStat
	// Miners are everybody with work in the last 24 hours, the most first, Units their sum.
	Miners []MinerShare
	Units  uint64
}

// view is a copy of the totals, nil until they have caught up with the chain: half a history would
// be a chart that lies.
func (s *Stats) view() *statsView {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !s.ready || len(s.f.Hours) == 0 {
		return nil
	}
	v := &statsView{Height: s.f.Height, Time: s.f.Time, Hours: append([]hourStat(nil), s.f.Hours...)}
	units := map[string]uint64{}
	for i := range v.Hours {
		// The running hour and the 23 before it.
		if v.Hours[i].T > s.f.Time-24*3600 {
			for a, u := range v.Hours[i].Units {
				units[a] += u
				v.Units += u
			}
		}
		v.Hours[i].Units = nil
	}
	for a, u := range units {
		v.Miners = append(v.Miners, MinerShare{Address: a, Units: u})
	}
	sort.Slice(v.Miners, func(i, j int) bool {
		if v.Miners[i].Units != v.Miners[j].Units {
			return v.Miners[i].Units > v.Miners[j].Units
		}
		return v.Miners[i].Address < v.Miners[j].Address
	})
	return v
}
