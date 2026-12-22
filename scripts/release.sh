#!/usr/bin/env bash
# A PowMachina release: binaries, checksums, signature.
#
# It runs in a **pinned container** (a digest, not a tag — a tag moves), so two people on two machines
# get the same bytes. Without that nobody can verify that the binary they downloaded came from this
# source — and that is exactly the cheapest attack on a new chain: not breaking the algorithm, but
# handing out a modified binary.
#
#   scripts/release.sh v0.1.0            # build, hash, sign
#   scripts/release.sh v0.1.0 --check    # build twice and compare (no signing)
#   scripts/release.sh v0.1.0 --no-sign  # build and hash; CI uses this, the signature is added later
#
# Signing is done with minisign (ed25519, the public key is a single line). GPG would mean explaining
# keyrings and the web of trust to people who only want to run a node.
#
#   the key is generated once:  minisign -G -s ~/.powmachina/release.key
#   (minisign 2 needs -E as well: without it the key is of a kind that older versions cannot verify)
#   the private key is NOT in the repo or in CI — signing happens on the machine that has it.
set -euo pipefail

# The pinned builder. Changing it changes what comes out — hence the digest is in the repo
# and not "whatever is under :1.27 today". This one is golang:1.27.5-bookworm.
BUILDER=golang@sha256:d545147393d9f53226bb60624f0f53a6173493c9d3eb456ec800e15b9152036e
# Where mingw comes from: the Debian archive as it was at this moment, so the compiler of the Windows
# binaries does not change with the next Debian update. It is the snapshot the builder was made from
# (its /etc/apt/sources.list.d names it); move the two together.
SNAPSHOT=20261218T000000Z
# Windows: the node, the wallet and the miner. The miner mines both lanes there once `powm-cuda.dll`
# sits next to it; the DLL is not built here (nvcc drives MSVC on Windows) — it comes from the
# cuda-windows workflow artifact, after it was verified on a card (BUILDING.md).
SIGN_KEY=${SIGN_KEY:-$HOME/.powmachina/release.key}

VERSION=${1:?usage: release.sh <version> [--check]}
MODE=${2:-sign}
[[ $VERSION =~ ^[0-9A-Za-z][0-9A-Za-z._-]*$ ]] || { echo "not a version: $VERSION" >&2; exit 1; }
ROOT=$(cd "$(dirname "$0")/.." && pwd)
OUT=$ROOT/dist/$VERSION

# The source has to be clean: a release from a work-in-progress tree cannot be reproduced from git.
if [ -n "$(git -C "$ROOT" status --porcelain)" ]; then
	echo "the tree is not clean — a release has to be reproducible from a commit" >&2
	exit 1
fi
COMMIT=$(git -C "$ROOT" rev-parse HEAD)

# The builds themselves run with --network=none: the modules and mingw are fetched up front, below, and
# the image has the C++ compiler for RandomX already. The command is in scripts/release-build.sh.
# docker writes as root, hence the chown at the end.
in_builder() {
	local image=$1 dest=$2; shift 2
	docker run --rm --network=none -v "$dest":/out -v powm-release-mod:/go/pkg/mod:ro \
		-e OWNER="$(id -u):$(id -g)" "$@" "$image" \
		bash -euc 'if [ -f /in/src.tar ]; then mkdir /src; tar -xf /in/src.tar -C /src; fi
			/src/scripts/release-build.sh "$TARGET" "$VERSION" /out
			chmod 0755 /out/*; chown -R "$OWNER" /out'
}

build_into() {
	mkdir -p "$1"
	in_builder "$BUILDER" "$1" -v "$ROOT":/src:ro -e TARGET=linux -e VERSION="$VERSION"
}

# build_win_into cross-builds the Windows binaries through mingw, in the same pinned image with mingw
# added.
#
# Each binary gets a version block and a manifest (scripts/winres.sh) as rsrc_windows_amd64.syso next
# to its main package, the only place the Go linker picks them up (-overlay does not cover .syso).
# The source mount is read-only, so the build runs in a copy of the commit (git archive HEAD; the tree
# is clean, see above).
build_win_into() {
	local src
	mkdir -p "$1"
	src=$(mktemp -d)
	git -C "$ROOT" archive --format=tar -o "$src/src.tar" HEAD
	in_builder "$MINGW" "$1" -v "$src":/in:ro -e TARGET=windows -e VERSION="$VERSION"
	rm -rf "$src"
}

# The modules up front, so that the builds can run without the network. The volume outlives a build,
# so what is in it is checked against go.sum every time.
docker run --rm -v "$ROOT":/src:ro -v powm-release-mod:/go/pkg/mod -w /src \
	"$BUILDER" sh -euc 'go mod download; go mod verify'

# The builder with mingw. apt checks Debian's signatures on the snapshot as on any mirror; only the
# expiry date is ignored, because a snapshot is always old. docker caches the image.
MINGW=$(docker build -q - <<EOF
FROM $BUILDER
RUN sed -i -E 's#^URIs: http://deb.debian.org/(debian|debian-security)\$#URIs: http://snapshot.debian.org/archive/\\1/$SNAPSHOT#' /etc/apt/sources.list.d/*.sources \\
 && ! grep -r '^URIs: http://deb.debian.org' /etc/apt/sources.list.d \\
 && apt-get -o Acquire::Check-Valid-Until=false -o Acquire::Retries=5 update -qq \\
 && apt-get -o Acquire::Retries=5 install -y -qq --no-install-recommends \\
    gcc-mingw-w64-x86-64 g++-mingw-w64-x86-64 binutils-mingw-w64-x86-64 >/dev/null
EOF
)

if [ "$MODE" = "--check" ]; then
	a=$(mktemp -d) b=$(mktemp -d)
	trap 'rm -rf "$a" "$b"' EXIT
	# Both systems: the Windows build goes another way (mingw, a copy of the commit, the resources),
	# and a difference there would show up only in the checksums of a published release.
	echo "== first build"; build_into "$a/linux"; build_win_into "$a/windows"
	echo "== second build"; build_into "$b/linux"; build_win_into "$b/windows"
	echo
	for f in $(cd "$a" && ls -d ./*/* | cut -c3-); do
		ha=$(sha256sum "$a/$f" | cut -d' ' -f1)
		hb=$(sha256sum "$b/$f" | cut -d' ' -f1)
		if [ "$ha" = "$hb" ]; then
			printf "  %-32s %s ✔\n" "$f" "${ha:0:16}"
		else
			printf "  %-32s DIFFERS %s vs %s ✘\n" "$f" "${ha:0:16}" "${hb:0:16}"
			exit 1
		fi
	done
	echo
	echo "the build is reproducible"
	exit 0
fi

rm -rf "$OUT"
build_into "$OUT/linux-amd64"
build_win_into "$OUT/windows-amd64"

# The CUDA plugin is not built here: it needs nvcc and a card to verify against the test vectors
# (rule 3). A release attaches it from the cuda:verify job's artifact.
if [ -f "$ROOT/machinahash-cuda/bin/libpowm-cuda.so" ]; then
	cp "$ROOT/machinahash-cuda/bin/libpowm-cuda.so" "$OUT/linux-amd64/"
else
	echo "⚠ libpowm-cuda.so is missing — the release will have no GPU plugin (download the cuda:verify artifact)" >&2
	echo "   without it lane G cannot be mined and the release is usable for lane C only" >&2
fi

# The Windows plugin the same way: from the cuda-windows workflow artifact, verified on a card first.
# With it the all-in-one miner archive is made — the one file a Windows user unpacks and runs. The AMD
# plugin (hip/build.sh, the hip-plugin job) goes in beside it when it is there; the miner tries NVIDIA
# first, then AMD.
if [ -f "$ROOT/machinahash-cuda/bin/powm-cuda.dll" ]; then
	cp "$ROOT/machinahash-cuda/bin/powm-cuda.dll" "$OUT/windows-amd64/"
	files=(README.txt powm-cuda.dll powmachina-miner.exe)
	if [ -f "$ROOT/machinahash-cuda/bin/powm-hip.dll" ]; then
		cp "$ROOT/machinahash-cuda/bin/powm-hip.dll" "$OUT/windows-amd64/"
		files=(README.txt powm-cuda.dll powm-hip.dll powmachina-miner.exe)
	else
		echo "⚠ powm-hip.dll is missing — the Windows miner archive will have no AMD plugin (run machinahash-cuda/hip/build.sh)" >&2
	fi
	pack=$(mktemp -d)
	for f in "${files[@]}"; do
		[ "$f" = README.txt ] || cp "$OUT/windows-amd64/$f" "$pack/"
	done
	cp "$ROOT/scripts/miner-windows-README.txt" "$pack/README.txt"
	# -X and a fixed mtime: the archive must not change just because it was packed at another time.
	find "$pack" -type f -exec touch -d "$(git -C "$ROOT" show -s --format=%cI HEAD)" {} +
	( cd "$pack" && zip -q -X "$OUT/windows-amd64/powmachina-miner-windows-x64-$VERSION.zip" "${files[@]}" )
	rm -rf "$pack"
else
	echo "⚠ powm-cuda.dll is missing — the Windows miner will mine lane C only (download the cuda-windows artifact)" >&2
fi

# The same all-in-one archive for Linux. The miner, its GPU plugins and a README: what somebody who
# wants to mine downloads, instead of picking the miner and the plugins out of a directory of binaries.
if [ -f "$ROOT/machinahash-cuda/bin/libpowm-hip.so" ]; then
	cp "$ROOT/machinahash-cuda/bin/libpowm-hip.so" "$OUT/linux-amd64/"
else
	echo "⚠ libpowm-hip.so is missing — the Linux miner archive will have no AMD plugin (run machinahash-cuda/hip/build.sh)" >&2
fi
if [ -f "$OUT/linux-amd64/libpowm-cuda.so" ]; then
	files=(README.txt libpowm-cuda.so powmachina-miner)
	[ -f "$OUT/linux-amd64/libpowm-hip.so" ] && files=(README.txt libpowm-cuda.so libpowm-hip.so powmachina-miner)
	pack=$(mktemp -d)
	for f in "${files[@]}"; do
		[ "$f" = README.txt ] || cp "$OUT/linux-amd64/$f" "$pack/"
	done
	cp "$ROOT/scripts/miner-linux-README.txt" "$pack/README.txt"
	chmod 0755 "$pack/powmachina-miner"
	# A fixed mtime and a sorted file list: the archive must not change just because it was packed
	# at another time or on another filesystem.
	touch -d "$(git -C "$ROOT" show -s --format=%cI HEAD)" "$pack"/*
	tar --sort=name --owner=0 --group=0 --numeric-owner --format=gnu \
		-czf "$OUT/linux-amd64/powmachina-miner-linux-x64-$VERSION.tar.gz" -C "$pack" "${files[@]}"
	rm -rf "$pack"
fi

cat > "$OUT/VERSION" <<EOF
version: $VERSION
commit: $COMMIT
builder: $BUILDER
EOF

# The hashes are computed across all platforms at once, into a single signed list — one signature per
# release, not one per directory.
( cd "$OUT" && find . -type f ! -name SHA256SUMS -printf '%P\n' | sort | xargs sha256sum > SHA256SUMS )

if [ "$MODE" = "--no-sign" ]; then
	# CI builds everything but does not sign: the key stays on the machine that signs and is not a
	# CI secret, because a key in a CI variable is a key anyone with push access can use.
	echo
	echo "built without a signature — run scripts/sign-release.sh $VERSION to add it"
	echo "done: $OUT"
	ls -1 "$OUT"
	exit 0
fi

if [ ! -f "$SIGN_KEY" ]; then
	echo "⚠ the signing key $SIGN_KEY does not exist — the release is NOT signed" >&2
	echo "   generate it: minisign -G -s $SIGN_KEY" >&2
	exit 1
fi
"$ROOT/scripts/minisign.sh" sign "$SIGN_KEY" "$OUT/SHA256SUMS" "PowMachina $VERSION ($COMMIT)"

echo
echo "done: $OUT"
ls -1 "$OUT"
echo
echo "verification by the person who downloaded it:"
echo "  minisign -Vm SHA256SUMS -P RWRA0GxkCXP1xdvCABffa3Lu8XBFplqC9P7JSefgpCk/NSkZ6q9k4i4Y && sha256sum -c SHA256SUMS"
