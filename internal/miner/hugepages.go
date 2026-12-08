package miner

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// nrHugepagesPath is where Linux keeps the number of reserved large pages (a variable for tests).
var nrHugepagesPath = "/proc/sys/vm/nr_hugepages"

// tipGOOS is the system the tip is written for (a variable for tests).
var tipGOOS = runtime.GOOS

// windowsLargePagesTip: RandomX turns SeLockMemoryPrivilege on by itself, so the account only needs
// the right, and the right only reaches the token at the next sign-in.
const windowsLargePagesTip = `give your account "Lock pages in memory" (secpol.msc → Local Policies → User Rights Assignment), then sign out and back in`

// hugepagesTip is what the miner suggests when RandomX ran without large pages, or "" when it has
// nothing to suggest on this system. On Linux it adds what RandomX needs to what is reserved now
// instead of setting an absolute number: other programs may already use large pages (on WSL2 every
// distribution shares one kernel), and an absolute value smaller than theirs would take pages away
// from them.
func hugepagesTip(need int) string {
	switch tipGOOS {
	case "linux":
	case "windows":
		return windowsLargePagesTip
	default:
		return ""
	}
	cur, err := currentHugepages()
	if err != nil || cur == 0 {
		return fmt.Sprintf("sudo sysctl -w vm.nr_hugepages=%d", need)
	}
	return fmt.Sprintf("sudo sysctl -w vm.nr_hugepages=%d (%d reserved now + %d for RandomX)", cur+need, cur, need)
}

func currentHugepages() (int, error) {
	b, err := os.ReadFile(nrHugepagesPath)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(b)))
}
