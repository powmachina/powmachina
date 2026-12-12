// Pure presentation of local node startup, shared by the wallet and UI tests.
(function (root) {
  const stages = {
    database: "Opening database…", headers: "Loading headers…",
    stored_blocks: "Checking stored blocks…", tx_index: "Rebuilding transaction index…",
    address_index: "Rebuilding address index…", finality: "Restoring finality…",
    mempool: "Restoring pending transactions…", network: "Connecting to network…"
  };
  function format(progress) {
    if (!progress || !stages[progress.stage]) return null;
    const { done, total, elapsed_ms: elapsed } = progress;
    if (![done, total, elapsed].every(n => Number.isSafeInteger(n) && n >= 0) || done > total) return null;
    const counted = ["headers", "tx_index", "address_index"].includes(progress.stage) && total > 0;
    return {
      label: stages[progress.stage] + (counted ? ` ${done.toLocaleString("en-US")} / ${total.toLocaleString("en-US")}` : ""),
      detail: `Elapsed: ${(elapsed / 1000).toFixed(1)} s · Network synchronization follows local startup.`,
      fraction: counted ? done / total : null
    };
  }
  function tracker() {
    let stamp = null, received = 0;
    return (info, now) => {
      if (info && info.startup_error) return { error: info.startup_error };
      const progress = info && info.startup;
      if (!format(progress)) return null;
      const key = JSON.stringify(progress);
      if (key !== stamp) { stamp = key; received = now; }
      return format({ ...progress, elapsed_ms: progress.elapsed_ms + Math.max(0, Math.floor(now - received)) });
    };
  }
  if (typeof module !== "undefined" && module.exports) module.exports = { format, tracker };
  else root.NodeStartup = { format, tracker };
})(globalThis);
