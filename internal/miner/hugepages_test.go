package miner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tip adds to what is reserved, so it never shrinks the large pages another program holds.
func TestHugepagesTipAddsToCurrent(t *testing.T) {
	old, oldOS := nrHugepagesPath, tipGOOS
	t.Cleanup(func() { nrHugepagesPath, tipGOOS = old, oldOS })
	tipGOOS = "linux"
	dir := t.TempDir()

	nrHugepagesPath = filepath.Join(dir, "missing")
	if got, want := hugepagesTip(1792), "sudo sysctl -w vm.nr_hugepages=1792"; got != want {
		t.Errorf("no file: %q, want %q", got, want)
	}

	nrHugepagesPath = filepath.Join(dir, "nr")
	for _, c := range []struct{ cur, want string }{
		{"0\n", "sudo sysctl -w vm.nr_hugepages=1792"},
		{"512\n", "sudo sysctl -w vm.nr_hugepages=2304 (512 reserved now + 1792 for RandomX)"},
	} {
		if err := os.WriteFile(nrHugepagesPath, []byte(c.cur), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := hugepagesTip(1792); got != c.want {
			t.Errorf("reserved %q: %q, want %q", c.cur, got, c.want)
		}
	}
}

// A sysctl means nothing outside Linux: Windows gets the user right RandomX needs, others nothing.
func TestHugepagesTipPerSystem(t *testing.T) {
	old, oldOS := nrHugepagesPath, tipGOOS
	t.Cleanup(func() { nrHugepagesPath, tipGOOS = old, oldOS })
	nrHugepagesPath = filepath.Join(t.TempDir(), "missing")

	tipGOOS = "windows"
	if got := hugepagesTip(1792); got != windowsLargePagesTip || strings.Contains(got, "sysctl") {
		t.Errorf("windows: %q", got)
	}
	for _, goos := range []string{"darwin", "freebsd"} {
		tipGOOS = goos
		if got := hugepagesTip(1792); got != "" {
			t.Errorf("%s: %q, want no tip", goos, got)
		}
	}
}
