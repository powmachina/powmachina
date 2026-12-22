#!/usr/bin/env bash
# Signs a release that CI built, and attaches the signature to it.
#
#   scripts/sign-release.sh v0.1.0
#
# Why it is a separate step and not part of the workflow: the minisign key stays on the machine that
# signs. A key in a CI secret is a key that anyone with push access can use, and the whole point of
# signing a release is that **one** person with **one** key said "these bytes are mine". CI can be
# compromised; a laptop that never had the key uploaded anywhere cannot be compromised remotely.
#
# What it does: downloads the release, checks its files against its SHA256SUMS, **builds the Go
# binaries again on this machine** from the tag and compares them byte for byte, signs the list,
# uploads the signature. The list and the files both come from CI, so that they agree with each other
# says nothing about CI; that they agree with a build made here does. What cannot be built here (the
# GPU plugins, the wallet installers) is listed before signing — for those the signature only says
# that this is what CI made.
#
# The source is the local clone this script is in, or SOURCE=<another clone>. It has to have the tag,
# at the same commit the release was built from; nothing is taken from GitHub for the build.
#
# It does **not** publish the release — look at it first, then `gh release edit <tag> --draft=false`.
set -euo pipefail
VERSION=${1:?usage: sign-release.sh <tag, e.g. v0.1.0>}
REPO=${REPO:-powmachina/powmachina}
SIGN_KEY=$(realpath -m "${SIGN_KEY:-$HOME/.powmachina/release.key}")
HERE=$(cd "$(dirname "$0")" && pwd)
SOURCE=$(realpath "${SOURCE:-$HERE/..}")

command -v gh >/dev/null || { echo "gh is not installed — see the comment in this script" >&2; exit 1; }
[ -f "$SIGN_KEY" ] || { echo "the signing key $SIGN_KEY does not exist" >&2; exit 1; }

COMMIT=$(git -C "$SOURCE" rev-parse -q --verify "refs/tags/$VERSION^{commit}") || {
	echo "$SOURCE has no tag $VERSION — run this from the clone the tag was made in, or set SOURCE" >&2
	exit 1
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/release"
cd "$work/release"

echo "== downloading $VERSION from $REPO"
gh release download "$VERSION" --repo "$REPO" --pattern '*'

[ -f SHA256SUMS ] || { echo "the release has no SHA256SUMS" >&2; exit 1; }

# The list is signed, so what it describes has to be what is actually there. A file added to the
# release after CI built it would otherwise be covered by a signature that never saw it.
echo "== checking the files against the list"
# The list is relative to the release's flat layout, and gh downloads it flat too.
sha256sum --ignore-missing -c SHA256SUMS
missing=0
while read -r _ name; do
	[ -f "$name" ] || { echo "the list mentions $name, which is not on the release"; missing=1; }
done < SHA256SUMS
extra=$(comm -13 <(awk '{print $2}' SHA256SUMS | sort) <(ls -1 | grep -vxE 'SHA256SUMS(\.minisig)?' | sort) || true)
if [ -n "$extra" ]; then
	echo "these files are on the release but not in the list:" >&2
	echo "$extra" >&2
	missing=1
fi
[ "$missing" -eq 0 ] || { echo "the list and the release do not match — not signing" >&2; exit 1; }

echo "== building $VERSION again from $COMMIT"
built=$(sed -n 's/^commit: //p' VERSION)
[ "$built" = "$COMMIT" ] || {
	echo "the release was built from $built, the tag in $SOURCE is $COMMIT — not signing" >&2
	exit 1
}
# A clean clone at the tag, and the release script that is in it — what CI ran. The Linux plugins go
# where CI puts them, so that the miner archive is packed again too. The Windows one needs `zip`,
# which may not be here; its contents are compared below instead.
git clone -q --no-checkout "$SOURCE" "$work/src"
git -C "$work/src" -c advice.detachedHead=false checkout -q "$COMMIT"
mkdir -p "$work/src/machinahash-cuda/bin"
for f in libpowm-cuda.so libpowm-hip.so; do
	[ ! -f "$f" ] || cp "$f" "$work/src/machinahash-cuda/bin/"
done
"$work/src/scripts/release.sh" "$VERSION" --no-sign >"$work/build.log" 2>&1 || {
	tail -30 "$work/build.log" >&2
	echo "the build failed — not signing" >&2
	exit 1
}
dist=$work/src/dist/$VERSION

# contents <archive>: a hash and a name for every file inside. Archives are compared by what is in
# them, because the compressed bytes depend on the gzip of the machine. Nothing is unpacked, and
# anything that is not a plain file or a directory is an error.
contents() {
	python3 -I - "$1" <<'PY'
import hashlib, sys, tarfile, zipfile
def out(name, f):
    h = hashlib.sha256()
    while b := f.read(1 << 20): h.update(b)
    rows.append((name, h.hexdigest()))
rows = []
if sys.argv[1].endswith(".zip"):
    with zipfile.ZipFile(sys.argv[1]) as z:
        for i in z.infolist():
            if not i.is_dir(): out(i.filename, z.open(i))
else:
    with tarfile.open(sys.argv[1]) as t:
        for m in t:
            if m.isreg(): out(m.name, t.extractfile(m))
            elif not m.isdir(): sys.exit("%s: %s is not a plain file" % (sys.argv[1], m.name))
for name, h in sorted(rows): print(h, ascii(name))
PY
}

bad=0
same() { printf '  %-46s %s\n' "$1" "$2"; done_[$1]=1; }
differs() { printf '  %-46s DIFFERS ✘\n' "$1" >&2; done_[$1]=1; bad=1; }
declare -A done_=()

# Every file of our build has to be on the release and be the same. The plugins in it are the
# release's own, so they prove nothing and are left for the list below.
while read -r f; do
	name=$(basename "$f")
	case $name in
		SHA256SUMS | libpowm-*.so) ;;
		*.tar.gz)
			a=$(contents "$name")
			b=$(contents "$f")
			if [ "$a" = "$b" ]; then same "$name" "same contents ✔"; else differs "$name"; fi
			;;
		*) if cmp -s "$name" "$f"; then same "$name" "same bytes ✔"; else differs "$name"; fi ;;
	esac
done < <(find "$dist" -type f | sort)
# The build is supposed to give these; a release script that made fewer would check fewer.
for name in powmachinad powmachina-{miner,wallet-cli,wallet-rpc}; do
	[ -n "${done_[$name]:-}" ] && [ -n "${done_[$name.exe]:-}" ] || {
		echo "$name was not built again for both systems" >&2
		bad=1
	}
done

# The Windows miner archive: our miner, the README of the source and the plugins as they are on the
# release beside it.
name=powmachina-miner-windows-x64-$VERSION.zip
if [ -f "$name" ]; then
	pack=$work/zip
	mkdir "$pack"
	cp "$dist/windows-amd64/powmachina-miner.exe" "$pack/"
	cp "$work/src/scripts/miner-windows-README.txt" "$pack/README.txt"
	for f in powm-cuda.dll powm-hip.dll; do [ ! -f "$f" ] || cp "$f" "$pack/"; done
	tar -C "$pack" -cf "$work/zip.tar" --transform 's,^\./,,' .
	a=$(contents "$name")
	b=$(contents "$work/zip.tar")
	if [ "$a" = "$b" ]; then same "$name" "same contents ✔"; else differs "$name"; fi
fi

# The HiveOS package the same way: packed again from our miner, the plugins of the release and the
# HIP runtime, which hiveos/runtime.sh fetches by hash.
name=powmachina-${VERSION#v}.tar.gz
if [ -f "$name" ]; then
	mkdir "$work/hive"
	cp "$dist/linux-amd64/powmachina-miner" libpowm-cuda.so libpowm-cuda-pascal.so libpowm-hip.so "$work/hive/"
	"$work/src/hiveos/runtime.sh" "$work/runtime"
	"$work/src/hiveos/build.sh" "${VERSION#v}" "$work/hive" "$work/runtime" "$work/hiveout" >/dev/null
	a=$(contents "$name")
	b=$(contents "$work/hiveout/$name")
	if [ "$a" = "$b" ]; then same "$name" "same contents ✔"; else differs "$name"; fi
fi
[ "$bad" -eq 0 ] || { echo "the release is not what its source gives — not signing" >&2; exit 1; }

echo
echo "NOT built again here, signed as CI made them:"
while read -r _ name; do
	[ -n "${done_[$name]:-}" ] || echo "  $name"
done < SHA256SUMS
echo "(the archives above were compared with these plugins inside)"
echo

echo "== signing"
"$HERE/minisign.sh" sign "$SIGN_KEY" SHA256SUMS "PowMachina $VERSION"

echo "== uploading the signature"
gh release upload "$VERSION" SHA256SUMS.minisig --repo "$REPO" --clobber

echo
# The workflow leaves a TODO line where the changes go; a release published with it says nothing
# about itself. Refuse to say "publish" while it is there.
if gh release view "$VERSION" --repo "$REPO" --json body --jq .body | grep -q 'TODO before publishing'; then
	echo "signed, but the notes still have the TODO line — write what changed first:"
	echo "  gh release edit $VERSION --repo $REPO --notes-file <notes.md>"
	echo "then publish it:"
else
	echo "signed. Look at the release, then publish it:"
fi
echo "  gh release edit $VERSION --repo $REPO --draft=false"
