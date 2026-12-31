#!/usr/bin/env bash
# Sourced once by each check. Use the unpacked executable from
# https://github.com/vjeux/stlaplus/releases/tag/v1.37.0. No downloads.
# Set STLA to its absolute path, put stla on PATH, or unpack in .tools/.
if [[ -n "${STLA:-}" ]]; then
  candidates=("$STLA")
else
  candidates=("$(dirname "${BASH_SOURCE[0]}")/../../../.tools/stla/stla" "$(type -P stla || true)")
fi

stla=
for candidate in "${candidates[@]}"; do
  [[ -f "$candidate" && -x "$candidate" ]] || continue
  if command -v sha256sum >/dev/null; then
    digest=$(sha256sum < "$candidate")
  else
    digest=$(shasum -a 256 < "$candidate")
  fi
  digest=${digest%% *}
  # SHA-256 of the extracted executable, independent of the archive format.
  case "$digest" in
    fb05e800500e573c900d0da70699359905e5a16b9238f57b459573c026b113be) ;; # Linux x86_64
    a9bda9fe79588c0f5ad5a887a8ab11faa65abd93d013b5939ea8ce631056ca1c) ;; # Linux arm64
    6ddf7f596ae5a90419c76e18e07a222a55bcae0a82975982c15e00eb279f8efe) ;; # macOS x86_64
    b48bc8d528202f08e8cc34bdb4789615ab1ff1cc7332ce7ab692584f65bb1702) ;; # macOS arm64
    3d725ad4e7f94450a2ea9040fda8e904764d61ce904249a0679d880aab0794b5) ;; # Windows x86_64
    *)
      echo "Refusing unpinned sTLA+ executable: $candidate (sha256 $digest, expected release 1.37.0)" >&2
      continue
      ;;
  esac
  stla=$(realpath "$candidate")
  break
done
if [[ -z "$stla" ]]; then
  echo 'Set STLA to the sTLA+ 1.37.0 executable or put stla on PATH.' >&2
  exit 1
fi
echo "sTLA+ 1.37.0: $stla (SHA-256 $digest)"
