package stratum

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseSemver(t *testing.T) {
	cases := []struct {
		in   string
		ok   bool
		want semver
	}{
		{"v0.2.4", true, semver{0, 2, 4}},
		{"0.2.4", true, semver{0, 2, 4}},
		{"1.20.300", true, semver{1, 20, 300}},
		{"v1.2.3-rc1", true, semver{1, 2, 3}},
		{"1.2.3+build7", true, semver{1, 2, 3}},
		{"dev", false, semver{}},
		{"", false, semver{}},
		{"1.2", false, semver{}},
		{"1.2.3.4", false, semver{}},
		{"1.2.x", false, semver{}},
		{"-1.2.3", false, semver{}},
	}
	for _, c := range cases {
		got, ok := parseSemver(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("parseSemver(%q) = %+v,%v; want %+v,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestSemverLess(t *testing.T) {
	less := []struct{ a, b semver }{
		{semver{0, 2, 3}, semver{0, 2, 4}},
		{semver{0, 2, 9}, semver{0, 3, 0}},
		{semver{0, 9, 9}, semver{1, 0, 0}},
	}
	for _, c := range less {
		if !c.a.less(c.b) {
			t.Errorf("%+v should be < %+v", c.a, c.b)
		}
		if c.b.less(c.a) {
			t.Errorf("%+v should not be < %+v", c.b, c.a)
		}
	}
	eq := semver{0, 2, 4}
	if eq.less(eq) {
		t.Error("a version is not less than itself")
	}
}

func TestUpgradeNotice(t *testing.T) {
	cases := []struct {
		name       string
		nodeVer    string
		agent      string
		wantNotice bool
	}{
		{"older miner is nudged", "v0.2.4", "powmachina-miner/v0.2.1", true},
		{"same version, nothing to say", "v0.2.4", "powmachina-miner/v0.2.4", false},
		{"newer miner, node is behind — no nag", "v0.2.4", "powmachina-miner/v0.2.5", false},
		{"dev node build is off", "dev", "powmachina-miner/v0.2.1", false},
		{"empty node version is off", "", "powmachina-miner/v0.2.1", false},
		{"a miner we do not recognise is left alone", "v0.2.4", "xmrig/6.21.0", false},
		{"an unparsable miner version is left alone", "v0.2.4", "powmachina-miner/dev", false},
		{"no agent at all", "v0.2.4", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := upgradeNotice(c.nodeVer, c.agent)
			if (got != "") != c.wantNotice {
				t.Fatalf("upgradeNotice(%q,%q) = %q; wantNotice=%v", c.nodeVer, c.agent, got, c.wantNotice)
			}
			// The attacker-controlled agent string must never be echoed back.
			if got != "" && c.agent != "" && strings.Contains(got, c.agent) {
				t.Errorf("notice echoed the agent string: %q", got)
			}
		})
	}
}

// A node that knows it is on a chain the network has left tells every miner at login, ahead of the
// miner update notice — the miner's blocks there do not count.
func TestLoginCarriesNodeNotice(t *testing.T) {
	f := newFakeNode(t)
	notice := "this node is on an old regtest chain"
	_, addr := startServer(t, f, ServerOptions{MinerVersion: "v0.2.9", NodeNotice: func() string { return notice }})
	r := dialRaw(t, addr)
	r.send(1, "login", LoginParams{Login: testAddr(9) + ".rig1", Agent: "powmachina-miner/v0.2.1", Lanes: []string{"C"}})
	m := r.resp(t)
	var res LoginResult
	if err := json.Unmarshal(m["result"], &res); err != nil {
		t.Fatalf("login: %s / %s", m["result"], m["error"])
	}
	if res.Notice != notice {
		t.Fatalf("the login notice is %q, expected the node's %q", res.Notice, notice)
	}

	// Without anything to say about the node, the miner update notice is back.
	_, addr = startServer(t, f, ServerOptions{MinerVersion: "v0.2.9", NodeNotice: func() string { return "" }})
	r = dialRaw(t, addr)
	r.send(1, "login", LoginParams{Login: testAddr(9) + ".rig1", Agent: "powmachina-miner/v0.2.1", Lanes: []string{"C"}})
	m = r.resp(t)
	json.Unmarshal(m["result"], &res)
	if !strings.Contains(res.Notice, "newer PowMachina miner") {
		t.Fatalf("the login notice is %q, expected the miner update notice", res.Notice)
	}
}

func TestNewerRelease(t *testing.T) {
	cases := []struct {
		have, other     string
		newer, knownOut bool
	}{
		{"v0.2.14", "v0.2.15", true, true},
		{"v0.2.15", "v0.2.14", false, true},
		{"v0.2.14", "v0.2.14", false, true},
		{"v0.2.9", "v0.2.10", true, true},
		{"dev", "v0.2.15", false, false},
		{"v0.2.14", "", false, false},
		{"v0.2.14", "nonsense", false, false},
	}
	for _, c := range cases {
		newer, ok := NewerRelease(c.have, c.other)
		if newer != c.newer || ok != c.knownOut {
			t.Errorf("NewerRelease(%q, %q) = %v, %v; expected %v, %v", c.have, c.other, newer, ok, c.newer, c.knownOut)
		}
	}
}

// A peer's release string goes into getinfo, a /metrics label and an update notice, so only a clean
// release is taken, and it comes out rebuilt from its numbers.
func TestCanonicalRelease(t *testing.T) {
	cases := []struct {
		in, want string
		ok       bool
	}{
		{"v1.0.2", "v1.0.2", true},
		{"1.0.2", "v1.0.2", true},
		{"v01.000.2", "v1.0.2", true},
		{"v1.0.3-rc1", "", false},
		{"v1.0.3+build7", "", false},
		{"dev", "", false},
		{"", "", false},
		{"v1.0", "", false},
		{"v1.0.2.1", "", false},
		{`v1.0.2"}`, "", false},
		{"v1.0.2 ", "", false},
		{"v1.0.99999999999999999999999", "", false},
	}
	for _, c := range cases {
		got, ok := CanonicalRelease(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("CanonicalRelease(%q) = %q, %v; want %q, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}
