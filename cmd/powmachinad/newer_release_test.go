package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"powmachina/internal/chain"
	"powmachina/internal/mh"
)

// The notice needs a quorum of netgroups — two off mainnet, three on it — and peers in one netgroup
// count once however many connections they open.
func TestNewerReleaseNeedsNetgroupQuorum(t *testing.T) {
	n := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer n.Close()
	n.SetRelease("v1.0.2")

	// One /16, many connections: still one netgroup.
	for i := 1; i <= 5; i++ {
		n.notePeerRelease(fakeConn(t, n, fmt.Sprintf("198.51.100.%d", i), 1), "v1.0.3")
	}
	if _, _, ok := n.newerRelease(); ok {
		t.Fatal("one netgroup raised the notice")
	}
	// Older, equal and unknown releases do not count.
	n.notePeerRelease(fakeConn(t, n, "203.0.113.1", 1), "v1.0.1")
	n.notePeerRelease(fakeConn(t, n, "192.0.2.1", 1), "v1.0.2")
	n.notePeerRelease(fakeConn(t, n, "198.18.0.1", 1), "v1.0.3-rc1")
	if _, _, ok := n.newerRelease(); ok {
		t.Fatal("older, equal or unknown releases raised the notice")
	}
	second := fakeConn(t, n, "198.19.0.1", 1)
	n.notePeerRelease(second, "v1.0.3")
	rel, groups, ok := n.newerRelease()
	if !ok || rel != "v1.0.3" || groups != 2 {
		t.Fatalf("two netgroups on v1.0.3: %q %d %v", rel, groups, ok)
	}

	// The peers leave: the notice goes with them.
	n.removeConn(second.Addr)
	if _, _, ok := n.newerRelease(); ok {
		t.Fatal("the notice outlived the connections that raised it")
	}

	// An unstamped build cannot compare releases and never raises it.
	n.notePeerRelease(fakeConn(t, n, "198.19.0.2", 1), "v1.0.3")
	n.SetRelease("dev")
	if _, _, ok := n.newerRelease(); ok {
		t.Fatal("a dev build raised the notice")
	}
}

// On mainnet three netgroups are needed, and the release named is the highest a quorum runs at
// least — one netgroup claiming v9.9.9 cannot make every owner chase a release that does not exist.
func TestNewerReleaseOnMainnetNamesWhatTheQuorumRuns(t *testing.T) {
	params := chain.RegTest
	params.Magic = chain.MainNet.Magic
	n := NewNode(params, chain.RegtestGenesis(), mh.TestProfile)
	defer n.Close()
	n.SetRelease("v1.0.2")

	n.notePeerRelease(fakeConn(t, n, "198.51.100.1", 1), "v9.9.9")
	n.notePeerRelease(fakeConn(t, n, "203.0.113.1", 1), "v1.0.3")
	if _, _, ok := n.newerRelease(); ok {
		t.Fatal("two netgroups raised the notice on mainnet")
	}
	n.notePeerRelease(fakeConn(t, n, "192.0.2.1", 1), "v1.0.4")
	rel, groups, ok := n.newerRelease()
	if !ok || rel != "v1.0.3" || groups != 3 {
		t.Fatalf("three netgroups (v9.9.9, v1.0.4, v1.0.3): %q %d %v, want v1.0.3", rel, groups, ok)
	}
	n.notePeerRelease(fakeConn(t, n, "198.18.0.1", 1), "v1.0.4")
	if rel, _, _ := n.newerRelease(); rel != "v1.0.4" {
		t.Fatalf("three of four netgroups run v1.0.4 or more, the notice says %q", rel)
	}
}

// The notice is informational: a "notice" in getinfo.warnings (never a "warning", so the degraded
// mode does not react), the stratum login line, the metric, and the link is always the fixed one.
func TestNewerReleaseNoticeIsInformational(t *testing.T) {
	n := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer n.Close()
	n.SetRelease("v1.0.2")
	if n.minerNotice() != "" || len(n.ForkStatus().Warnings()) != 0 {
		t.Fatal("a notice without any peers")
	}
	n.notePeerRelease(fakeConn(t, n, "198.51.100.1", 1), "v1.0.3")
	n.notePeerRelease(fakeConn(t, n, "203.0.113.1", 1), "v1.0.3")

	ws := n.ForkStatus().Warnings()
	if len(ws) != 1 || ws[0].Code != newerReleaseCode || ws[0].Severity != "notice" {
		t.Fatalf("warnings: %+v", ws)
	}
	if !strings.Contains(ws[0].Message, "v1.0.3") || !strings.Contains(ws[0].Message, updatePage) {
		t.Fatalf("the notice does not say what to update to: %q", ws[0].Message)
	}
	if mn := n.minerNotice(); !strings.Contains(mn, "v1.0.3") || !strings.Contains(mn, updatePage) ||
		!strings.Contains(mn, "keep mining") {
		t.Fatalf("stratum login notice: %q", mn)
	}
	if vals := parseMetrics(t, n.metrics(time.Now())); vals["powm_newer_release_available"] != 1 {
		t.Fatalf("powm_newer_release_available = %v", vals["powm_newer_release_available"])
	}
}

// The log gets one line when the notice appears, none while it holds, one when it names another
// release and one when it clears.
func TestNewerReleaseIsLoggedAtTransitions(t *testing.T) {
	n := NewNode(chain.RegTest, chain.RegtestGenesis(), mh.TestProfile)
	defer n.Close()
	n.SetRelease("v1.0.2")
	var lines []string
	logf := func(f string, a ...any) { lines = append(lines, fmt.Sprintf(f, a...)) }

	last := n.logNewerRelease("", logf)
	a := fakeConn(t, n, "198.51.100.1", 1)
	b := fakeConn(t, n, "203.0.113.1", 1)
	n.notePeerRelease(a, "v1.0.3")
	n.notePeerRelease(b, "v1.0.3")
	last = n.logNewerRelease(last, logf)
	last = n.logNewerRelease(last, logf)
	if len(lines) != 1 || !strings.Contains(lines[0], "v1.0.3") {
		t.Fatalf("log after the notice appeared: %q", lines)
	}
	n.notePeerRelease(a, "v1.0.4")
	n.notePeerRelease(b, "v1.0.4")
	last = n.logNewerRelease(last, logf)
	if len(lines) != 2 || !strings.Contains(lines[1], "v1.0.4") {
		t.Fatalf("log after another release: %q", lines)
	}
	n.removeConn(a.Addr)
	last = n.logNewerRelease(last, logf)
	n.logNewerRelease(last, logf)
	if len(lines) != 3 || !strings.Contains(lines[2], "cleared") {
		t.Fatalf("log after the notice cleared: %q", lines)
	}
}
