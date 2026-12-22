#!/usr/bin/env bash
# Runs minisign for the release scripts: the one installed on the machine, otherwise the official
# image **by digest**, without a network. The secret key goes through here, so a tag that moves, or
# a container that can talk to somebody, is not good enough.
#
#   scripts/minisign.sh sign <key> <file> <trusted comment>    # writes <file>.minisig
#   scripts/minisign.sh verify <file> <public key>
#
# The key's password comes on stdin from the environment (POWMACHINA_SIGN_PASSWORD), not as an
# argument: arguments are visible to anyone who looks at the process list.
set -euo pipefail
# minisign 2.0.1. The same digest is in verify-release.sh, which has to work on its own.
IMAGE=jedisct1/minisign@sha256:7e50f6eed1996662c553b68f550aa4a45ecc519f40fabd8ff2d5eab4b871b3d3
# As our own user: the key is readable only by us (0600).
RUN=(docker run --rm -i --network=none --read-only --cap-drop=ALL --security-opt=no-new-privileges
	-u "$(id -u):$(id -g)")

case ${1:-} in
	sign)
		KEY=$(realpath -e "${2:?key}")
		FILE=$(realpath -e "${3:?file}")
		COMMENT=${4:?trusted comment}
		rm -f "$FILE.minisig"
		if command -v minisign >/dev/null; then
			printf '%s\n' "${POWMACHINA_SIGN_PASSWORD:-}" | minisign -S -s "$KEY" -m "$FILE" -t "$COMMENT"
		else
			# Only the key file, not its directory, and read-only.
			printf '%s\n' "${POWMACHINA_SIGN_PASSWORD:-}" | "${RUN[@]}" \
				-v "$KEY":/release.key:ro -v "$(dirname "$FILE")":/d "$IMAGE" \
				-S -s /release.key -m "/d/$(basename "$FILE")" -t "$COMMENT"
		fi
		# minisign 2 writes <file>.minisig2 when the key is of its new kind, and no older minisign can
		# verify that. The release key is an Ed25519 one; another key here is a mistake.
		[ -f "$FILE.minisig" ] || { echo "no $FILE.minisig — is $KEY an Ed25519 key?" >&2; exit 1; }
		;;
	verify)
		FILE=$(realpath -e "${2:?file}")
		PUB=${3:?public key}
		if command -v minisign >/dev/null; then
			minisign -Vm "$FILE" -P "$PUB"
		else
			"${RUN[@]}" -v "$(dirname "$FILE")":/d:ro "$IMAGE" -Vm "/d/$(basename "$FILE")" -P "$PUB" </dev/null
		fi
		;;
	*) echo "usage: minisign.sh sign <key> <file> <comment> | verify <file> <public key>" >&2; exit 1 ;;
esac
