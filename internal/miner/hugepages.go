package miner

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// nrHugepagesPath is where Linux keeps the number of reserved large pages (a variable for tests).
var nrHugepagesPath = "/proc/sys/vm/nr_hugepages"

// hugepagesTip is the sysctl the miner suggests when RandomX ran without large pages. It adds what
// RandomX needs to what is reserved now instead of setting an absolute number: other programs may
// already use large pages (on WSL2 every distribution shares one kernel), and an absolute value
// smaller than theirs would take pages away from them.
func hugepagesTip(need int) string {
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
