#!/usr/bin/env bash
# Sourced once by each check. Use the unpacked executable from
# https://github.com/vjeux/stlaplus/releases/tag/v1.37.0. No downloads.
# Set STLA to its absolute path, put stla on PATH, or unpack in .tools/.
# Check the extracted executable for this host, including in mounted checkouts.
platform="$(uname -s)-$(uname -m)"
case "$platform" in
  Linux-x86_64) expected=fb05e800500e573c900d0da70699359905e5a16b9238f57b459573c026b113be ;;
  Linux-aarch64|Linux-arm64) expected=a9bda9fe79588c0f5ad5a887a8ab11faa65abd93d013b5939ea8ce631056ca1c ;;
  Darwin-x86_64) expected=6ddf7f596ae5a90419c76e18e07a222a55bcae0a82975982c15e00eb279f8efe ;;
  Darwin-arm64) expected=b48bc8d528202f08e8cc34bdb4789615ab1ff1cc7332ce7ab692584f65bb1702 ;;
  MINGW*-x86_64|MSYS*-x86_64|CYGWIN*-x86_64) expected=3d725ad4e7f94450a2ea9040fda8e904764d61ce904249a0679d880aab0794b5 ;;
  *) echo "No pinned sTLA+ 1.37.0 for $platform" >&2; exit 1 ;;
esac

if [[ -n "${STLA:-}" ]]; then
  candidates=("$STLA")
else
  candidates=("$(dirname "${BASH_SOURCE[0]}")/../../../.tools/stla/stla" "$(type -P stla || true)")
fi

stla=
for candidate in "${candidates[@]}"; do
  [[ -f "$candidate" && -x "$candidate" && -r "$candidate" ]] || continue
  candidate=$(realpath "$candidate") || continue
  if command -v sha256sum >/dev/null; then
    digest=$(sha256sum < "$candidate")
  else
    digest=$(shasum -a 256 < "$candidate")
  fi
  digest=${digest%% *}
  if [[ "$digest" != "$expected" ]]; then
    echo "Skipping $candidate (sha256 $digest, expected native sTLA+ 1.37.0 for $platform)" >&2
    continue
  fi
  if ! "$candidate" --version >/dev/null 2>&1; then
    echo "Cannot run $candidate on $platform" >&2
    continue
  fi
  stla="$candidate"
  break
done
if [[ -z "$stla" ]]; then
  echo 'Set STLA to the sTLA+ 1.37.0 executable or put stla on PATH.' >&2
  exit 1
fi
echo "sTLA+ 1.37.0: $stla (SHA-256 $digest)"
