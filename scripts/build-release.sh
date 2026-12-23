#!/usr/bin/env bash
# Build linux/windows release archives and checksums.txt.
set -euo pipefail
cd "$(dirname "$0")/.."

version="${1:-}"
if [[ -z "$version" ]]; then
  echo "usage: $0 <version without v, e.g. 0.4.0>" >&2
  exit 1
fi

out="dist/v${version}"
rm -rf "$out"
mkdir -p "$out/linux" "$out/windows"

build() {
  local goos=$1 goarch=$2 outpath=$3
  CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" go build -trimpath -ldflags="-s -w -X main.version=${version}" -o "$outpath" ./cmd/notmuch-mcp
}

build linux amd64 "$out/linux/notmuch-mcp"
build windows amd64 "$out/windows/notmuch-mcp.exe"
cp README.md LICENSE "$out/linux/"
cp README.md LICENSE "$out/windows/"

linux_pkg="notmuch-mcp_v${version}_linux_amd64.tar.gz"
win_pkg="notmuch-mcp_v${version}_windows_amd64.zip"

tar -czf "$out/$linux_pkg" -C "$out/linux" notmuch-mcp README.md LICENSE
python3 - "$out/windows" "$out/$win_pkg" <<'PY'
import sys, zipfile
from pathlib import Path
src, dest = Path(sys.argv[1]), Path(sys.argv[2])
with zipfile.ZipFile(dest, "w", zipfile.ZIP_DEFLATED) as zf:
    for name in ("notmuch-mcp.exe", "README.md", "LICENSE"):
        zf.write(src / name, name)
PY

(
  cd "$out"
  sha256sum "$linux_pkg" "$win_pkg" > checksums.txt
)

echo "Built $out/$linux_pkg $out/$win_pkg $out/checksums.txt"
