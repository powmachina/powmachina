PowMachina miner for Linux (x86-64)
===================================

Three files, kept in the same directory:

  powmachina-miner      the miner
  libpowm-cuda.so       the GPU plugin for NVIDIA
  libpowm-hip.so        the GPU plugin for AMD

The miner mines lane C on the CPU and lane G on the GPUs it finds, both at once. It looks for
NVIDIA cards first and AMD cards next, and mines on whichever it finds (on a machine with both,
pass --cuda-lib ./libpowm-hip.so to use the AMD ones). Without a card it mines on the CPU only.

NVIDIA: no CUDA install is needed, only a driver 580 or newer.
AMD: Radeon RX 5000, 6000, 7000 and 9000 series (RDNA) with ROCm 6 or 7 installed (the plugin
loads libamdhip64 from it). Older Vega/Polaris cards are not supported.

Quick start
-----------

  ./powmachina-miner
      asks what it needs (pool or solo, your address, CPU and/or GPU) and can remember the
      answers in powmachina-miner.conf next to the binary; run it with --setup to be asked
      again. The RPC token is deliberately not saved there.

  ./powmachina-miner --benchmark 60s
      measures the speed, no node and no address needed

  ./powmachina-miner --pool stratum+tcp://HOST:PORT --address powm1... --worker rig1
      mines over stratum

  ./powmachina-miner --help
      every flag

Solo mining
-----------

Solo means mining against a node of your own, and the node has to have its RPC on — it is off
unless asked for. Start the node like this (add -testnet for testnet, where the port is 17697):

  ./powmachinad -rpc 127.0.0.1:7697 -datadir DIR

The chain pays for shares, solo and through a pool alike: a full node passes your shares to the
network and they are credited to your address, with no pool operator and no pool fee. Finding a
block adds no bonus. A node running light takes no shares, and a node runs light when less than
about 6 GiB of memory is available; -dag=full keeps it full.

Once its log says "RPC listening on 127.0.0.1:7697", start the miner and choose solo. Press
Enter at the RPC token question unless the node was started with POWM_RPC_TOKEN set.

"cannot reach the node ... connection refused" means no node is listening there: it is not
running, or it runs without -rpc. The node inside the desktop wallet cannot be mined against;
run powmachinad on its own, or mine to a pool.

Useful flags: --gpu on|off|auto, --gpu-devices 0,2, --gpu-duty 20 (use the card 20 % of the
time), --cpu=false (GPU only), --threads N.

CPU and GPU together: the default --threads (one per core) leaves room for the thread that feeds
the card. If you raise it to every hardware thread, leave one or two free, or the card waits for
the CPU and loses a few per cent.

At every epoch the miner checks the card's hashes against the reference implementation, and it
checks every nonce a card finds before it sends it. A card that returns a different hash at the
epoch, or gets three found nonces wrong, is switched off with a message — usually an undervolt or
overclock the card does not hold. It is never left to mine blocks the network would reject.

Large pages
-----------

Lane C is roughly a third faster with large pages. The miner tries them and says at startup
whether it got them. When it did not, it prints the exact command: RandomX needs 1280 pages of
2 MiB plus 64 per mining thread, added to what other programs have reserved already. With 8
mining threads and nothing reserved before, for example:

  sudo sysctl -w vm.nr_hugepages=1792

Make it survive a reboot by putting the same value (`vm.nr_hugepages=...`) in a file in
/etc/sysctl.d/. Use --no-large-pages to skip the attempt.

Verifying the download
----------------------

The release is signed with minisign. Check it before running anything — the public key and the
command are at powmachina.com:

  minisign -Vm SHA256SUMS -P <the public key>
  sha256sum --ignore-missing -c SHA256SUMS
