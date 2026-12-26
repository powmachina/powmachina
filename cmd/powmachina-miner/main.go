// powmachina-miner — the PowMachina miner: lane C on the CPU (RandomX v2) and lane G on the
// GPU (the CUDA or HIP plugin next to the binary) at the same time. Solo against your own node (RPC),
// or over stratum to a node with a stratum port or to a pool.
//
//	POWM_RPC_TOKEN=… powmachina-miner --address powm1… [--node 127.0.0.1:7697]
//	powmachina-miner --pool stratum+tcp://node-or-pool:7699 --address powm1… --worker rig1
//	powmachina-miner                  (no arguments: the saved settings, or the setup questions)
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"powmachina/internal/address"
	"powmachina/internal/chain"
	"powmachina/internal/finkey"
	"powmachina/internal/gpu"
	"powmachina/internal/miner"
	"powmachina/internal/nodeclient"
	"powmachina/internal/stratum"
	"powmachina/internal/walletcmd"
)

// version is the miner version (set by the build: -ldflags "-X main.version=…").
var version = "dev"

func main() {
	addr := flag.String("address", "", "your PowMachina address for mining rewards (required)")
	node := flag.String("node", "", "solo: node RPC host:port (default 127.0.0.1:<network RPC port>)")
	pool := flag.String("pool", "", "stratum: stratum+tcp://host:port or stratum+ssl://host:port (a node with -stratum, or a pool)")
	worker := flag.String("worker", "", "stratum: name of this device (shown on the node/pool)")
	finKey := flag.String("finality-key", "auto", "stratum: your own finality key, so the finality vote of the blocks you find is yours and not the pool's: auto (a key in your config directory, made the first time), a path to a key file, or none")
	threads := flag.Int("threads", miner.DefaultThreads(), "CPU threads for lane C (default: cores, capped at L3 cache / 2 MiB)")
	noAff := flag.Bool("no-affinity", false, "do not pin CPU threads to cores")
	cpu := flag.Bool("cpu", true, "mine lane C on the CPU")
	gpuFlag := flag.String("gpu", "auto", "mine lane G on GPUs: auto (if a GPU plugin and a card are present), on, off")
	gpuDevs := flag.String("gpu-devices", "", "GPU indexes to use, e.g. 0,2 (default: all)")
	cudaLib := flag.String("cuda-lib", "", "path to the GPU plugin: powm-cuda (NVIDIA) or powm-hip (AMD), .so or .dll (default: next to the miner, NVIDIA first)")
	gpuDuty := flag.Int("gpu-duty", 100, "share of GPU time to use, in percent (20 = mine a fifth of the time, leave the rest to other work)")
	testnet := flag.Bool("testnet", false, "testnet")
	regtest := flag.Bool("regtest", false, "regtest")
	light := flag.Bool("light", false, "RandomX light mode (no 2 GiB dataset, much slower)")
	noHuge := flag.Bool("no-large-pages", false, "do not try large pages")
	bench := flag.Duration("benchmark", 0, "measure hashrate for this long (e.g. 60s) without a node, then exit")
	flag.Bool("setup", false, "on its own: ask for the settings again (the questions a first start with no arguments asks)")
	logger := log.New(os.Stdout, "", log.LstdFlags)
	// No arguments means a person, not a script: the saved settings, or the setup questions.
	flag.CommandLine.Parse(startupArgs(os.Args[1:], logger))
	defer hold()

	params, err := walletcmd.Network(*testnet, *regtest)
	if err != nil {
		die(logger, "%v", err)
	}
	if !*cpu {
		*threads = -1
	}
	gpus, names := openGPUs(*gpuFlag, *gpuDevs, *cudaLib, logger)

	if *bench > 0 {
		n, err := miner.Benchmark(miner.Options{Params: params, Threads: *threads, GPUs: gpus,
			Light: *light, LargePages: !*noHuge, NoAffinity: *noAff,
			GPUDuty: duty(*gpuDuty, logger), Log: logger}, *bench)
		if err != nil {
			die(logger, "%v", err)
		}
		for i, h := range n {
			if i == 0 && *threads < 0 {
				continue
			}
			rate := float64(h) / bench.Seconds()
			if i == 0 {
				logger.Printf("benchmark CPU (lane C, %d threads): %s", *threads, human(rate))
			} else {
				logger.Printf("benchmark GPU %d %s (lane G): %s", gpus[i-1].Index(), names[i-1], human(rate))
			}
		}
		return
	}

	if *addr == "" && *pool == "" {
		die(logger, "missing --address: where should the mining rewards go? (create one with powmachina-wallet-cli)")
	}
	var feed miner.Feed
	mode := ""
	if *pool != "" {
		login := *addr
		if *worker != "" {
			login += "." + *worker
		}
		cl := &stratum.Client{URL: *pool, Login: login, Pass: "x", Agent: "powmachina-miner/" + version, Log: logger}
		gen := chain.Genesis(params)
		if gen == nil {
			die(logger, "%s has no genesis yet — this build cannot mine it", params.Name)
		}
		cl.Finality = openFinalityKey(*finKey, params.Name, gen.ID(), logger)
		// The key signs the heights the server names, so it is held to what the clock allows the
		// chain. Regtest has no pace to hold it to: there a block is found as fast as it is hashed.
		if cl.Finality != nil && params.Name != chain.RegTest.Name {
			cl.Finality.SetPace(gen.Timestamp(), chain.BlockTime, nil)
		}
		if w := plainPoolWarning(*pool, cl.Finality != nil); w != "" {
			logger.Print(w)
		}
		feed = cl
		mode = "stratum " + *pool
	} else {
		v, prog, err := address.Decode(params.Bech32HRP, *addr)
		if err != nil || v != chain.ScriptVersionBasic || len(prog) != chain.PubkeyBytes {
			die(logger, "--address %s is not a valid %s address: %v", *addr, params.Name, err)
		}
		client := nodeclient.New(walletcmd.DaemonAddress(params, *node), rpcToken())
		netName, err := client.Network()
		if err != nil {
			die(logger, "cannot reach the node: %v%s", err, nodeHint(err, params))
		}
		if netName != params.Name {
			die(logger, "the node runs %s, but the miner was started for %s", netName, params.Name)
		}
		feed = &miner.NodeFeed{Src: client, Payout: prog, Params: params, Log: logger}
		mode = "solo " + walletcmd.DaemonAddress(params, *node)
	}

	m := miner.New(miner.Options{Params: params, Threads: *threads, GPUs: gpus,
		Light: *light, LargePages: !*noHuge, NoAffinity: *noAff,
		GPUDuty: duty(*gpuDuty, logger), Log: logger})
	what := []string{}
	if *threads > 0 {
		what = append(what, fmt.Sprintf("CPU %d threads (lane C)", *threads))
	}
	if len(gpus) > 0 {
		what = append(what, fmt.Sprintf("%d GPU (lane G)", len(gpus)))
	}
	logger.Printf("PowMachina miner %s — %s, %s, %s, rewards to %s", version, strings.Join(what, " + "), params.Name, mode, *addr)

	quit := make(chan struct{})
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
		<-sig
		close(quit)
	}()
	go report(m, logger, quit, *threads > 0, gpus)
	if err := m.Run(feed, quit); err != nil {
		die(logger, "%v", err)
	}
	logger.Printf("stopped — %s", tally(m))
}

// tally is the miner's counts for the status lines. It begins the way it always has — "accepted N,
// rejected N, blocks N" — for whatever reads those lines; the solutions that came too late follow,
// and the ones never sent because the other side did not answer, when there are any.
func tally(m *miner.Miner) string {
	s := fmt.Sprintf("accepted %d, rejected %d, blocks %d, stale %d", m.Accepted.Load(), m.Rejected.Load(), m.Blocks.Load(), m.Stale.Load())
	if n := m.Dropped.Load(); n > 0 {
		s += fmt.Sprintf(", dropped %d", n)
	}
	return s
}

// report prints the speed every 30 s, per device.
func report(m *miner.Miner, logger *log.Logger, quit <-chan struct{}, cpu bool, gpus []miner.GPU) {
	last := make([]uint64, len(m.DeviceHashes))
	lastT := time.Now()
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-quit:
			return
		case now := <-t.C:
			secs := now.Sub(lastT).Seconds() // for the printout only, not consensus
			var parts []string
			for i := range m.DeviceHashes {
				h := m.DeviceHashes[i].Load()
				rate := float64(h-last[i]) / secs
				last[i] = h
				switch {
				case i == 0 && cpu:
					parts = append(parts, "CPU "+human(rate))
				case i > 0:
					parts = append(parts, fmt.Sprintf("GPU%d %s", gpus[i-1].Index(), human(rate)))
				}
			}
			lastT = now
			logger.Printf("speed %s | %s", strings.Join(parts, ", "), tally(m))
		}
	}
}

// openGPUs loads the GPU plugin (NVIDIA or AMD) and opens the cards. Without a plugin or a card only
// the CPU mines (with --gpu=on that is an error).
func openGPUs(mode, devs, lib string, logger *log.Logger) ([]miner.GPU, []string) {
	if mode == "off" {
		return nil, nil
	}
	pl, err := gpu.Load(lib)
	if err != nil {
		if mode == "on" {
			die(logger, "GPU: %v", err)
		}
		logger.Printf("GPU: no GPU plugin found (%s) — CPU only", strings.Join(gpu.LibNames, ", "))
		return nil, nil
	}
	all := pl.Devices()
	if len(all) == 0 {
		if mode == "on" {
			die(logger, "GPU: no supported card found (NVIDIA, or AMD RDNA)")
		}
		logger.Printf("GPU: no supported card (NVIDIA, or AMD RDNA) — CPU only")
		return nil, nil
	}
	want := map[int]bool{}
	for _, f := range strings.Split(devs, ",") {
		if f = strings.TrimSpace(f); f != "" {
			i, err := strconv.Atoi(f)
			if err != nil {
				die(logger, "--gpu-devices: %q is not a number", f)
			}
			want[i] = true
		}
	}
	var out []miner.GPU
	var names []string
	for _, d := range all {
		if len(want) > 0 && !want[d.Index] {
			continue
		}
		dev, err := pl.Open(d.Index)
		if err != nil {
			logger.Printf("GPU %d: %v", d.Index, err)
			continue
		}
		logger.Printf("GPU %d: %s", d.Index, pl.Describe(d))
		out = append(out, dev)
		names = append(names, d.Name)
	}
	return out, names
}

func human(hs float64) string {
	switch {
	case hs >= 1e6:
		return fmt.Sprintf("%.2f MH/s", hs/1e6)
	case hs >= 1e3:
		return fmt.Sprintf("%.2f kH/s", hs/1e3)
	}
	return fmt.Sprintf("%.0f H/s", hs)
}

// duty converts percent into a fraction and says what happened. 100 % = full speed (no waiting),
// less means the card is free for other work the rest of the time — the DAG stays in memory either way.
func duty(percent int, logger *log.Logger) float64 {
	if percent >= 100 || percent <= 0 {
		return 0
	}
	logger.Printf("GPU duty %d %%: between kernel launches the miner waits, so the card stays free the rest of the time", percent)
	return float64(percent) / 100
}

// nodeHint says what to do when nothing listens where the node should be. A node has its RPC off
// unless it is asked for, and the one inside the desktop wallet opens it on a port of its own, so
// "connection refused" is what a first solo start usually ends with.
func nodeHint(err error, params chain.NetParams) string {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		return ""
	}
	network := ""
	if params.Name != chain.MainNet.Name {
		network = " -" + params.Name
	}
	return fmt.Sprintf("\n\nSolo mining needs a node with its RPC on, and a node has it off unless asked:\n\n"+
		"    powmachinad%s -rpc 127.0.0.1:%d\n\n"+
		"The node inside the desktop wallet cannot be mined against — run powmachinad on its own,\n"+
		"or mine to a pool with --pool.", network, params.RPCPort)
}

// plainPoolWarning is what the miner says once at the start when its own finality key goes over a
// connection without TLS ("" otherwise). The key signs the blocks the server asks for, and on such
// a connection whoever sits between the miner and the pool can ask in the server's place. An address
// without a scheme is dialled as plain TCP too (stratum.Client).
func plainPoolWarning(pool string, ownKey bool) string {
	if !ownKey || strings.HasPrefix(pool, "stratum+ssl://") || strings.HasPrefix(pool, "stratum+tls://") {
		return ""
	}
	return "WARNING: the connection to the pool is not encrypted, and the miner signs with its own finality key what the pool asks for — " +
		"somebody on the path could ask the key to sign too; use stratum+ssl:// where the pool has it, or --finality-key=none"
}

// openFinalityKey opens (or makes) the miner's own finality key for stratum. A key that cannot be
// had is not a reason to stop mining: the miner says so and mines with the server's key.
func openFinalityKey(spec, network string, genesisID [32]byte, logger *log.Logger) *finkey.Signer {
	path := spec
	switch spec {
	case "none", "off", "":
		return nil
	case "auto":
		dir, err := os.UserConfigDir()
		if err != nil {
			logger.Printf("finality: no config directory (%v) — mining with the pool's key; --finality-key=<file> sets one", err)
			return nil
		}
		dir = filepath.Join(dir, "powmachina-miner", network)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			logger.Printf("finality: %v — mining with the pool's key; --finality-key=<file> sets one", err)
			return nil
		}
		path = filepath.Join(dir, "finality.key")
	}
	s, created, err := finkey.Load(path, path+".signed", genesisID)
	if err != nil {
		logger.Printf("finality: %v — mining with the pool's key", err)
		return nil
	}
	if s.RecordIgnored != "" {
		logger.Printf("finality: %s", s.RecordIgnored)
	}
	what := "finality key"
	if created {
		what = "a new finality key"
	}
	logger.Printf("%s %x… in %s — the blocks you find give it a seat in the finality quorum, and the miner signs for it", what, s.Pub[:6], path)
	return s
}
