// powm-chainsnap turns a copy of a node's chain (the RPC method savesnapshot) into a snapshot that
// can be published: it removes what belongs to that node, replays the chain from the genesis against
// the stored state and packs it.
//
//	powm-chainsnap -in <copy> -out <directory> [-testnet|-regtest]
//
// Out: powmachina-<network>-<height>.tar.gz, which unpacks to <network>/chain inside a node's
// -datadir, and snapshot.json saying what is in it. The copy in -in is changed.
//
// It does not check the proof of work: compare the block ID it prints with a node of your own that
// verified the chain, before signing.
package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/store"
)

// manifest is snapshot.json.
type manifest struct {
	Network string `json:"network"`
	Genesis string `json:"genesis"`
	Height  uint64 `json:"height"`
	Block   string `json:"block"`
	// Time is the block's own time, not the time the file was made.
	Time   string `json:"time"`
	File   string `json:"file"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
	// Unpacked is the size on disk after unpacking.
	Unpacked int64 `json:"unpacked_bytes"`
}

func main() {
	log.SetFlags(0)
	in := flag.String("in", "", "the copy made by savesnapshot (it is changed)")
	out := flag.String("out", ".", "the directory to write the archive into")
	testnet := flag.Bool("testnet", false, "a testnet chain")
	regtest := flag.Bool("regtest", false, "a regtest chain")
	flag.Parse()
	if *in == "" || flag.NArg() > 0 || (*testnet && *regtest) {
		flag.Usage()
		os.Exit(2)
	}
	params := chain.MainNet
	if *testnet {
		params = chain.TestNet
	} else if *regtest {
		params = chain.RegTest
	}
	m, err := run(*in, *out, params)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s\n%s block %d %s\n", m.File, m.Network, m.Height, m.Block)
}

func run(in, out string, params chain.NetParams) (*manifest, error) {
	// Opening a directory that is not a chain would create one there.
	if _, err := os.Stat(filepath.Join(in, "CURRENT")); err != nil {
		if found, _ := filepath.Glob(filepath.Join(in, "marker.*")); len(found) == 0 {
			return nil, fmt.Errorf("%s is not a copy of a chain", in)
		}
	}
	if err := store.StripSnapshot(in); err != nil {
		return nil, err
	}
	start := time.Now()
	tip, err := store.VerifySnapshot(in, params, func(h, top uint64) { log.Printf("replayed %d / %d", h, top) })
	if err != nil {
		return nil, err
	}
	log.Printf("the stored state follows from the blocks (%s)", time.Since(start).Round(time.Second))

	s, err := store.Open(in)
	if err != nil {
		return nil, err
	}
	hdr, err := s.Header(tip.ID)
	if cerr := s.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	genesis := chain.Genesis(params).ID()
	m := &manifest{Network: params.Name, Genesis: hex.EncodeToString(genesis[:]), Height: tip.Height,
		Block: hex.EncodeToString(tip.ID[:]), Time: hdr.Timestamp().UTC().Format(time.RFC3339),
		File: fmt.Sprintf("powmachina-%s-%d.tar.gz", params.Name, tip.Height)}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return nil, err
	}
	if err := pack(in, filepath.Join(out, m.File), params.Name+"/chain", hdr.Timestamp().UTC(), m); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return m, os.WriteFile(filepath.Join(out, "snapshot.json"), append(raw, '\n'), 0o644)
}

// pack writes the files of `dir` under `prefix`. The entries carry no user, no modes of the machine
// they come from and the block's time.
func pack(dir, file, prefix string, when time.Time, m *manifest) (err error) {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(file)
		}
	}()
	sum := sha256.New()
	zw := gzip.NewWriter(io.MultiWriter(f, sum))
	tw := tar.NewWriter(zw)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, d := range []string{filepath.Dir(prefix) + "/", prefix + "/"} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d, Mode: 0o700, ModTime: when}); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if e.Name() == "LOCK" {
			continue
		}
		if !e.Type().IsRegular() {
			return fmt.Errorf("%s does not belong in a chain", e.Name())
		}
		if err := add(tw, filepath.Join(dir, e.Name()), prefix+"/"+e.Name(), when, m); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	m.Bytes, m.SHA256 = st.Size(), hex.EncodeToString(sum.Sum(nil))
	return nil
}

func add(tw *tar.Writer, path, name string, when time.Time, m *manifest) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: st.Size(), Mode: 0o600, ModTime: when}); err != nil {
		return err
	}
	m.Unpacked += st.Size()
	_, err = io.Copy(tw, f)
	return err
}
