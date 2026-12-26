package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"log"
	"math"
	"net"
	"powmachina/internal/store"
	"powmachina/internal/stratum"
	"sync"
	"sync/atomic"
	"time"

	"powmachina/internal/address"
	"powmachina/internal/blocksync"
	"powmachina/internal/chain"
	"powmachina/internal/finkey"
	"powmachina/internal/mh"
	"powmachina/internal/p2p"
	"powmachina/internal/work"
)

// Node ties together the header chain, the addrman and the peer manager: it listens, shakes
// hands, serves getheaders and syncs from a peer — exactly what a running network needs.
type Node struct {
	// geo is the map of where shares come from; nil = off (-geoip).
	geo     *shareGeo
	params  chain.NetParams
	chain   *chain.HeaderChain
	store   *store.Store
	mempool *chain.Mempool
	// snapshots is where savesnapshot writes copies of the chain (snapshot.go).
	snapshots snapshots
	// minedSum caches the sum of the block rewards for the rich list (Mined).
	minedSum minedCache
	// rewards keeps what the last blocks asked about paid (BlockReward).
	rewards rewardCache
	// orphans holds transactions whose parent has not arrived yet. Without it a child that
	// overtook its parent is silently dropped — and with chained payments that is a coin flip.
	orphans *chain.OrphanPool
	// datadir is the node directory; empty when running in memory. The mempool is dumped into it.
	datadir    string
	catchingUp bool // DAG auto mode: the node is catching up on history (guarded by mu)
	finality   *chain.FinalityState
	// signer is the node's finality key (finality.go); its blocks are its seats in the quorum.
	signer *finkey.Signer
	// stats: what the node counts about the network for /metrics (netstats.go); applyStart is
	// when the block being applied started (under applyMu).
	stats      netStats
	applyStart time.Time

	// applyLogAt, applyLogged: when the last "applied … bodies" line went out and how many bodies it
	// has not reported yet (under applyMu) — catching up, the line is written at most every 10 s.
	applyLogAt  time.Time
	applyLogged int

	noAttest   bool // the node keeps its key in its blocks but does not sign (tests)
	seatMu     sync.Mutex
	seats      map[[32]byte]chain.Seat    // block id → its seat (guarded by seatMu)
	quorums    map[[32]byte]*chain.Quorum // block id → the quorum that finalizes it (guarded by seatMu)
	finalityMu sync.Mutex                 // one writer of the finality state file at a time
	// finalitySwept is when updateFinality last went through more than the newest heights (ns).
	finalitySwept atomic.Int64
	addrs         *p2p.AddrMan
	peers         *p2p.Manager
	verifier      *mh.Verifier
	epochs        *epochCache
	settled       settledIndex     // what the recent blocks settled (settlement.go)
	shares        *chain.SharePool // the verified shares a block could still settle
	sharePoW      sharePoW         // a share's PoW computed once for all its copies (sharepow.go)
	// shareOrphans are shares that came before the block they build on (shareorphans.go).
	shareOrphans shareOrphans
	nonce        uint64
	agent        string
	release      string       // the release this node is part of (SetRelease), sent in CmdGenesis
	genesisWatch genesisWatch // peers reporting another genesis (genesis_peers.go)
	nodeName     string
	minerKey     []byte     // where development mining (-mine) pays; the node has no keys otherwise
	genMu        sync.Mutex // generatetoaddress one at a time
	// applyMu serialises accepting a block (from a peer, submitblock, -mine) — one at a time.
	// It is an RWMutex and not a Mutex because of the **read** side: a mining template has to
	// see the tip and the mempool as one state. Applying a block moves the tip in
	// ApplyBlockDirect/ApplyStored and only then cleans the mempool in onBlockApplied, so a
	// template built in between gets the new tip with the old mempool — it carries a
	// transaction the new block has already confirmed, and the block the miner eventually
	// finds is thrown away with `invalid body: the input does not exist or is already spent`.
	// Template() therefore holds RLock, which makes the pair consistent. Nothing on that path
	// takes applyMu again, so it cannot deadlock.
	applyMu sync.RWMutex
	stratum *stratum.Server
	// stratumKick is the same server for telling it about a new tip without n.mu.
	stratumKick atomic.Pointer[stratum.Server]
	// blockSources are HTTP mirrors of block bodies (`-blocksource`). Accelerators, not authorities.
	blockSources []string

	// gate decides on incoming connections before the handshake (limits per machine, per
	// network, on unfinished handshakes and on connection rate). See internal/p2p/guard.go.
	gate *p2p.Gate
	// rejectLog rate-limits the log of rejected connections — a flood would otherwise fill the disk.
	rejectLog *p2p.TokenBucket
	// clockLog keeps the clock warning down to one line per 10 minutes.
	clockLog *p2p.TokenBucket
	rejected uint64
	// peerLog rate-limits the lines about peers that left or were banned (peerlog.go).
	peerLog *limitedLog
	// aloneLog keeps the line about the last peer leaving to one per 10 s.
	aloneLog *p2p.TokenBucket
	// dials is what the outbound loop has to say about failed dials; only that loop touches it.
	dials dialReport
	// fullDagDialFailed is set when the last dial that went to an address for its full-DAG
	// service failed; the next pick is then the ordinary one (outboundCandidate).
	fullDagDialFailed atomic.Bool
	// progress is when the chain last moved — a header accepted or a block applied — in Unix
	// nanoseconds, and stallWarned when the stalled tip was last reported (stall.go).
	progress    atomic.Int64
	stallWarned time.Time
	// banListPath is the file with active bans for the firewall (`-banlist`). Empty = not written.
	banListPath  string
	banListDirty bool

	// bodies tracks which block bodies are in flight — see bodysync.go.
	bodies *bodySync
	// bodyWake asks the body driver for a round now rather than at the next tick (wakeBodySync).
	// Capacity one: any number of wakes while a round runs collapse into one more round.
	bodyWake chan struct{}
	// closing is closed by Close and the maintenance loops end on it; loops waits for them.
	closing   chan struct{}
	closeOnce sync.Once
	loops     sync.WaitGroup
	// stopFirst are the servers that read the store from goroutines of their own (stratum, RPC,
	// /metrics, the block mirror): Close stops them, and waits for them, before anything else
	// (lifecycle.go). storeClosed is set under applyMu.Lock just before the store closes, and the
	// paths that read the store under applyMu.RLock check it.
	stopMu         sync.Mutex
	stopFirst      []func()
	serversStopped bool
	storeClosed    bool
	// clock collects how far our clock differs from the peers'. Consensus does not follow it
	// (that stays on the local clock), it is diagnostics — a machine with a shifted clock
	// otherwise cuts itself off the network silently and has no way to find out.
	clock p2p.ClockSkew
	// warmedEpoch is the epoch the node already started building ahead (under n.mu). Without
	// it the build would start over at every block before the boundary.
	warmedEpoch uint64
	// retiring is true while an old epoch's datasets are being freed (retireEpochs).
	retiring atomic.Bool
	// lastHeaderPoll is when the node last asked its peers for headers (under n.mu).
	lastHeaderPoll time.Time
	// lastBodyWarn is when the node last complained about a body nobody delivers (under n.mu).
	lastBodyWarn time.Time
	// verifyingHeaders counts the header batches being verified right now. A connection reads
	// one message at a time, so while its batch is being verified — over a minute for a full
	// message without the full DAG — no body can arrive on it, however willing the peer.
	verifyingHeaders atomic.Int32
	// reverted are the transactions of blocks the UTXO set rolled back in a reorg, and reorged
	// says that it did (both under applyMu). The mempool is brought in line with the new branch
	// once applying has caught up (settleMempool).
	reverted []*chain.Tx
	reorged  bool
	// bodyWaitID and bodyWaitSince say which body the UTXO set is waiting for and since when
	// (under n.mu) — a block whose body does not come is parked after bodyParkAfter.
	bodyWaitID    [32]byte
	bodyWaitSince time.Time
	// bodyStallWarns and blocksParked count the stuck-body warnings written and the blocks parked
	// for a missing body, for /metrics.
	bodyStallWarns atomic.Uint64
	blocksParked   atomic.Uint64
	// lastParkedAsk is when the bodies of parked blocks were last asked for (under n.mu).
	lastParkedAsk time.Time
	// lastAttestPoll is when it last asked for missing finality attestations (under n.mu).
	lastAttestPoll time.Time

	// heldForks are the unknown fork bits that have reached the loud warning since the node
	// started (rpcbackend.go, heldForkWarnings).
	heldForksMu sync.Mutex
	heldForks   map[chain.Fork]bool

	mu    sync.Mutex
	conns map[string]*p2p.Conn // connections something can be sent to
	// fullDag are the connections whose peer said in its handshake that it holds the full DAG:
	// the ones shares go to — a light node drops them (settlement.go).
	fullDag map[string]bool
	// shareLinks are the compact-share dictionaries of every connection (sharewire.go).
	shareLinks map[string]*shareLink
	// gossips are the connections that take part in address gossip (addrgossip.go).
	gossips map[string]bool
	// peerReleases is the release each connection's peer said it runs, for peers on our genesis
	// (peer_releases.go). Forgotten with the connection.
	peerReleases map[string]peerRelease
	// listenPort is the P2P port the node listens on, 0 when it does not; it announces it.
	listenPort atomic.Uint32
	// manualPeers are the -addnode peers, set once by Bootstrap and kept connected by the
	// outbound loop (keepManualPeers).
	manualPeers []*manualPeer
	// live are ALL open connections including those before the handshake. `conns` gets them
	// only after the handshake, so without this Close would wait for a foreign peer's
	// handshake (20 s).
	live map[*p2p.Conn]struct{}
}

// NewNode builds a node with **in-memory** storage. For tests and for short runs — after a
// restart the chain is downloaded again. A production node wants OpenNode with a datadir.
func NewNode(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile) *Node {
	st, err := store.OpenMem()
	if err != nil {
		panic("the in-memory store cannot be opened: " + err.Error())
	}
	if err := st.InitGenesis(genesis); err != nil {
		panic("the genesis cannot be written: " + err.Error())
	}
	return newNode(params, genesis, profile, st)
}

// OpenNode opens a node over a datadir. This is the production path: the chain is stored on
// disk, so a restart means seconds rather than a resync.
//
// It also returns the height it continues at — the caller should print it so the operator
// sees that nothing was lost.
func OpenNode(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile,
	datadir string) (*Node, uint64, error) {
	return OpenNodeWith(params, genesis, profile, datadir, store.Options{})
}

// OpenNodeWith is OpenNode with storage options — for instance with the transaction index on.
//
// When an index is turned on over a directory that does not have one, the chain is walked
// from scratch. Without that the index would cover only newer blocks and older transactions
// would silently "not exist".
func OpenNodeWith(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile,
	datadir string, opt store.Options) (*Node, uint64, error) {
	return openNode(params, genesis, profile, datadir, opt, nil)
}

// OpenNodeWithDag is OpenNodeWith with the DAG mode set before anything is verified. Opening
// the datadir applies the blocks stored but not applied yet, and their PoW needs an epoch: with
// the mode set only afterwards, a -dag=light node built the full DAG there (gigabytes) and a
// small machine was killed for the memory on every start.
func OpenNodeWithDag(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile,
	datadir string, opt store.Options, dag dagMode) (*Node, uint64, error) {
	return openNode(params, genesis, profile, datadir, opt, &dag)
}

// openNodeReplacingForeign opens the datadir like OpenNodeWithDag, but on a test network it does
// not stop at a datadir from before a reset. The testnet's genesis changes with every reset, and a
// node updated across one found its old chain in the same directory and refused to start — in the
// wallet GUI with nothing the user could act on. The old directory is moved aside next to the new
// one (`testnet.replaced-<time>`), never deleted, and the node starts the new chain.
//
// Mainnet keeps refusing: its genesis never changes, so a foreign chain there means a mistake the
// operator has to look at, not a reset.
func openNodeReplacingForeign(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile,
	datadir string, opt store.Options, dag dagMode) (n *Node, height uint64, movedTo string, err error) {
	n, height, err = OpenNodeWithDag(params, genesis, profile, datadir, opt, dag)
	if err == nil || !errors.Is(err, store.ErrForeignGenesis) || params.Magic == chain.MainNet.Magic {
		return n, height, "", err
	}
	movedTo = datadir + ".replaced-" + time.Now().UTC().Format("20060102T150405Z")
	if rerr := os.Rename(datadir, movedTo); rerr != nil {
		return nil, 0, "", fmt.Errorf("%w; moving it aside to %s failed: %v", err, movedTo, rerr)
	}
	n, height, err = OpenNodeWithDag(params, genesis, profile, datadir, opt, dag)
	return n, height, movedTo, err
}

// clearInvalidMarks drops every mark on an invalid block in a datadir that is not open
// (-reconsider-invalid). A datadir that does not exist yet has none.
func clearInvalidMarks(datadir string) (int, error) {
	dir := filepath.Join(datadir, "chain")
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	st, err := store.Open(dir)
	if err != nil {
		return 0, err
	}
	defer st.Close()
	return st.ClearInvalid()
}

func openNode(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile,
	datadir string, opt store.Options, dag *dagMode) (*Node, uint64, error) {
	started := time.Now()
	startup := func(stage string, done, total uint64) {
		reportStartup(stage, done, total, time.Since(started))
	}
	startup("database", 0, 0)
	if err := os.MkdirAll(datadir, 0o700); err != nil {
		return nil, 0, fmt.Errorf("datadir: %w", err)
	}
	st, err := store.OpenWith(filepath.Join(datadir, "chain"), opt)
	if err != nil {
		return nil, 0, err
	}
	n := newNode(params, genesis, profile, st)
	if dag != nil {
		n.SetDagMode(*dag)
	}
	n.datadir = datadir
	if n.finality != nil {
		signer, err := loadFinalitySigner(datadir, n.chain.GenesisID())
		if err != nil {
			st.Close()
			return nil, 0, err
		}
		n.signer = signer
	}

	// The genesis has to be in storage, otherwise the height index has nothing to stand on.
	// It also catches a datadir from another network — a reason to refuse to start, not to overwrite it.
	if err := st.InitGenesis(genesis); err != nil {
		st.Close()
		return nil, 0, err
	}

	// The marks on invalid branches have to be in the chain before headers start loading —
	// otherwise an invalid branch would be taken back on startup and the node would stall on
	// the same block as before.
	//
	// A mark is only as good as the rules it was made under. Those of another release are
	// dropped first: a node that marked the first block of a fork on the old release would
	// otherwise refuse the upgraded chain for good.
	dropped, err := st.ReconsiderInvalid(params.RulesFingerprint())
	if err != nil {
		st.Close()
		return nil, 0, fmt.Errorf("the list of invalid blocks cannot be read: %w", err)
	}
	if dropped > 0 {
		log.Printf("%d blocks were marked invalid under other rules than this release has — the marks are dropped, the blocks are checked again", dropped)
	}
	bad, err := st.InvalidIDs()
	if err != nil {
		st.Close()
		return nil, 0, fmt.Errorf("the list of invalid blocks cannot be read: %w", err)
	}
	for _, id := range bad {
		n.chain.MarkInvalidLoaded(id)
	}
	if len(bad) > 0 {
		log.Printf("invalid branches in the datadir: %d", len(bad))
	}

	// A crash between the two durable steps of a reorg (rewriting the height index, then rolling
	// the UTXO set back to the fork) leaves the UTXO tip off the active branch. Restore and
	// ApplyStored both assume it is on the branch, so bring it back first — otherwise an otherwise
	// whole datadir would refuse to open.
	if err := st.ReconcileUTXOToIndex(); err != nil {
		st.Close()
		return nil, 0, fmt.Errorf("reconciling the UTXO set with the active branch failed: %w", err)
	}

	progress := func(done, total uint64) { startup("headers", done, total) }
	height, err := st.RestoreWithProgress(n.chain, progress)
	if err != nil {
		st.Close()
		return nil, 0, fmt.Errorf("restore from the datadir failed: %w", err)
	}
	// Blocks stored on disk but not applied yet — a crash between writing a body and applying
	// it is a normal state, not an error. Neither is a stored body that fails validation: a
	// body is stored before anything validates it, so the crash may have left one behind.
	startup("stored_blocks", height, height)
	applied, settled, err := n.applyStoredAtStart(height + 1000)
	if err != nil {
		st.Close()
		return nil, 0, err
	}
	if settled {
		// A block left the chain, so the headers end lower than Restore reported.
		_, height, _ = n.chain.Tip()
	}
	if applied > 0 {
		log.Printf("applied %d more blocks from disk (without the network)", applied)
		if t, err := st.Tip(); err == nil {
			height = t.Height
		}
	}

	// The transaction index has to cover the whole chain, otherwise older transactions would
	// silently "not exist" — and that looks like a valid answer, not like an error.
	if opt.TxIndex && !st.TxIndexReady() {
		startup("tx_index", 0, height)
		log.Printf("rebuilding the transaction index from scratch (up to height %d)…", height)
		t0 := time.Now()
		if err := st.ReindexTxs(func(h, tip uint64) {
			startup("tx_index", h, tip)
			if h > 0 {
				log.Printf("  reindex %d / %d", h, tip)
			}
		}); err != nil {
			st.Close()
			return nil, 0, fmt.Errorf("transaction reindex: %w", err)
		}
		log.Printf("transaction index done in %s", time.Since(t0).Round(time.Millisecond))
	}
	if opt.AddrIndex && !st.AddrIndexReady() {
		startup("address_index", 0, height)
		log.Printf("rebuilding the address index from scratch (up to height %d)…", height)
		t0 := time.Now()
		if err := st.ReindexAddrs(func(h, tip uint64) {
			startup("address_index", h, tip)
			if h > 0 {
				log.Printf("  address reindex %d / %d", h, tip)
			}
		}); err != nil {
			st.Close()
			return nil, 0, fmt.Errorf("address reindex: %w", err)
		}
		log.Printf("address index done in %s", time.Since(t0).Round(time.Millisecond))
	}

	startup("finality", height, height)
	n.loadFinality()

	// The mempool comes last: transactions are checked against a finished UTXO set and the
	// height the node really stands on.
	startup("mempool", height, height)
	n.loadMempool(height, time.Now())
	startup("network", height, height)
	log.Printf("startup: restored local state through header %d in %s", height, time.Since(started).Round(time.Millisecond))
	return n, height, nil
}

// applyStoredAtStart applies the bodies that are on disk above the UTXO tip, before the node
// has peers. It reports how many it applied and whether a body that failed left the chain.
//
// A body that fails validation is settled the way ApplyReadyBodies settles one: the block is
// marked invalid, or — when only the witnesses are at fault — this copy of it is dropped and
// the block parked. Returning the failure instead kept the datadir from opening: the body
// stayed where it was and every start stopped on it again.
//
// It is not ApplyReadyBodies itself, because that belongs to a running node: it attests the
// blocks it applies, warms epochs and wakes the miners, and here neither finality nor the
// mempool is loaded yet. What the two share is the judgement (validateStored), and with it
// the line between a block that is invalid and a block this node could not check — a failed
// read, a settlement it cannot verify. The second still stops the start, with nothing marked.
func (n *Node) applyStoredAtStart(upTo uint64) (applied int, settled bool, err error) {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	// Each round settles one body and the next stops where that body is now missing, so two
	// rounds are what there is; the bound only keeps a mistake from spinning.
	for round := 0; round < 8; round++ {
		var failed *chain.Block
		done, aerr := n.store.ApplyStored(upTo, store.ApplyHooks{
			Validate: func(b *chain.Block) error { return n.validateStored(b, &failed) },
		})
		applied += done
		if aerr == nil {
			return applied, settled, nil
		}
		if failed == nil {
			return applied, settled, aerr // the node could not check the block
		}
		// The verdict holds only for a block validated in its place: on the active branch the
		// headers were loaded along, right above the block the UTXO set stands on. Past the
		// point where the headers stopped loading the index is not checked against anything,
		// and a block validated against a state that is not its parent's fails for no fault
		// of its own.
		id := failed.Header.ID()
		tip, terr := n.store.Tip()
		if terr != nil {
			return applied, settled, terr
		}
		if active, ok := n.chain.BlockIDAt(uint64(failed.Header.Height)); !ok || active != id || failed.Header.PrevBlock != tip.ID {
			return applied, settled, aerr
		}
		if serr := n.settleFailedBodyLocked(failed, aerr); serr != nil {
			return applied, settled, serr
		}
		settled = true
	}
	return applied, settled, errors.New("the stored blocks keep failing validation")
}

func newNode(params chain.NetParams, genesis *chain.Header, profile mh.DagProfile,
	st *store.Store) *Node {
	addrs := p2p.NewAddrMan(nil)
	// On regtest we run on a LAN and on loopback, where private addresses have to pass. Not on
	// the public network: a node knocking on 10.0.0.0/8 from a cloud server looks like an
	// internal network scanner to the provider and earns abuse reports (`-allow-private`
	// overrides this).
	regtest := params.Magic == chain.RegTest.Magic
	addrs.AllowPrivate = regtest
	// Spreading connections across network groups is a defence against an eclipse attack, but
	// on regtest it would mean several nodes on one machine never connect: 127.0.0.1 is a
	// single group, so the second outbound connection would have nowhere to go.
	mgrCfg := p2p.DefaultManagerConfig()
	mgrCfg.RequireDistinctGroups = !regtest
	nonce := uint64(time.Now().UnixNano())
	// Development mining without -mineaddress pays to a throwaway key that is discarded — the
	// node holds no keys (the wallet is a separate process).
	var throwaway [32]byte
	if _, err := rand.Read(throwaway[:]); err != nil {
		panic(err)
	}
	minerPk, err := mh.SchnorrPubkey(&throwaway)
	if err != nil {
		panic(err)
	}
	// Finality is a property of the network: without a window it is off and the chain runs on
	// plain PoW (the finality spec).
	var finality *chain.FinalityState
	if params.FinalityWindow > 0 {
		finality = chain.NewFinalityState(genesis.ID())
	}
	n := &Node{
		params:   params,
		chain:    chain.NewHeaderChain(params, genesis, finality),
		finality: finality,
		store:    st,
		mempool:  chain.NewMempool(params),
		orphans:  chain.NewOrphanPool(),
		shares:   chain.NewSharePool(chain.DefaultSharePoolSize),
		conns:    make(map[string]*p2p.Conn),
		live:     make(map[*p2p.Conn]struct{}),
		minerKey: minerPk[:],
		addrs:    addrs,
		peers:    p2p.NewManager(mgrCfg, addrs, nonce),
		epochs:   newEpochCache(profile),
		bodies:   newBodySync(),
		bodyWake: make(chan struct{}, 1),
		closing:  make(chan struct{}),
		nonce:    nonce,
		agent:    p2p.UserAgentFor(""),
		gate:     p2p.NewGate(p2p.DefaultGateConfig(), nil, time.Now()),
		// one line about rejections per 10 s, with the count rejected in between
		rejectLog: p2p.NewTokenBucket(0.1, 1, time.Now()),
		clockLog:  p2p.NewTokenBucket(1.0/600, 1, time.Now()),
		peerLog:   newLimitedLog(time.Now()),
		aloneLog:  p2p.NewTokenBucket(0.1, 1, time.Now()),
		seats:     make(map[[32]byte]chain.Seat),
		quorums:   make(map[[32]byte]*chain.Quorum),
	}
	n.peers.OnBan = n.markBanListDirty
	n.peers.Drop = n.hangUp
	n.peers.Banned = n.logBan
	n.noteProgress()
	n.chain.SetVotes(n.shares.Votes)
	// A node in memory gets a key for its lifetime; OpenNode replaces it with the one in the datadir.
	if finality != nil {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		n.signer = finkey.New(priv, genesis.ID(), "")
	}

	return n
}

// SetNodeName sets the label the node introduces itself to peers under. Called before the
// network starts — after the handshake a change would mean nothing.
func (n *Node) SetNodeName(name string) error {
	if err := p2p.ValidateNodeName(name); err != nil {
		return err
	}
	n.nodeName = name
	n.agent = p2p.UserAgentFor(name)
	return nil
}

// SetMinerAddress sets where development mining (-mine) pays.
func (n *Node) SetMinerAddress(addr string) error {
	version, prog, err := address.Decode(n.params.Bech32HRP, addr)
	if err != nil {
		return err
	}
	if version != chain.ScriptVersionBasic || len(prog) != chain.PubkeyBytes {
		return fmt.Errorf("address %s cannot be used for a reward", addr)
	}
	n.mu.Lock()
	n.minerKey = prog
	n.mu.Unlock()
	return nil
}

// Close stops the maintenance loops, waits for them and closes storage. It is idempotent.
//
// The order matters: if storage closed before the body driver's tick finished, Pebble would
// panic on "pebble: closed" — and under load during shutdown that is a common state, not a
// theoretical one.
func (n *Node) Close() {
	n.closeOnce.Do(func() {
		// The servers first: their goroutines build templates and answer queries out of the
		// store, and on 2026-12-21 the stratum server's watch loop did so after the store was
		// closed — "panic: pebble: closed" on every `docker compose stop` of a stratum node.
		n.stopServers()
		// Closing the channel and unregistering the connections both happen under n.mu, so
		// there is no gap between "the node is closing" and "a goroutine just registered".
		n.mu.Lock()
		close(n.closing)
		live := make([]*p2p.Conn, 0, len(n.live))
		for c := range n.live {
			live = append(live, c)
		}
		n.mu.Unlock()
		// The connections are closed so the read loops end on an error right away. Without
		// that Wait would sit on a peer with nothing to send until ReadTimeout (90 s).
		for _, c := range live {
			c.Close()
		}
		n.loops.Wait()
		// The mempool dump goes before storage closes but after the loops — otherwise we would
		// be dumping a pool somebody is still writing to.
		n.saveMempool()
		// Anything that still reads the store under applyMu (a template, the share pool's
		// tally) has finished once the lock is ours, and whatever comes after sees storeClosed.
		n.applyMu.Lock()
		n.storeClosed = true
		n.epochs.close()
		if n.store != nil {
			if err := n.store.Close(); err != nil {
				log.Printf("⚠ storage did not close cleanly: %v", err)
			}
		}
		n.applyMu.Unlock()
	})
}

// services are the services the node advertises in the handshake. ServiceFullDag only when it really holds the full DAG.
func (n *Node) services() uint64 {
	s := p2p.ServiceFullNode | p2p.ServiceBlockRelay
	if n.epochs.isFull() {
		s |= p2p.ServiceFullDag
	}
	return s
}

// SetDagMode sets whether the node holds the full DAG. In auto mode it holds one only while catching up on history.
func (n *Node) SetDagMode(mode dagMode) {
	n.epochs.setMode(mode, n.syncing)
}

// Thresholds for the DAG auto mode. Hysteresis: a node 2 h behind (a restart, a network
// outage) does not rebuild a gigabyte back and forth — the full DAG only pays off over a
// long history.
const (
	syncingAfter = 24 * time.Hour // tip older → catching up on history, full DAG
	syncedWithin = time.Hour      // tip younger → we are at the tip, light
)

// syncing says whether the node is catching up on history. It is decided by the time of our
// own tip, which a foreign peer cannot move backwards.
func (n *Node) syncing() bool {
	tip, _, _ := n.chain.Tip()
	age := time.Since(tip.Timestamp())
	n.mu.Lock()
	defer n.mu.Unlock()
	switch {
	case age > syncingAfter:
		n.catchingUp = true
	case age < syncedWithin:
		n.catchingUp = false
	}
	return n.catchingUp
}

// pow returns the verifier for a given height. It builds the epoch if it does not have it yet.
func (n *Node) pow(height uint64) (chain.PoWChecker, error) {
	return n.epochs.forHeight(height)
}

func (n *Node) version() *p2p.VersionMsg {
	_, height, _ := n.chain.Tip()
	return &p2p.VersionMsg{
		Protocol:    p2p.ProtocolVersion,
		Services:    n.services(),
		Timestamp:   time.Now().Unix(),
		Nonce:       n.nonce,
		UserAgent:   n.agent,
		StartHeight: uint32(height),
		Relay:       true,
	}
}

// Listen accepts connections until the listener is closed.
//
// Everything cheap is decided **right after Accept, before the handshake**: bans, per-machine
// and per-network limits, the number of unfinished handshakes and the connection rate. A
// handshake costs a thread, memory and up to 20 seconds — nobody who would fail anyway may get one.
func (n *Node) Listen(ln net.Listener) {
	// Only a node listening where the internet reaches it announces itself. One listening on a
	// private address (a hidden node that its siblings in a VPN connect to) would otherwise be
	// announced under the public address its peers see it from — where nothing answers, and which
	// is exactly what it is hidden to keep to itself. A closed deployment (-allow-private) is
	// private throughout, so there it does.
	if a, ok := ln.Addr().(*net.TCPAddr); ok && (a.IP.IsUnspecified() || p2p.Routable(a.IP) || n.addrs.AllowPrivate) {
		n.listenPort.Store(uint32(a.Port))
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		conn := p2p.NewConn(c, n.params.Magic)
		addr := conn.RemoteAddress()
		if n.peers.IsBanned(addr) {
			n.reject(addr, "banned")
			conn.Close()
			continue
		}
		ticket, why := n.gate.Admit(addr, time.Now())
		if ticket == nil {
			n.reject(addr, why)
			conn.Close()
			continue
		}
		if !n.goTracked(func() { n.serve(conn, ticket) }) {
			// The node is closing — nobody will serve a new connection any more.
			ticket.Release()
			conn.Close()
			return
		}
	}
}

// reject logs a rejected connection — at most one line per 10 seconds, with the count
// rejected in between. A connection flood therefore cannot fill the disk with logs.
func (n *Node) reject(addr p2p.Address, why string) {
	n.mu.Lock()
	n.rejected++
	count := n.rejected
	ok := n.rejectLog.Take(1, time.Now())
	if ok {
		n.rejected = 0
	}
	n.mu.Unlock()
	if ok {
		log.Printf("rejected a connection from %v: %s (rejected since the last report: %d)", addr.IP, why, count)
	}
}

func (n *Node) serve(conn *p2p.Conn, ticket *p2p.Ticket) {
	defer conn.Close()
	defer ticket.Release()
	addr := conn.RemoteAddress()
	if !n.addLive(conn) {
		return
	}
	defer n.removeLive(conn)

	remote, err := conn.Handshake(n.version(), n.nonce, false)
	if err != nil {
		// A connection to ourselves is spotted by the accepting side (it reads version
		// first). The caller only gets a closed connection, so learning our own address
		// has to happen here.
		if errors.Is(err, p2p.ErrSelfConnection) {
			if !n.addrs.IsLocal(addr) {
				log.Printf("address %v is our own — dropped from the addrman", addr.IP)
			}
			n.addrs.MarkLocal(addr)
		}
		n.reject(addr, "handshake failed: "+err.Error())
		return
	}
	peer := p2p.NewPeer(addr, p2p.PeerInbound)
	if err := peer.CompleteHandshake(remote, n.nonce); err != nil {
		return
	}
	n.notePeerClock(remote)
	if _, err := n.peers.Add(peer); err != nil {
		n.reject(addr, err.Error())
		return
	}
	ticket.Established()
	// Remove is idempotent: the path through the read loop has taken the peer out already, so
	// that the line about it leaving counts the peers that are left.
	defer n.peers.Remove(addr)
	n.addConn(addr, conn, peer)
	defer n.removeConn(addr)
	if !n.peers.Holds(peer) {
		return // evicted before the connection was filed, so hangUp did not find it
	}
	log.Printf("peer %v connected (%s, height %d)", addr.IP, remote.UserAgent, remote.StartHeight)

	// Which chain we stand on goes first, before anything the peer could act on (genesis_peers.go).
	n.sendGenesis(conn)
	why := n.readLoop(conn, peer, p2p.InboundPeerLimits())
	n.peers.Remove(addr)
	n.logDisconnect(peer, why)
}

// workQueueBytes is how much a peer's messages may wait for their turn. Past it the reading stops
// until the queue drains, the way it did when every message was handled before the next was read.
const workQueueBytes = 8 << 20

// readLoop reads messages from a peer while the connection lives. A peer sending more than an
// honest peer ever sends gets misbehaviour points and is disconnected.
//
// Pings and pongs are answered as they are read. Everything else is handled in order by a worker
// of its own, because a batch of headers or blocks can take minutes to verify: RandomX without
// its dataset costs tens of milliseconds a header, 2 000 headers are a message. While the reading
// waited for that, neither side heard the other's ping for 90 s and both hung up, and a node on
// its first download never got past the first batch.
//
// It returns why the connection ended, for the log.
func (n *Node) readLoop(conn *p2p.Conn, peer *p2p.Peer, limits p2p.PeerLimits) (why string) {
	meter := p2p.NewPeerMeter(limits, time.Now())
	queue := make(chan *p2p.Message, 1024)
	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		pending int
		stopped bool
		failed  string // the handler error the worker stopped on
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for msg := range queue {
			size := p2p.HeaderSize + len(msg.Payload)
			mu.Lock()
			skip := stopped
			mu.Unlock()
			var err error
			if !skip {
				err = n.handle(conn, peer, msg)
			}
			mu.Lock()
			pending -= size
			if err != nil && !stopped {
				stopped = true
				failed = handlerReason(err)
				log.Printf("peer %v: %v", peer.Addr.IP, err)
				conn.Close() // the reading ends on it
			}
			cond.Broadcast()
			mu.Unlock()
		}
	}()
	defer func() {
		mu.Lock()
		stopped = true
		cond.Broadcast()
		mu.Unlock()
		close(queue)
		<-done
	}()

	for {
		msg, err := conn.Recv()
		if err != nil {
			// The worker closes the connection when a handler fails: that is the reason then,
			// not the closed socket the read ended on.
			mu.Lock()
			why = failed
			mu.Unlock()
			if why == "" {
				why = disconnectReason(err)
			}
			return why
		}
		size := p2p.HeaderSize + len(msg.Payload)
		if !meter.Allow(size, time.Now()) {
			n.peers.Charge(peer, p2p.MisbehaviorFlood, "too many messages")
			n.reject(peer.Addr, "sending too many messages")
			return "sending too many messages"
		}
		if msg.Command == p2p.CmdPing || msg.Command == p2p.CmdPong {
			if err := n.handle(conn, peer, msg); err != nil {
				log.Printf("peer %v: %v", peer.Addr.IP, err)
				return handlerReason(err)
			}
			continue
		}
		mu.Lock()
		for !stopped && pending > 0 && (pending+size > workQueueBytes || len(queue) == cap(queue)) {
			cond.Wait()
		}
		if stopped {
			why = failed
			mu.Unlock()
			return why
		}
		pending += size
		mu.Unlock()
		queue <- msg
	}
}

func (n *Node) handle(conn *p2p.Conn, peer *p2p.Peer, msg *p2p.Message) error {
	switch msg.Command {
	case p2p.CmdGenesis:
		return n.onGenesis(peer, msg.Payload)
	case p2p.CmdPing:
		// The payload is sent back, so its length has to be kept in check — otherwise a peer
		// would send a ping with a megabyte of data and we would pay for the reply.
		if len(msg.Payload) != p2p.PingPayloadSize {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return fmt.Errorf("ping has %d B, expected %d", len(msg.Payload), p2p.PingPayloadSize)
		}
		return conn.Send(&p2p.Message{Command: p2p.CmdPong, Payload: msg.Payload})

	case p2p.CmdPong:
		if err := conn.Pong(msg.Payload, time.Now()); err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		return nil

	case p2p.CmdGetHeaders:
		locator, err := p2p.DecodeGetHeaders(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		payload, err := p2p.EncodeHeaders(n.chain.HeadersFrom(locator, p2p.MaxHeadersPerMessage))
		if err != nil {
			return err
		}
		return conn.Send(&p2p.Message{Command: p2p.CmdHeaders, Payload: payload})

	case p2p.CmdGetData:
		items, err := p2p.DecodeGetData(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		asked := make(map[p2p.InvItem]bool, len(items))
		for _, it := range items {
			if asked[it] {
				continue // a repeat in one message would be a megabyte for 32 bytes
			}
			asked[it] = true
			switch it.Type {
			case p2p.InvBlock:
				b, err := n.store.Block(it.ID)
				if err != nil {
					continue
				}
				payload, err := p2p.EncodeBlock(b)
				if err != nil {
					return err
				}
				if err := conn.Send(&p2p.Message{Command: p2p.CmdBlock, Payload: payload}); err != nil {
					return err
				}
			case p2p.InvTx:
				e, ok := n.mempool.Get(it.ID)
				if !ok {
					continue
				}
				payload, err := p2p.EncodeTx(e.Tx)
				if err != nil {
					return err
				}
				if err := conn.Send(&p2p.Message{Command: p2p.CmdTx, Payload: payload}); err != nil {
					return err
				}
			}
		}
		return nil

	case p2p.CmdInv:
		items, err := p2p.DecodeInv(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		// We ask only for what we really do not have — and for a body only when we have a
		// verified header for it. Without one we have nothing to verify it against:
		// `acceptBlock` would drop it, so we would request megabytes of data and pay for
		// them for nothing.
		var want []p2p.InvItem
		needHeaders, needBodies := false, false
		for _, it := range items {
			switch it.Type {
			case p2p.InvTx:
				// A transaction from the orphan pool is not requested a second time: we have it
				// already, it is only missing a parent — and a second copy of the child will not
				// bring that.
				if _, have := n.mempool.Get(it.ID); !have && !n.orphans.Has(it.ID) {
					want = append(want, it)
				}
			case p2p.InvBlock:
				if n.store.HasBody(it.ID) {
					continue
				}
				if !n.chain.Has(it.ID) {
					// We do not know the announced block — it takes the same path as a sync:
					// headers first, bodies only after.
					needHeaders = true
					continue
				}
				needBodies = true
			}
			if len(want) >= p2p.MaxGetDataItems {
				break
			}
		}
		if needHeaders {
			if err := n.RequestHeaders(conn); err != nil {
				return err
			}
		}
		if needBodies {
			// We do not request bodies from here: the owner of those requests is the driver in
			// bodysync.go, which knows what is in flight and what has to be retried. Here we
			// only wake it up so an announced block does not wait for the next tick. The round
			// itself must not run here: this is the peer's read loop, and with a hundred peers
			// relaying the same inv it ran a hundred times per block, each one blocking this
			// peer on the slowest of all the others.
			n.wakeBodySync()
		}
		if len(want) == 0 {
			return nil
		}
		payload, err := p2p.EncodeGetData(want)
		if err != nil {
			return err
		}
		return conn.Send(&p2p.Message{Command: p2p.CmdGetData, Payload: payload})

	case p2p.CmdAttestation:
		att, err := p2p.DecodeAttestation(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		return n.attestationFrom(peer, att)

	case p2p.CmdGetAttest:
		// A peer asks for attestations it is missing (typically after a restart — finality
		// state lives in memory only and duplicates are deliberately not relayed).
		from, count, err := p2p.DecodeGetAttest(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		if n.finality == nil {
			return nil
		}
		// `from` and `count` are the peer's: an empty range and one that runs past the last height
		// are both answered with what there is, without the sum wrapping around.
		var list []chain.Attestation
		if count > 0 {
			to := from + uint64(count) - 1
			if to < from {
				to = math.MaxUint64
			}
			list = n.finality.InRange(from, to, p2p.MaxAttestPerMessage)
		}
		payload, err := p2p.EncodeAttestations(list)
		if err != nil {
			return err
		}
		return conn.Send(&p2p.Message{Command: p2p.CmdAttestations, Payload: payload})

	case p2p.CmdAttestations:
		list, err := p2p.DecodeAttestations(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorTooManyItems, "a list over the cap")
			return err
		}
		for _, att := range list {
			// The same path as an attestation from the network: the signature is verified, a
			// duplicate is dropped and whatever is new is relayed on. A bad signature ends the
			// list and the connection; the rest of what that peer sent is not looked at.
			if err := n.attestationFrom(peer, att); err != nil {
				return err
			}
		}
		return nil

	case p2p.CmdEquivocation:
		ev, err := p2p.DecodeEquivocation(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		if err := n.acceptEquivocation(ev, addrOf(peer)); err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		return nil

	case p2p.CmdGetAddr:
		n.answerGetAddr(conn, peer)
		return nil

	case p2p.CmdAddr:
		list, err := p2p.DecodeAddr(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		n.acceptAddrs(peer, list)
		return nil

	case p2p.CmdShares:
		return n.receiveShares(peer, msg.Payload)

	case p2p.CmdTx:
		tx, err := p2p.DecodeTx(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		return n.acceptTx(peer, tx, addrOf(peer))

	case p2p.CmdBlock:
		blk, err := p2p.DecodeBlock(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		return n.acceptBlock(peer, blk)

	case p2p.CmdHeaders:
		headers, err := p2p.DecodeHeaders(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorTooManyItems, "a list over the cap")
			return err
		}
		// How far the peer reaches is noted in acceptHeaders, from every header the node filed or
		// already had — including a message that brings nothing new. That is the only place the
		// number is refreshed after the handshake; without it `best_known` stays at the height
		// the peer had when it connected.
		added, err := n.acceptHeaders(peer, headers)
		if err != nil {
			return err
		}
		if added == 0 {
			return nil // nothing new — the sync is done
		}
		// Bodies are pulled by the driver according to what is missing between the UTXO tip and
		// the header tip — not according to what arrived in this message. A message can carry
		// up to MaxHeadersPerMessage headers, but a single getdata only fits MaxGetDataItems
		// bodies; driven by the message, the sync would stall there forever. The driver only
		// gets woken here, it runs in its own loop (see the inv case above for why).
		n.wakeBodySync()
		// The peer may have more headers; we keep asking while any keep coming.
		return n.RequestHeaders(conn)

	default:
		// Unknown messages are ignored — new protocol versions therefore do not knock old nodes over.
		return nil
	}
}

func (n *Node) acceptHeaders(peer *p2p.Peer, headers []*chain.Header) (int, error) {
	// The batch counts as being verified (bodysync.go holds the park clock for it) only from its
	// first header that passes the checks that cost nothing — one whose PoW is about to be
	// computed. Headers the node has, or cannot link, are turned away for free: a peer that kept
	// sending those would otherwise hold the clock, and the block whose body it withholds would
	// never be parked. A header that gets this far is either real work or a ban.
	verifying := false
	defer func() {
		if verifying {
			n.verifyingHeaders.Add(-1)
		}
	}()
	added, tipMoved, invalidSeen := 0, false, 0
	for _, h := range headers {
		// A message carries up to 2,000 headers, and on a light node a lane G header costs ~100 ms
		// of PoW: finishing the batch held a shutdown for over a minute and a half. Close waits for
		// this goroutine, so it stops between headers; what is verified so far is filed, the rest
		// comes again after the restart.
		select {
		case <-n.closing:
			return added, errNodeClosing
		default:
		}
		// The height in a header is whatever the peer wrote there. The epoch — a DAG of gigabytes
		// and a RandomX cache — is built only once the header links to a block we know, at the
		// height that follows it, and passes every other check that costs nothing.
		changed := false
		err := n.chain.CheckHeader(h)
		if err == nil {
			if !verifying {
				verifying = true
				n.verifyingHeaders.Add(1)
			}
			var pow chain.PoWChecker
			if pow, err = n.pow(uint64(h.Height)); err != nil {
				return added, err
			}
			changed, err = n.chain.AddHeader(h, pow)
		}
		switch {
		case err == nil:
			// The header is verified — store it. It reaches the height index only further
			// below, and only if it is on the active branch: the index is the manifest bodies
			// are pulled by and the chain is restored from after a restart.
			// With it goes the time we accepted it at, so a restart does not change how long
			// the node has held its chain (MESS counts by it).
			seen, _ := n.chain.SeenAt(h.ID())
			if perr := n.store.PutHeaderSeen(h, seen); perr != nil {
				return added, perr
			}
			n.stats.heard(h.ID(), time.Now())
			added++
			tipMoved = tipMoved || changed
			peer.NoteHeight(uint64(h.Height))
		case err == chain.ErrDuplicate:
			// A header the node has is one it verified: the peer reaches that far. The height of
			// a header that was not taken is only a number the peer wrote, and is not noted.
			peer.NoteHeight(uint64(h.Height))
			continue
		case err == chain.ErrUnknownParent:
			// The peer sent headers out of order or from another branch — not a reason to ban.
			continue
		case errors.Is(err, chain.ErrTimeTooNew):
			// "Too far in the future" is measured against our clock. When ours is behind, every
			// honest peer sends such headers — charging them would cut a node with a slow clock
			// off the network. The header is not filed; it will be offered again.
			continue
		case errors.Is(err, chain.ErrForkTooDeep):
			// A branch that leaves ours deeper than we would ever reorganize. The peer may be on
			// another chain, or we may be: neither is something to charge it for — a node that
			// was fed a wrong history would otherwise ban the honest network one peer at a time.
			continue
		case errors.Is(err, chain.ErrInvalidAncestor):
			// We have already thrown away a branch whose body failed validation. The peer
			// cannot know our verdict (it has a different UTXO set), so we do not punish it
			// for this — we just ignore it, and this time for free.
			invalidSeen++
			continue
		default:
			// Invalid PoW after all the cheap checks = an instant ban: an honest peer cannot
			// send it and every such header costs us a PoW computation.
			points := p2p.MisbehaviorBadHeader
			if errors.Is(err, chain.ErrBadPoW) {
				points = p2p.MisbehaviorBadPoW
			}
			n.peers.Charge(peer, points, fmt.Sprintf("an invalid header at height %d: %v", h.Height, err))
			return added, fmt.Errorf("invalid header at height %d: %w", h.Height, err)
		}
	}
	if tipMoved {
		// The height index is **not written** here. The only place that writes it is
		// ApplyReadyBodies under applyMu — if two places did it, two concurrent header
		// acceptances could overwrite the manifest with an older view of the chain and applying
		// would stop. The body driver is woken right after this function, so the index lags by at
		// most one round.
		//
		// Announce the new tip onwards. Without this the relay is **single-hop**: a block
		// reaches the miner's direct peers and stops there — a pool node and the public nodes
		// next to it grow while the hidden nodes behind them stand still.
		//
		// What is announced is a verified header, not a body: the receiver pulls the headers and
		// bodies itself from it, so 89 B travel instead of 256 kB.
		_, _, tip := n.chain.Tip()
		n.announce([]p2p.InvItem{{Type: p2p.InvBlock, ID: tip}}, addrOf(peer))
	}
	if added > 0 {
		n.noteProgress()
		_, height, id := n.chain.Tip()
		log.Printf("accepted %d headers, the tip is now %d (%x)", added, height, id[:6])
	}
	if invalidSeen > 0 {
		n.reject(peer.Addr, fmt.Sprintf("offers %d headers from an invalid branch", invalidSeen))
	}
	return added, nil
}

// RequestHeaders asks a peer for the headers after our tip.
//
// Called after every established outbound connection. Without it the node would connect but
// never learn that a longer chain exists.
func (n *Node) RequestHeaders(conn *p2p.Conn) error {
	payload, err := p2p.EncodeGetHeaders(n.chain.Locator())
	if err != nil {
		return err
	}
	return conn.Send(&p2p.Message{Command: p2p.CmdGetHeaders, Payload: payload})
}

// announceRaw sends a finished message to every peer except the source.
func (n *Node) announceRaw(cmd p2p.Command, payload []byte, except string) {
	n.mu.Lock()
	targets := make([]*p2p.Conn, 0, len(n.conns))
	for key, c := range n.conns {
		if key == except {
			continue
		}
		targets = append(targets, c)
	}
	n.mu.Unlock()
	for _, c := range targets {
		sendAsync(c, &p2p.Message{Command: cmd, Payload: payload})
	}
}

// acceptTx verifies a transaction, files it into the mempool and offers it to the other peers.
//
// An invalid transaction is not a reason to ban — it may be a conflict or something we have
// already seen. What costs points is a signature that does not hold and what cannot even be
// decoded (the caller handles that).
func (n *Node) acceptTx(peer *p2p.Peer, tx *chain.Tx, from string) error {
	_, height, _ := n.chain.Tip()
	id := tx.TxID()
	if _, err := n.mempool.Accept(tx, n.store, height+1); err != nil {
		// A missing parent is the only rejection worth retrying: a child and its parent travel
		// the network independently, so overtaking is not an exception. The other rejections
		// (signature, fee, conflict) do not change on a second attempt.
		var miss *chain.MissingInputs
		if errors.As(err, &miss) {
			if parents := n.orphans.Add(tx, miss.Outpoints, time.Now()); len(parents) > 0 {
				log.Printf("transaction %x is waiting for %d parents (%d in the orphan pool)",
					id[:6], len(parents), n.orphans.Len())
				n.requestParents(parents, from)
			}
		}
		// A signature that does not hold passed every cheap check, so it cost us the expensive
		// one; an honest node relays only what it verified itself.
		if errors.Is(err, chain.ErrBadTxSignature) && peer != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
		}
		return nil
	}
	log.Printf("transaction %x accepted into the mempool (%d in the pool)", id[:6], n.mempool.Len())
	n.announce([]p2p.InvItem{{Type: p2p.InvTx, ID: id}}, from)
	// An accepted transaction is a parent for those that overtook it.
	n.resolveOrphans([][32]byte{id}, from)
	return nil
}

// maxBlockPushBytes is the cap up to which a block is pushed to peers whole instead of being
// announced. A block of the Sharepool carries its settlement body, ~45 kB at 3,000 shares, and at a
// 30 s block every round trip of an `inv` is a share of the orphan rate — so the usual block is
// pushed. The cap is here so that a block at its limit (chain.MaxBlockWireBytes) × every peer never
// becomes the default. Above it the peer gets an `inv` and pulls what it wants — which is also where
// compact blocks (the shares a peer already has, by id) would belong one day.
const maxBlockPushBytes = 128 << 10

// announceBlock hands a new block to the peers **whole**: one header message and the body
// right behind it.
//
// Why not just an `inv`: with an announcement the peer has to ask for the headers, verify
// them, and only then may it ask for the body — and the body request is driven by the sync
// driver, so it is a round trip plus up to one driver tick **per hop**. When one of those
// requests goes unanswered, the next attempt is a whole timeout away. On a three-hop path that
// chain of waits can hold one body minutes behind, and because nothing can be applied past a
// hole, the UTXO set of every node stops with it.
//
// The body is pushed unsolicited, so it must stand on its own: the header goes first in the
// same stream, the receiver verifies its PoW as it does for any header, and only then does the
// body verify against it (storeBody). A peer that does not want it drops it — the cost is one
// message.
func (n *Node) announceBlock(blk *chain.Block, except string) {
	raw := blk.Serialize()
	if len(raw) > maxBlockPushBytes {
		n.announce([]p2p.InvItem{{Type: p2p.InvBlock, ID: blk.Header.ID()}}, except)
		return
	}
	headers, err := p2p.EncodeHeaders([]*chain.Header{blk.Header})
	if err != nil {
		n.announce([]p2p.InvItem{{Type: p2p.InvBlock, ID: blk.Header.ID()}}, except)
		return
	}
	body, err := p2p.EncodeBlock(blk)
	if err != nil {
		n.announce([]p2p.InvItem{{Type: p2p.InvBlock, ID: blk.Header.ID()}}, except)
		return
	}
	n.mu.Lock()
	targets := make([]*p2p.Conn, 0, len(n.conns))
	for key, c := range n.conns {
		if key == except {
			continue
		}
		targets = append(targets, c)
	}
	n.mu.Unlock()
	for _, c := range targets {
		// The order matters: a body whose header the peer does not know yet is dropped
		// (storeBody), so the header has to be in the stream first. Both go through one
		// sendAsync, which sends them one after the other on one goroutine.
		sendAsync(c, &p2p.Message{Command: p2p.CmdHeaders, Payload: headers},
			&p2p.Message{Command: p2p.CmdBlock, Payload: body})
	}
}

// announce offers items to every peer except the one they came from.
func (n *Node) announce(items []p2p.InvItem, except string) {
	payload, err := p2p.EncodeInv(items)
	if err != nil {
		return
	}
	n.mu.Lock()
	targets := make([]*p2p.Conn, 0, len(n.conns))
	for key, c := range n.conns {
		if key == except {
			continue
		}
		targets = append(targets, c)
	}
	n.mu.Unlock()

	for _, c := range targets {
		sendAsync(c, &p2p.Message{Command: p2p.CmdInv, Payload: payload})
	}
}

// sendAsync sends msgs to one peer, in the given order, on a goroutine of its own, and hangs up
// when a send fails — the same as the ping loop (PingPeers).
//
// A send holds the connection's write lock for up to WriteTimeout (30 s). Sent in a loop over
// every peer, one peer with a full TCP window held up the messages for all the others, and
// whoever was looping (the body driver, an announcement from a peer's read loop) stood still
// with it. Closing on an error ends the peer's read loop, which cleans up the rest; the sends
// already queued behind it then fail at once on the closed socket, so a dead peer costs at most
// one write timeout of goroutines, not one per message.
//
// What is given up is the order between two calls: two announcements to one peer may now arrive
// in either order. That is harmless — an inv, a getdata or an attestation is complete on its
// own, and a header that arrives ahead of its parent makes the peer ask for headers. Order
// within one call is kept, and that is the one that matters (a header before its body).
func sendAsync(c *p2p.Conn, msgs ...*p2p.Message) {
	go func() {
		for _, msg := range msgs {
			if err := c.Send(msg); err != nil {
				if ne := net.Error(nil); errors.As(err, &ne) && ne.Timeout() {
					sendTimeouts.Add(1)
				}
				c.Close()
				return
			}
		}
	}()
}

// sendTimeouts counts the sends of sendAsync that ran into the write deadline — each one hangs up
// on a peer that did not read for WriteTimeout. Only timeouts are counted: the sends queued behind
// one fail at once on the closed socket and say nothing new. It is per process rather than per
// Node because sendAsync has no node; a process runs one node (tests aside).
var sendTimeouts atomic.Uint64

// wakeBodySync asks the body driver for a round now. It never blocks: when a wake is already
// pending, that round will see whatever this caller wanted it to see. On a Node without the
// channel (built by hand in a test) the send on a nil channel simply falls to default.
func (n *Node) wakeBodySync() {
	select {
	case n.bodyWake <- struct{}{}:
	default:
	}
}

func (n *Node) addConn(addr p2p.Address, c *p2p.Conn, peer *p2p.Peer) {
	n.mu.Lock()
	n.conns[addr.String()] = c
	if n.fullDag == nil {
		n.fullDag = make(map[string]bool)
		n.gossips = make(map[string]bool)
		n.shareLinks = make(map[string]*shareLink)
	}
	link := newShareLink(c)
	link.peer = peer
	n.shareLinks[addr.String()] = link
	if peer != nil && peer.Version != nil && peer.Version.Services&p2p.ServiceFullDag != 0 {
		n.fullDag[addr.String()] = true
	}
	if peer != nil && addrPeer(peer) {
		n.gossips[addr.String()] = true
	}
	n.mu.Unlock()
}

func (n *Node) removeConn(addr p2p.Address) {
	n.mu.Lock()
	delete(n.conns, addr.String())
	delete(n.fullDag, addr.String())
	delete(n.gossips, addr.String())
	delete(n.shareLinks, addr.String())
	delete(n.peerReleases, addr.String())
	n.mu.Unlock()
}

// hangUp closes a peer's connection; its read loop cleans up the rest.
func (n *Node) hangUp(addr p2p.Address) {
	n.mu.Lock()
	c := n.conns[addr.String()]
	n.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

func addrOf(p *p2p.Peer) string { return p.Addr.String() }

// notePeerClock records the time from the handshake and says so now and then when the
// machine's clock is off.
//
// Why it is worth a line in the log: the allowed drift (NetParams.FutureDrift, 30 s) is measured
// against the **local** clock. A machine half a minute ahead produces blocks the network
// rejects; half a minute behind, it rejects foreign blocks as "too far in the future". From the
// outside that looks like a network outage.
func (n *Node) notePeerClock(remote *p2p.VersionMsg) {
	n.clock.Add(remote.Timestamp, time.Now())
	skew, off := n.clock.Off()
	if !off {
		return
	}
	n.mu.Lock()
	warn := n.clockLog.Take(1, time.Now())
	n.mu.Unlock()
	if warn {
		_, height, _ := n.chain.Tip()
		log.Printf("⚠ this machine's clock is %v off the network (median of the peers). "+
			"Above %v the network starts rejecting your blocks and you theirs — check NTP.",
			skew.Round(time.Second), n.params.FutureDrift(height+1))
	}
}

// ClockSkew is the clock offset from the network, for RPC.
func (n *Node) ClockSkew() (time.Duration, int) { return n.clock.Median() }

// acceptBlock takes a block body from the network: verifies it against the header manifest,
// stores it and applies everything whose turn has come.
//
// A body out of order is **neither applied nor dropped** — it is stored and waits until the
// UTXO set catches up below it (`ApplyReadyBodies`). Applied right away, the body of a new
// block announced over `inv` would end on "the block does not build on the tip", the handler
// would return an error and the read loop would hang up the connection. On every block.
func (n *Node) acceptBlock(peer *p2p.Peer, blk *chain.Block) error {
	if err := n.storeBody(peer, blk); err != nil {
		return err
	}
	return n.ApplyReadyBodies()
}

// submitblock errors — a miner tells from them whether to take a new template right away.
var (
	ErrBlockStale     = errors.New("the block does not build on the current tip (stale) — take a new template")
	ErrBlockDuplicate = errors.New("we already have the block")
)

// SubmitBlock accepts a block mined by a miner (RPC submitblock, and -mine too): it verifies
// the header including PoW and the lane rotation, the body, stores it, cleans the mempool and
// announces it to the peers. The block has to build on the current tip — a miner does not
// mine onto a side branch.
func (n *Node) SubmitBlock(blk *chain.Block) error {
	err := n.submitBlock(blk)
	switch {
	case err == nil:
		n.stats.inc(&n.stats.submits, "accepted")
	case errors.Is(err, ErrBlockStale):
		n.stats.inc(&n.stats.submits, "stale")
	case errors.Is(err, ErrBlockDuplicate):
		n.stats.inc(&n.stats.submits, "duplicate")
	default:
		n.stats.inc(&n.stats.submits, "invalid")
	}
	return err
}

func (n *Node) submitBlock(blk *chain.Block) error {
	n.applyMu.Lock()
	defer n.applyMu.Unlock()
	if n.storeClosed {
		return errNodeClosing
	}
	n.applyStart = time.Now()
	h := blk.Header
	id := h.ID()
	if n.chain.Has(id) {
		return ErrBlockDuplicate
	}
	// A block on the tip, or — while the tip's body is on its way — on the applied block below it,
	// which is what the node's templates build on then (workParent in rpcbackend.go). Anything else
	// is stale. In both cases the store stands on the block's parent, so the body is validated
	// against exactly the state it was built on.
	beside := false
	if tip, tipHeight, tipID := n.chain.Tip(); h.PrevBlock != tipID || uint64(h.Height) != tipHeight+1 {
		_, parentHeight, parentID, ready := n.workParent(tip, tipHeight, tipID, true)
		if !ready || parentID == tipID || h.PrevBlock != parentID || uint64(h.Height) != parentHeight+1 {
			return ErrBlockStale
		}
		beside = true
	}
	// The body is verified before the header goes into the chain — a header without a valid
	// body would otherwise move the header tip to a block that will never have one.
	if err := blk.ValidateBlock(n.store, n.params); err != nil {
		return fmt.Errorf("invalid body: %w", err)
	}
	if err := n.checkSettlement(blk); err != nil {
		return fmt.Errorf("invalid settlement: %w", err)
	}
	pow, err := n.pow(uint64(h.Height))
	if err != nil {
		return err
	}
	if _, err := n.chain.AddHeader(h, pow); err != nil {
		return fmt.Errorf("invalid header: %w", err)
	}
	n.stats.heard(id, n.applyStart)
	// The header first, with the time we accepted it at; PutBlock keeps no time.
	seen, _ := n.chain.SeenAt(id)
	if err := n.store.PutHeaderSeen(h, seen); err != nil {
		return err
	}
	if err := n.store.PutBlock(blk); err != nil {
		return err
	}
	if beside {
		if _, _, tipID := n.chain.Tip(); tipID != id {
			// The header chain kept the other block as its tip (more work, or it wins the tie).
			// Ours is valid and stored, and it is announced like any block: if the tip's body never
			// comes, the tip is parked and this block takes its place everywhere it reached — then
			// it is applied the way a block from a peer is (ApplyReadyBodies). It is not applied
			// now, because the UTXO set follows the active branch. The miner hears "stale", so the
			// stratum server hands the work in as a share too, which the Sharepool pays whichever
			// block wins.
			n.announceBlock(blk, "")
			return fmt.Errorf("%w: %w", ErrBlockStale, work.ErrBlockBeside)
		}
	}
	if _, err := n.store.ApplyBlockDirect(blk); err != nil {
		return err
	}
	// The announcement first (propagation is time-sensitive), then the same thing a block from
	// the network does.
	//
	// One function for both paths matters here: a mining node goes through ApplyBlockDirect and
	// not through ApplyStored, so everything hanging off `onBlockApplied` would otherwise
	// silently be missing on a mining node — the tip mark update, for one.
	n.announceBlock(blk, "")
	n.onBlockApplied(blk)
	return nil
}

// requestBodies asks for the bodies of blocks whose headers we already have verified.
func (n *Node) requestBodies(conn *p2p.Conn, peer *p2p.Peer, ids [][32]byte) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > p2p.MaxGetDataItems {
		ids = ids[:p2p.MaxGetDataItems]
	}
	payload, err := p2p.EncodeGetData(p2p.BlockItems(ids))
	if err != nil {
		return err
	}
	if err := conn.Send(&p2p.Message{Command: p2p.CmdGetData, Payload: payload}); err != nil {
		return err
	}
	for range ids {
		msg, err := conn.Recv()
		if err != nil {
			return err
		}
		if msg.Command != p2p.CmdBlock {
			continue
		}
		blk, err := p2p.DecodeBlock(msg.Payload)
		if err != nil {
			n.peers.Charge(peer, p2p.MisbehaviorBadMessage, "a malformed message")
			return err
		}
		if err := n.acceptBlock(peer, blk); err != nil {
			return err
		}
	}
	return nil
}

// SyncFrom connects to a peer and pulls the headers from it.
func (n *Node) SyncFrom(hostport string) error {
	conn, err := p2p.Dial(hostport, n.params.Magic)
	if err != nil {
		return err
	}
	defer conn.Close()

	remote, err := conn.Handshake(n.version(), n.nonce, true)
	if err != nil {
		return err
	}
	addr := conn.RemoteAddress()
	peer := p2p.NewPeer(addr, p2p.PeerOutboundFull)
	if err := peer.CompleteHandshake(remote, n.nonce); err != nil {
		return err
	}
	if _, err := n.peers.Add(peer); err != nil {
		return err
	}
	defer n.peers.Remove(addr)
	n.addConn(addr, conn, peer)
	defer n.removeConn(addr)
	n.addrs.Add(addr, addr.IP)
	n.addrs.Good(addr)
	log.Printf("connected to %s (%s, height %d)", hostport, remote.UserAgent, remote.StartHeight)

	// We pull headers while the peer keeps sending new ones.
	for round := 0; round < 1000; round++ {
		payload, err := p2p.EncodeGetHeaders(n.chain.Locator())
		if err != nil {
			return err
		}
		if err := conn.Send(&p2p.Message{Command: p2p.CmdGetHeaders, Payload: payload}); err != nil {
			return err
		}
		msg, err := conn.Recv()
		if err != nil {
			return err
		}
		if msg.Command != p2p.CmdHeaders {
			continue
		}
		headers, err := p2p.DecodeHeaders(msg.Payload)
		if err != nil {
			return err
		}
		if len(headers) == 0 {
			_, height, id := n.chain.Tip()
			log.Printf("synced: height %d, tip %x, UTXO %d outputs",
				height, id[:6], n.coinCount())
			return nil
		}
		if _, err := n.acceptHeaders(peer, headers); err != nil {
			return err
		}
		// Bodies are only requested after the headers are verified — those are now a verified
		// manifest, so bodies can be pulled from several sources in parallel (the sync design).
		_, tipHeight, _ := n.chain.Tip()
		err = n.bulkFetch(context.Background(), conn, peer.Addr.String(), tipHeight)
		if errors.Is(err, blocksync.ErrNoSources) {
			// Nothing to pull from in parallel — the classic one-at-a-time path.
			ids := make([][32]byte, 0, len(headers))
			for _, h := range headers {
				id := h.ID()
				if !n.store.HasBody(id) && n.chain.Has(id) {
					ids = append(ids, id)
				}
			}
			err = n.requestBodies(conn, peer, ids)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// MineBlocks mines n blocks (regtest and development only — real mining is a separate miner).
func (nd *Node) MineBlocks(count int) error {
	for i := 0; i < count; i++ {
		_, height, tipID := nd.chain.Tip()
		lanes := nd.chain.AllowedLanesNow(time.Now())
		if len(lanes) == 0 {
			return fmt.Errorf("no lane is allowed")
		}
		// Prefer the cheapest allowed lane. Lane C is RandomX and in light mode costs ~20 ms
		// per hash, so development mining would needlessly take minutes. The rotation rule
		// forces alternation anyway, so lane C gets exercised too.
		lane := lanes[0]
		for _, l := range lanes {
			if l == mh.LaneG {
				lane = l
				break
			}
		}
		bits, err := nd.chain.NextBitsFor(lane)
		if err != nil {
			return err
		}
		var extra [32]byte
		if _, err := rand.Read(extra[:]); err != nil {
			return err
		}
		selected := nd.mempool.Select(chain.MaxBlockBytes-chain.MaxCoinbaseBytes,
			chain.MaxBlockStorageMass-chain.CoinbaseStorageMassReserve)
		nd.mu.Lock()
		minerKey := nd.minerKey
		nd.mu.Unlock()
		payouts, err := chain.CreditPayouts(height+1, nd.store)
		if err != nil {
			return err
		}
		cb := chain.BuildCoinbase(height+1, payouts, extra, nd.params)
		blk := &chain.Block{
			Header: &chain.Header{Version: nd.params.BlockVersion(height + 1), PrevBlock: tipID, Bits: bits,
				Height: uint32(height + 1), Lane: lane},
			Txs: append([]*chain.Tx{cb}, selected...),
		}
		copy(blk.Share.Payout[:], minerKey)
		// The heaviest share a block can be: a block is the only share this miner publishes, so
		// it is worth the most units it can claim (the Sharepool spec §2.2).
		blk.Share.Weight = chain.MaxShareWeight
		if key := nd.FinalityKey(); key != nil {
			blk.Share.FinalityKey = *key
		}
		settlement, err := nd.templateSettlement(tipID, height)
		if err != nil {
			return err
		}
		blk.Settlement = *settlement
		chain.SealCoinbase(blk.Txs, nd.store.CreditsRoot())
		pow, err := nd.pow(height + 1)
		if err != nil {
			return err
		}
		blk.Seal()
		h := blk.Header
		// The clock, or the earliest time the chain allows when blocks come faster than it. The
		// bound is never above the parent's time, so mining hundreds of blocks within a second
		// on regtest does not walk the chain into the future and past the allowed drift.
		h.Time = uint32(time.Now().Unix())
		if low := nd.chain.MinTime(); h.Time < low {
			h.Time = low
		}

		mined := false
		for nonce := uint64(0); nonce < 5_000_000; nonce++ {
			h.Nonce = nonce
			ok, err := pow.VerifyPoW(h)
			if err != nil {
				return err
			}
			if ok {
				if err := nd.SubmitBlock(blk); err != nil {
					return fmt.Errorf("our own block did not pass: %w", err)
				}
				mined = true
				break
			}
		}
		if !mined {
			return fmt.Errorf("no nonce found for lane %s", lane)
		}
		_, newHeight, id := nd.chain.Tip()
		log.Printf("mined block %d in lane %s (%x), UTXO: %d outputs",
			newHeight, lane, id[:6], nd.coinCount())
	}
	return nil
}

// coinCount is the number of coins in the UTXO set. It only logs an error — this is a number for the log, not for consensus.
func (n *Node) coinCount() int {
	c, err := n.store.CoinCount()
	if err != nil {
		log.Printf("⚠ the UTXO set cannot be counted: %v", err)
		return -1
	}
	return c
}

// markBanListDirty is called after every ban. The write itself is done by writeBanListLoop —
// during a storm of bans, rewriting the file on each one would cost more than the ban itself.
func (n *Node) markBanListDirty() {
	n.mu.Lock()
	n.banListDirty = true
	n.mu.Unlock()
}

// writeBanListLoop writes the active bans into the file for the firewall (`-banlist`), at most
// once per 5 seconds, and once a minute even without a new ban — so expired bans disappear
// from the file.
//
// The write is atomic (temporary file + rename): the firewall never reads a half-written file.
// Format: one IPv4 address or IPv6 /64 network per line — straight for `nft add element`.
func (n *Node) writeBanListLoop(stop <-chan struct{}) {
	if n.banListPath == "" {
		return
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var sinceFull int
	write := func() {
		entries := n.peers.ActiveBans()
		tmp := n.banListPath + ".tmp"
		data := []byte(strings.Join(entries, "\n"))
		if len(entries) > 0 {
			data = append(data, '\n')
		}
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			log.Printf("⚠ the ban list cannot be written: %v", err)
			return
		}
		if err := os.Rename(tmp, n.banListPath); err != nil {
			log.Printf("⚠ the ban list cannot be moved into place: %v", err)
		}
	}
	write()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			sinceFull++
			n.mu.Lock()
			dirty := n.banListDirty
			n.banListDirty = false
			n.mu.Unlock()
			if dirty || sinceFull >= 12 {
				sinceFull = 0
				write()
			}
		}
	}
}

// SetBanListPath sets the file with bans for the firewall.
// AllowPrivateNet allows connecting to private ranges. Used for a closed deployment of your
// own; on the public network it is a path to an abuse report from the provider.
func (n *Node) AllowPrivateNet() { n.addrs.AllowPrivate = true }

func (n *Node) SetBanListPath(path string) { n.banListPath = path }
