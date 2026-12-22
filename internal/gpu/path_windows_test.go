package gpu

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A plugin is looked for next to the miner only: a DLL planted in the current directory is not loaded.
func TestThePluginIsLookedForNextToTheMinerOnly(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range LibNames {
		for _, c := range candidates(name) {
			if !filepath.IsAbs(c) || filepath.Dir(c) != filepath.Dir(exe) {
				t.Errorf("%s is looked for at %s", name, c)
			}
		}
	}
}

// A path the user gives is made absolute, and one with letters outside ASCII reaches Windows whole: the
// answer is that the file is not a DLL (193), not that there is none (126).
func TestAPluginPathWithAccents(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "ťažba ñ 矿")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := os.WriteFile("x.dll", []byte("not a library"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"x.dll", filepath.Join(dir, "x.dll")} {
		_, err := loadOne(path)
		if err == nil || !strings.Contains(err.Error(), "error 193") || !strings.Contains(err.Error(), dir) {
			t.Errorf("%s: %v", path, err)
		}
	}
}
