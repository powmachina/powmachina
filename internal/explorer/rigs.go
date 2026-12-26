package explorer

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"time"
)

// The Rigs page: the devices mining on the chain's public stratum right now, as the nodes report
// them (getstratuminfo). Lane C is RandomX on the processor, lane G runs on the graphics card. The
// hashrate is the node's own estimate from the shares the device sends, and the agent is the line
// the miner announces at login — both are for display only; nothing a reward depends on is in here.
//
// A miner connected to a node of its own reports to nobody — but its shares travel the whole network,
// and every share carries its payout address and lane under the PoW. getsharerates estimates every
// address's hashrate from them, so the page lists those addresses too, marked as mining through their
// own node: no worker, no version, no device count — a share does not carry those.
//
// The device's address on the network (its IP) is NOT carried out: the node knows it — it is in the
// node's getstratuminfo — but Rig has no field for it, so it is dropped when the answer is decoded
// and never reaches the page.

// Rig is one worker on the public stratum, as the page shows it: a payout address and a worker
// name taken together. A miner that opens several connections under the same name — one per thread,
// or the same rig on both public nodes — is one row here, its connections summed; Conns says how
// many there are.
type Rig struct {
	Address   string   `json:"address"`
	Worker    string   `json:"worker"`
	Agent     string   `json:"agent"`
	Since     int64    `json:"since"`
	Lanes     []string `json:"lanes"`
	Accepted  uint64   `json:"accepted"`
	Rejected  uint64   `json:"rejected"`
	Blocks    uint64   `json:"blocks"`
	HashrateC float64  `json:"hashrate_c"`
	HashrateG float64  `json:"hashrate_g"`
	Conns     int      `json:"conns"`
	// OwnNode: a row from the network's shares (getsharerates), not from a public stratum — the
	// address mines through a node of its own; worker, version and counters are not known.
	OwnNode bool `json:"-"`
}

// shareRates is getsharerates: the hashrate of every address from the shares the node holds.
type shareRates struct {
	TakesShares bool    `json:"takes_shares"`
	Window      float64 `json:"window_s"`
	HashrateC   float64 `json:"hashrate_c"`
	HashrateG   float64 `json:"hashrate_g"`
	Miners      []struct {
		Address   string  `json:"address"`
		Shares    int     `json:"shares"`
		HashrateC float64 `json:"hashrate_c"`
		HashrateG float64 `json:"hashrate_g"`
	} `json:"miners"`
}

// stratumInfo is one node's getstratuminfo answer. A worker's `remote` field has no home in Rig, so
// it is ignored here and the miner's IP stays on the node.
type stratumInfo struct {
	Workers []Rig `json:"workers"`
}

// rigsData is the Rigs page.
type rigsData struct {
	Rigs    []Rig
	Devices int     // rows from a public stratum
	OwnNode int     // rows of addresses mining through their own node
	LaneC   int     // rows mining lane C
	LaneG   int     // rows mining lane G
	TotalC  float64 // lane-C hashrate estimate, H/s: the network's when the node knows it
	TotalG  float64
	Network bool // the totals are the whole network's (getsharerates), not the rows' sum
}

// formatHashrateFloat formats an estimate in H/s, reusing the string formatter so the units match
// the rest of the explorer. A device that has not been measured yet (0) shows a dash.
func formatHashrateFloat(h float64) string {
	if h <= 0 {
		return "—"
	}
	return FormatHashrate(strconv.FormatFloat(h, 'f', 0, 64))
}

// gatherRigs asks every node the explorer knows (the main node and the public ones it sums the map
// from) for its stratum connections and folds them into one row per worker. A node without stratum,
// or one that is down, answers with an error and is simply left out — the page shows whoever did
// answer. Each live connection lives on exactly one node, so nothing is double-counted; the several
// connections of one worker (its threads, or the same rig on both public nodes) are summed, and the
// representative connection — the one that has accepted the most shares — lends its agent string.
func (s *Server) gatherRigs(ctx context.Context) []Rig {
	nodes := append([]*Client{s.cli}, s.cfg.GeoNodes...)
	lists := make([][]Rig, len(nodes))
	var wg sync.WaitGroup
	for i, n := range nodes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			nctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			var si stratumInfo
			if err := n.Call(nctx, "getstratuminfo", nil, &si); err != nil {
				return
			}
			lists[i] = si.Workers
		}()
	}
	wg.Wait()

	type agg struct {
		rig      Rig
		lanes    map[string]bool
		topAccpt uint64 // the accepted count of the connection whose agent is held
	}
	by := map[string]*agg{}
	var order []string
	for _, ws := range lists {
		for _, c := range ws {
			key := c.Address + "\x00" + c.Worker
			a := by[key]
			if a == nil {
				a = &agg{rig: Rig{Address: c.Address, Worker: c.Worker, Agent: c.Agent, Since: c.Since},
					lanes: map[string]bool{}, topAccpt: c.Accepted}
				by[key] = a
				order = append(order, key)
			}
			a.rig.Conns++
			a.rig.Accepted += c.Accepted
			a.rig.Rejected += c.Rejected
			a.rig.Blocks += c.Blocks
			a.rig.HashrateC += c.HashrateC
			a.rig.HashrateG += c.HashrateG
			if c.Since > 0 && (a.rig.Since == 0 || c.Since < a.rig.Since) {
				a.rig.Since = c.Since // the earliest connection — the worker's uptime
			}
			if c.Accepted >= a.topAccpt && c.Agent != "" {
				a.rig.Agent, a.topAccpt = c.Agent, c.Accepted
			}
			for _, l := range c.Lanes {
				a.lanes[l] = true
			}
		}
	}

	out := make([]Rig, 0, len(order))
	for _, key := range order {
		a := by[key]
		for _, l := range []string{"C", "G"} {
			if a.lanes[l] {
				a.rig.Lanes = append(a.rig.Lanes, l)
			}
		}
		out = append(out, a.rig)
	}
	sortRigs(out)
	return out
}

// sortRigs orders the rows the fastest first, then by accepted shares, then by address.
func sortRigs(out []Rig) {
	sort.SliceStable(out, func(i, j int) bool {
		hi, hj := out[i].HashrateC+out[i].HashrateG, out[j].HashrateC+out[j].HashrateG
		if hi != hj {
			return hi > hj
		}
		if out[i].Accepted != out[j].Accepted {
			return out[i].Accepted > out[j].Accepted
		}
		return out[i].Address < out[j].Address
	})
}

// ownNodeRigs adds a row for every address the network's shares show mining that no public stratum
// reported. An address that is on a public stratum keeps its stratum rows only: the network's
// estimate for it includes those same shares, and the page cannot tell which part came from where.
func ownNodeRigs(rigs []Rig, net *shareRates) []Rig {
	if net == nil {
		return rigs
	}
	seen := make(map[string]bool, len(rigs))
	for _, r := range rigs {
		seen[r.Address] = true
	}
	for _, m := range net.Miners {
		if seen[m.Address] || m.HashrateC+m.HashrateG <= 0 {
			continue
		}
		r := Rig{Address: m.Address, HashrateC: m.HashrateC, HashrateG: m.HashrateG, OwnNode: true}
		if m.HashrateC > 0 {
			r.Lanes = append(r.Lanes, "C")
		}
		if m.HashrateG > 0 {
			r.Lanes = append(r.Lanes, "G")
		}
		rigs = append(rigs, r)
	}
	sortRigs(rigs)
	return rigs
}

// shareRates is a full node's view of the network's shares (RatesNode, else the main node), nil when
// there is none: a node without the full DAG takes no shares, and an older one does not know the
// call. It is asked briefly, so a slow node leaves the rates out instead of holding up the page.
func (s *Server) shareRates(ctx context.Context) *shareRates {
	node := s.cli
	if s.cfg.RatesNode != nil {
		node = s.cfg.RatesNode
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var sr shareRates
	if err := node.Call(ctx, "getsharerates", nil, &sr); err != nil || !sr.TakesShares {
		return nil
	}
	return &sr
}

// rigsTTL: the page asks every node the explorer knows, and the hashrates on it are estimates over
// minutes of shares.
const rigsTTL = 5 * time.Second

// handleRigs shows the devices mining on the public stratum right now, and the addresses mining
// through a node of their own.
func (s *Server) handleRigs(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Timeout)
	defer cancel()
	// A node that does not answer is left out of the page, so the build never fails; an error here is
	// the visitor's own deadline, and the page then goes out empty rather than not at all.
	d, _ := s.rigs.get(ctx, rigsTTL, s.cfg.Timeout, s.buildRigs)
	s.render(w, r, "rigs.html", "Rigs", "rigs", d)
}

// buildRigs puts the Rigs page together. Nothing changes it after that: the visitors share it.
func (s *Server) buildRigs(ctx context.Context) (rigsData, error) {
	rigs := s.gatherRigs(ctx)
	// Without the network's rates the page is the public stratum only.
	net := s.shareRates(ctx)
	rigs = ownNodeRigs(rigs, net)
	d := rigsData{Rigs: rigs}
	for _, rg := range rigs {
		if rg.OwnNode {
			d.OwnNode++
		} else {
			d.Devices++
		}
		d.TotalC += rg.HashrateC
		d.TotalG += rg.HashrateG
		for _, l := range rg.Lanes {
			switch l {
			case "C":
				d.LaneC++
			case "G":
				d.LaneG++
			}
		}
	}
	if net != nil {
		d.TotalC, d.TotalG, d.Network = net.HashrateC, net.HashrateG, true
	}
	return d, nil
}
