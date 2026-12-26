package walletrpc

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"powmachina/internal/chain"
	"powmachina/internal/wallet"
)

// Wallet management: create, restore from the words, open, close.
//
// This is **for the GUI**, not for an exchange. An exchange gets its wallets through `-wallet-file` at
// startup and never needs RPC to be able to touch files on disk. That is why these methods sit behind
// the `-allow-manage` flag and pretend not to exist without it: whoever obtains an exchange's RPC token
// must not be able to create or open a wallet at an arbitrary path.
//
// The GUI (Tauri) starts wallet-rpc itself, on 127.0.0.1, with a random token for that one run — there
// the flag is on.

// manageMethods are the management methods. They are `walletless` — they do not need a loaded wallet,
// because they are the ones about to create or open it.
var manageMethods = map[string]bool{
	"createwallet": true, "restorewallet": true, "loadwallet": true,
	"unloadwallet": true, "getseed": true,
}

// walletName is the name a wallet lives under in `/wallet/<name>`: the file name without its path.
// Two files with the same name in different directories would otherwise overlap.
func walletName(path string) string {
	return strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
}

// freeName says whether a new wallet can be made at a path. It is asked before anything is written: a
// wallet that is created and then cannot be served leaves a file whose words nobody has seen.
func (s *Server) freeName(path string) error {
	// Overwriting an existing wallet would mean deleting keys. Never.
	if _, err := os.Lstat(path); err == nil {
		return &rpcError{codeWalletError, "the file already exists: " + path}
	}
	name := walletName(path)
	if name == "" {
		return &rpcError{codeInvalidParam, "the wallet file needs a name"}
	}
	if _, _, dup := s.lookup(name); dup {
		return nameTaken(name)
	}
	return nil
}

func nameTaken(name string) error {
	return &rpcError{codeWalletError, fmt.Sprintf("another wallet named %q is open; unload it first or use another file name", name)}
}

// sameFile says whether two paths lead to one existing file.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// manage handles the management methods. `AllowManage` is checked by the caller.
func (s *Server) manage(method string, a args) (any, error) {
	switch method {
	case "createwallet":
		s.manageMu.Lock()
		defer s.manageMu.Unlock()
		return s.createWallet(a)
	case "restorewallet":
		s.manageMu.Lock()
		defer s.manageMu.Unlock()
		return s.restoreWallet(a)
	case "loadwallet":
		s.manageMu.Lock()
		defer s.manageMu.Unlock()
		return s.loadWallet(a)
	case "unloadwallet":
		return s.unloadWallet(a)
	case "getseed":
		return s.getSeed(a)
	}
	return nil, &rpcError{codeMethodNotFound, "Method not found: " + method}
}

// createWallet creates a new wallet. It returns the **24 words** — the only time the server hands them
// out on its own. The caller has to show them to a person and store them nowhere. The optional third
// parameter is a BIP39 passphrase; it is not returned — the caller has to have it written down.
func (s *Server) createWallet(a args) (any, error) {
	path, err := a.str(0, "")
	if err != nil {
		return nil, err
	}
	pass, err := a.str(1, "")
	if err != nil {
		return nil, err
	}
	passphrase, err := a.str(2, "")
	if err != nil {
		return nil, err
	}
	if path == "" || pass == "" {
		return nil, &rpcError{codeInvalidParam, "createwallet requires a path and a password"}
	}
	if err := wallet.CheckPassphrase(passphrase); err != nil {
		return nil, &rpcError{codeInvalidParam, err.Error()}
	}
	if err := s.freeName(path); err != nil {
		return nil, err
	}
	birth := s.birthHeight()
	w, mnemonic, err := wallet.CreateWithPassphrase(path, pass, passphrase, s.params(), birth)
	if err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	name := walletName(path)
	if err := s.AddWallet(name, w); err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	addr, err := w.NewAddress("")
	if err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	return map[string]any{"name": name, "address": addr, "mnemonic": mnemonic,
		"passphrase": passphrase != "", "birth_height": birth}, nil
}

// restoreWallet restores a wallet from 24 words. `birth` is the height to scan from — without it the
// whole history is scanned, which is right for a restore, it just takes time. The optional fifth
// parameter is the BIP39 passphrase the wallet was created with; a wrong one restores another wallet.
// The optional sixth is the lookahead (wallet.SetLookahead), for a wallet that comes back incomplete.
func (s *Server) restoreWallet(a args) (any, error) {
	path, err := a.str(0, "")
	if err != nil {
		return nil, err
	}
	pass, err := a.str(1, "")
	if err != nil {
		return nil, err
	}
	mnemonic, err := a.str(2, "")
	if err != nil {
		return nil, err
	}
	birth, err := a.uint(3, 0)
	if err != nil {
		return nil, err
	}
	passphrase, err := a.str(4, "")
	if err != nil {
		return nil, err
	}
	if n, err := a.uint(5, 0); err != nil {
		return nil, err
	} else if n > wallet.MaxLookahead {
		return nil, &rpcError{codeInvalidParam, fmt.Sprintf("lookahead can be at most %d", wallet.MaxLookahead)}
	}
	if path == "" || pass == "" || mnemonic == "" {
		return nil, &rpcError{codeInvalidParam, "restorewallet requires a path, a password and the words"}
	}
	if err := wallet.CheckPassphrase(passphrase); err != nil {
		return nil, &rpcError{codeInvalidParam, err.Error()}
	}
	if err := s.freeName(path); err != nil {
		return nil, err
	}
	w, err := wallet.RestoreWithPassphrase(path, pass, mnemonic, passphrase, s.params(), birth)
	if err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	// Before the wallet is filed: from then on its sync loop is scanning.
	if a.present(5) {
		if err := setLookahead(w, a, 5); err != nil {
			w.Close()
			return nil, err
		}
	}
	name := walletName(path)
	if err := s.AddWallet(name, w); err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	// The first address is derived right away: after a restore a person wants to see that it is **the
	// same** wallet. An empty address list would look as if something else had been restored.
	addr, err := w.NewAddress("")
	if err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	return map[string]any{"name": name, "address": addr, "passphrase": passphrase != "",
		"birth_height": birth}, nil
}

// loadWallet opens an existing file. A wrong password is `codeWrongPassphrase`, not "a file error" —
// the GUI knows from that whether to ask again.
func (s *Server) loadWallet(a args) (any, error) {
	path, err := a.str(0, "")
	if err != nil {
		return nil, err
	}
	pass, err := a.str(1, "")
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, &rpcError{codeInvalidParam, "loadwallet requires a path"}
	}
	name := walletName(path)
	if name == "" {
		return nil, &rpcError{codeInvalidParam, "the wallet file needs a name"}
	}
	if l, _, dup := s.lookup(name); dup {
		if _, err := os.Stat(path); err != nil {
			return nil, &rpcError{codeWalletError, err.Error()}
		}
		if !sameFile(path, l.w.Path()) {
			return nil, nameTaken(name)
		}
		// Open already, but the caller still has to know its password, as for a file opened now.
		right, err := l.st.tryPassword(func() bool { return l.w.CheckPassword(pass) })
		if err != nil {
			return nil, err
		}
		if !right {
			return nil, &rpcError{codeWrongPassphrase, wallet.ErrWrongPassword.Error()}
		}
		return map[string]any{"name": name, "already_loaded": true}, nil
	}
	// The same limit on wrong attempts as for a loaded wallet, kept by the file: unloadwallet needs no
	// password, so without it unloading a wallet would turn loadwallet into a way to guess its
	// password with no wait.
	lim := s.limitFor(path, false)
	var w *wallet.Wallet
	var openErr error
	right, err := lim.try(func() passVerdict {
		w, openErr = wallet.Open(path, pass, s.params())
		switch {
		case openErr == nil:
			return passRight
		case errors.Is(openErr, wallet.ErrWrongPassword):
			return passWrong
		}
		return passUnjudged
	})
	if err != nil {
		return nil, err
	}
	if !right {
		if errors.Is(openErr, wallet.ErrWrongPassword) {
			s.keepLimit(path, lim)
			return nil, &rpcError{codeWrongPassphrase, openErr.Error()}
		}
		return nil, &rpcError{codeWalletError, openErr.Error()}
	}
	if err := s.AddWallet(name, w); err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	return map[string]any{"name": name}, nil
}

// unloadWallet closes a wallet. The file stays, it just stops being served.
func (s *Server) unloadWallet(a args) (any, error) {
	name, err := a.str(0, "")
	if err != nil {
		return nil, err
	}
	l, name, ok := s.lookup(name)
	if !ok {
		return nil, &rpcError{codeWalletNotFound, "Requested wallet does not exist or is not loaded"}
	}
	// Closing (saving) has to happen before the wallet disappears from the list — otherwise a request for
	// a wallet that is being saved could arrive in the meantime.
	s.mu.Lock()
	delete(s.wallets, name)
	for i, n := range s.order {
		if n == name {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	if err := l.w.Close(); err != nil {
		return nil, &rpcError{codeWalletError, err.Error()}
	}
	return map[string]any{"name": name}, nil
}

// getSeed hands out the 24 words for a backup or a paper wallet. **It requires the password** even when
// the wallet is unlocked: the words are the whole wallet forever, not just the right to spend once.
func (s *Server) getSeed(a args) (any, error) {
	name, err := a.str(0, "")
	if err != nil {
		return nil, err
	}
	pass, err := a.str(1, "")
	if err != nil {
		return nil, err
	}
	l, _, ok := s.lookup(name)
	if !ok {
		return nil, &rpcError{codeWalletNotFound, "Requested wallet does not exist or is not loaded"}
	}
	if pass == "" {
		return nil, &rpcError{codeInvalidParam, "getseed requires the wallet's password"}
	}
	// The same limit on wrong attempts as walletpassphrase: it is the same password.
	right, err := l.st.tryPassword(func() bool { return l.w.CheckPassword(pass) })
	if err != nil {
		return nil, err
	}
	if !right {
		return nil, &rpcError{codeWrongPassphrase, "Error: The wallet passphrase entered was incorrect."}
	}
	addrs := l.w.Addresses()
	first := ""
	if len(addrs) > 0 {
		first = addrs[0].Address
	}
	// "passphrase": true means the words alone are not the backup; the passphrase itself is never
	// handed out.
	return map[string]any{"mnemonic": l.w.Mnemonic(), "passphrase": l.w.HasPassphrase(),
		"address": first, "network": l.w.Params().Name}, nil
}

// params is the network the server runs on. It is taken from the first loaded wallet — a new wallet has
// to be created on the same network as the ones already running. When there is none yet (the GUI before
// the first one is created), `Params` from the startup decides.
//
// A default of mainnet would be dangerous here: a wallet created "by mistake on mainnet" looks the same,
// only nobody will pay its addresses on testnet.
func (s *Server) params() chain.NetParams {
	// Deliberately the **first** loaded one, not "the only one": with several wallets they are all from the
	// same network (AddWallet guards that), so the first one is enough. `lookup("")` would be wrong here —
	// it returns nothing when there are several wallets, and the network would fall back to the default.
	s.mu.RLock()
	if len(s.order) > 0 {
		p := s.wallets[s.order[0]].w.Params()
		s.mu.RUnlock()
		return p
	}
	s.mu.RUnlock()
	if s.Params.Magic == ([4]byte{}) {
		return chain.MainNet
	}
	return s.Params
}

// birthHeight is the height it makes sense to scan a new wallet from: it does not care about history.
// When the node is unreachable it returns 0 — better to scan needlessly than to miss a payment.
func (s *Server) birthHeight() uint64 {
	if s.node == nil {
		return 0
	}
	h, _, err := s.node.Tip()
	if err != nil {
		return 0
	}
	return wallet.NewBirth(h)
}
