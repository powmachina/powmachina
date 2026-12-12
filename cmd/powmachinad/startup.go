package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// startupProgress is on when the wallet GUI started this node (POWM_STARTUP_PROGRESS=1): it reads
// the records below from stdout to show the restore on its boot screen. A server node does not
// print them — a line per 1,024 headers at every start is noise in its log.
var startupProgress = os.Getenv("POWM_STARTUP_PROGRESS") == "1"

// reportStartup prints one record of the local startup progress for the wallet GUI, before the RPC
// is up. It carries no credentials, and the header count is the restore from disk, not a network
// sync.
func reportStartup(stage string, done, total uint64, elapsed time.Duration) {
	if !startupProgress {
		return
	}
	b, _ := json.Marshal(map[string]any{"stage": stage, "done": done, "total": total, "elapsed_ms": elapsed.Milliseconds()})
	fmt.Printf("POWM_STARTUP %s\n", b)
}
