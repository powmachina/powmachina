#!/usr/bin/env bash
# The Go build of a release, from inside the pinned builder. scripts/release.sh runs it in the
# container and the release:repro job runs it directly, so both use the same command: the flags are
# here and nowhere else.
#
#   scripts/release-build.sh linux|windows <version> <out>
#
# `windows` needs mingw (the image scripts/release.sh makes) and writes the resource files into the
# source tree, so it runs in a copy of it.
set -euo pipefail
TARGET=${1:?linux or windows} VERSION=${2:?version} OUT=${3:?output directory}
cd "$(dirname "$0")/.."

# -X main.version stamps the version into the miner, which prints it and sends it to a pool as its
# user agent, and into the node, whose stratum server uses it to tell a miner on an older version
# that an update is available. Without it both say "dev": the person reporting a problem cannot tell
# us what they are running, a pool's worker list shows "dev" for everybody, and the update-notice is
# off. The flag is harmless for the binaries that have no such variable — the linker ignores it.
BINARIES=(powmachinad powmachina-wallet-cli powmachina-wallet-rpc powmachina-miner)
LD="-s -w -buildid= -X main.version=$VERSION"

export CGO_ENABLED=1 GOARCH=amd64 GOFLAGS=-mod=readonly
case $TARGET in
	linux)
		export GOOS=linux
		;;
	windows)
		export GOOS=windows CC=x86_64-w64-mingw32-gcc CXX=x86_64-w64-mingw32-g++
		# -extldflags=-static is mandatory here, not cosmetic: without it the .exe depends on
		# libgcc_s_seh-1.dll and libstdc++-6.dll, which Windows does not have — the binary does
		# not even start and it looks like a corrupted file.
		LD="$LD -extldflags=-static"
		scripts/winres.sh "$VERSION" "${BINARIES[@]}"
		;;
	*) echo "no such target: $TARGET" >&2; exit 1 ;;
esac
mkdir -p "$OUT"
go build -trimpath -buildvcs=false -ldflags="$LD" -o "$OUT/" "${BINARIES[@]/#/./cmd/}"
