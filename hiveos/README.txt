PowMachina miner for HiveOS
===========================

The official PowMachina miner with its GPU plugins, packed as a HiveOS custom miner.
HiveOS integration by SuprTrupr.

It mines lane G on AMD (RX 5000, 6000, 7000, 9000), NVIDIA (GTX 16xx and newer) and Pascal/Volta
cards, all at once on a mixed rig, and lane C on the CPU if you turn that on. There is no miner fee.

Needs HiveOS on Ubuntu 22.04 or newer. The AMD runtime is in the package; NVIDIA cards need
driver 580 or newer.

Flight Sheet
------------

Coin POWM, your wallet (an address that starts with powm1; never a seed or a private key),
pool "Configure in miner", miner "Custom". In Setup Miner Config:

  Miner name                   powmachina
  Installation URL             the address of powmachina-<version>.tar.gz on
                               https://github.com/powmachina/powmachina/releases
  Hash algorithm               leave at ----
  Wallet and worker template   %WAL%.%WORKER_NAME%
  Pool URL                     stratum+tcp://stratum-1.powmachina.com:7699
  Pass                         x
  Extra config arguments       {"gpu":true,"cpu":false,"devices":"all"}

The first readings come after one to two minutes, once the DAG is built.

Extra config arguments (one line of JSON)
-----------------------------------------

  {"cpu":false,"gpu":true,"devices":"all"}              every GPU, no CPU
  {"cpu":false,"gpu":true,"devices":"amd:0,nvidia:1"}   the cards you name
  {"cpu":true,"threads":10,"gpu":true}                  every GPU and 10 CPU threads
  {"cpu":true,"threads":4,"gpu":false}                  the CPU only

On the rig
----------

  cd /hive/miners/custom/powmachina
  python3 hive.py devices          the cards it sees and the plugin each one gets
  ./benchmark.sh all 60            the speed, with mining stopped
  tail -n 40 /var/log/miner/powmachina/miner.log

There is one miner process per GPU plugin and one for the CPU. When one of them stops while others
run, it is started again after 5 seconds, and after twice as long each further time, up to 5
minutes; its cards show 0 until then. When none runs, HiveOS restarts the miner as a whole.

Finality keys
-------------

The rig signs for the blocks it finds with a key of its own. It is not a wallet key and cannot
spend anything. The keys are in /var/lib/powmachina, so they survive an update of the package.
Never run the same key on two rigs.

HiveOS deletes the old package directory when it installs a new version. If you have a kit that
kept its keys there (finality-*.key in /hive/miners/custom/powmachina), stop the miner and copy
them before you change the Installation URL:

  mkdir -p -m 700 /var/lib/powmachina
  cp -p /hive/miners/custom/powmachina/finality-* /var/lib/powmachina/

Without the copy the rig makes a new key. No coins are lost, only the old key's place in the
finality quorum.
