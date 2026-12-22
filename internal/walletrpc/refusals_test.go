package walletrpc

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/wallet"
	"powmachina/internal/wallet/wallettest"
)

func (e *env) refused(code int, text, method string, params ...any) {
	e.t.Helper()
	r := e.call(method, params...)
	if r.Error == nil {
		e.t.Fatalf("%s %v was not refused: %s", method, params, r.Result)
	}
	if r.Error.Code != code || !strings.Contains(r.Error.Message, text) {
		e.t.Fatalf("%s %v: %d %s, expected %d %q", method, params, r.Error.Code, r.Error.Message, code, text)
	}
}

// A name that is taken is refused before anything is written, and a loaded wallet is recognised by its
// file and its password, not by its name.
func TestWalletsWithTheSameName(t *testing.T) {
	e, dir := manageEnv(t)
	for _, d := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(dir, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	a, b := filepath.Join(dir, "a", "main"), filepath.Join(dir, "b", "main")
	var created struct {
		Mnemonic string `json:"mnemonic"`
	}
	if err := json.Unmarshal(e.ok("createwallet", a, "password"), &created); err != nil {
		t.Fatal(err)
	}
	e.refused(codeWalletError, "is open", "createwallet", b, "password")
	e.refused(codeWalletError, "is open", "restorewallet", b, "password", created.Mnemonic)
	if left, _ := os.ReadDir(filepath.Dir(b)); len(left) != 0 {
		t.Fatalf("a refused wallet left %v behind", left)
	}
	e.refused(codeWalletError, "", "loadwallet", b, "password") // no such file
	if err := os.WriteFile(b, []byte("another file"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.refused(codeWalletError, "is open", "loadwallet", b, "password")
	e.refused(codeWrongPassphrase, "", "loadwallet", a, "wrong")
	if got := string(e.ok("loadwallet", a, "password")); !strings.Contains(got, `"already_loaded":true`) {
		t.Fatalf("loading the open wallet again: %s", got)
	}
	e.refused(codeInvalidParam, "needs a name", "createwallet", filepath.Join(dir, ".wallet"), "password")
}

func TestSendManyRefusesWhatItWouldNotDo(t *testing.T) {
	e := setup(t)
	to := make([]string, 2)
	for i := range to {
		if err := json.Unmarshal(e.ok("getnewaddress"), &to[i]); err != nil {
			t.Fatal(err)
		}
	}
	twice := json.RawMessage(`{"` + to[0] + `":1,"` + to[1] + `":2,"` + to[0] + `":3}`)
	e.refused(codeInvalidParam, "duplicated address", "sendmany", "", twice)
	e.refused(codeInvalidParam, "duplicated address", "sendmany", "", map[string]any{to[0]: 1, strings.ToUpper(to[0]): 2})
	pay := map[string]any{to[0]: 1, to[1]: 2}
	e.refused(codeInvalidParam, "parameter 5", "sendmany", "", pay, 1, "", []string{to[0]})
	e.refused(codeInvalidParam, "parameter 7", "sendmany", "", pay, 1, "", nil, false, 6)
	for _, bad := range []string{`[]`, `{}`, `5`, `null`} {
		if r := e.call("sendmany", "", json.RawMessage(bad)); r.Error == nil {
			t.Errorf("amounts %s taken", bad)
		}
	}
	if len(e.node.Pool) != 0 {
		t.Fatal("a refused sendmany sent something")
	}
	e.ok("sendmany", "", pay, 1, "", []string{}, false, nil) // the empty values mean nothing was asked for
}

func TestLookaheadOverRPC(t *testing.T) {
	e, dir := manageEnv(t)
	w, m, err := wallet.Create(filepath.Join(dir, "x"), "password", chain.RegTest, 0)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	path := filepath.Join(dir, "r")
	e.refused(codeInvalidParam, "at most", "restorewallet", path, "password", m, 0, "", wallet.MaxLookahead+1)
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a refused restore left a file")
	}
	e.ok("restorewallet", path, "password", m, 0, "", 1500)
	e.refused(codeInvalidParam, "at most", "rescanblockchain", 0, nil, wallet.MaxLookahead+1)
	e.ok("rescanblockchain", 0, nil, 1200)
}

// slowNode answers after longer than the server's WriteTimeout.
type slowNode struct {
	*wallettest.Node
	wait time.Duration
}

func (n slowNode) Blocks(from uint64, count int) ([]*chain.Block, error) {
	time.Sleep(n.wait)
	return n.Node.Blocks(from, count)
}

// A rescan that takes longer than WriteTimeout still gets its answer to the caller.
func TestALongRescanIsAnswered(t *testing.T) {
	e := setup(t)
	s := single(e.w, slowNode{e.node, 300 * time.Millisecond})
	srv := s.HTTPServer("")
	srv.WriteTimeout = 200 * time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()
	e.srv.URL = "http://" + ln.Addr().String()
	if got := string(e.ok("rescanblockchain")); !strings.Contains(got, "stop_height") {
		t.Fatalf("rescanblockchain: %s", got)
	}
}
