#!/usr/bin/env bash
# Windows resources for the Go binaries: a version block and a manifest, compiled into
# cmd/<binary>/rsrc_windows_amd64.syso, where the Go linker picks them up for GOOS=windows.
#
#   scripts/winres.sh v1.0.0 powmachinad powmachina-miner …
#
# A bare Go .exe has no product name, no version and no description, and antivirus heuristics count
# that against a file nobody has seen before (v0.2.14's miner was quarantined by Defender as
# Bearfoos.A!ml). The manifest asks for no elevation (asInvoker) and declares Windows 10/11. Nothing
# here names a person or a company: the copyright line is the one in LICENSE.
#
# Used by scripts/release.sh (the release binaries) and by the wallet-gui workflow (the sidecars in
# the installer). WINDRES picks the resource compiler; by default it is the MinGW cross one when that
# is installed (Linux), otherwise plain `windres` (MinGW on Windows).
set -euo pipefail

VERSION=${1:?usage: winres.sh <version> <binary>...}
shift
[ $# -gt 0 ] || { echo "usage: winres.sh <version> <binary>..." >&2; exit 1; }
ROOT=$(cd "$(dirname "$0")/.." && pwd)

if [ -z "${WINDRES:-}" ]; then
	WINDRES=windres
	command -v x86_64-w64-mingw32-windres >/dev/null 2>&1 && WINDRES=x86_64-w64-mingw32-windres
fi

description() {
	case $1 in
		powmachinad)           echo "PowMachina full node" ;;
		powmachina-miner)      echo "PowMachina miner (CPU and GPU)" ;;
		powmachina-wallet-cli) echo "PowMachina wallet (command line)" ;;
		powmachina-wallet-rpc) echo "PowMachina wallet RPC server" ;;
		*)                     echo "PowMachina $1" ;;
	esac
}

# The numeric fields want four numbers. A version that is not x.y.z (a commit, "dev") gets 0.0.0;
# the text fields still carry it as it is.
IFS=. read -r a b c _ <<<"$(v=${VERSION#v}; echo "${v%%[-+]*}")"
[[ $a =~ ^[0-9]+$ && $b =~ ^[0-9]+$ && $c =~ ^[0-9]+$ ]] || { a=0 b=0 c=0; }

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

cat >"$tmp/app.manifest" <<'EOF'
<?xml version="1.0" encoding="UTF-8" standalone="yes"?>
<assembly xmlns="urn:schemas-microsoft-com:asm.v1" manifestVersion="1.0">
  <trustInfo xmlns="urn:schemas-microsoft-com:asm.v3">
    <security>
      <requestedPrivileges>
        <requestedExecutionLevel level="asInvoker" uiAccess="false"/>
      </requestedPrivileges>
    </security>
  </trustInfo>
  <compatibility xmlns="urn:schemas-microsoft-com:compatibility.v1">
    <application>
      <supportedOS Id="{8e0f7a12-bfb3-4fe8-b9a5-48fd50a15a9a}"/>
    </application>
  </compatibility>
</assembly>
EOF

for bin in "$@"; do
	[ -d "$ROOT/cmd/$bin" ] || { echo "winres: no such command: cmd/$bin" >&2; exit 1; }
	cat >"$tmp/$bin.rc" <<EOF
#include <winver.h>
1 24 "app.manifest"
1 VERSIONINFO
FILEVERSION $a,$b,$c,0
PRODUCTVERSION $a,$b,$c,0
FILEFLAGSMASK VS_FFI_FILEFLAGSMASK
FILEFLAGS 0
FILEOS VOS_NT_WINDOWS32
FILETYPE VFT_APP
FILESUBTYPE VFT2_UNKNOWN
BEGIN
  BLOCK "StringFileInfo"
  BEGIN
    BLOCK "040904b0"
    BEGIN
      VALUE "CompanyName", "PowMachina developers"
      VALUE "FileDescription", "$(description "$bin")"
      VALUE "FileVersion", "$VERSION"
      VALUE "InternalName", "$bin"
      VALUE "LegalCopyright", "Copyright (c) 2026, xbinor and the PowMachina developers"
      VALUE "OriginalFilename", "$bin.exe"
      VALUE "ProductName", "PowMachina"
      VALUE "ProductVersion", "$VERSION"
      VALUE "Comments", "https://powmachina.com"
    END
  END
  BLOCK "VarFileInfo"
  BEGIN
    VALUE "Translation", 0x409, 1200
  END
END
EOF
	# Relative names only, from inside the temp directory: the manifest is found next to the .rc, and
	# a native windres.exe under git-bash never has to make sense of a POSIX path.
	( cd "$tmp" && "$WINDRES" -O coff -i "$bin.rc" -o "$bin.syso" )
	mv "$tmp/$bin.syso" "$ROOT/cmd/$bin/rsrc_windows_amd64.syso"
	echo "winres: cmd/$bin/rsrc_windows_amd64.syso ($VERSION)"
done
