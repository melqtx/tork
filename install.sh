#!/bin/sh
set -eu

repo="${TORK_REPO:-melqtx/tork}"
dir="${TORK_INSTALL_DIR:-$HOME/.local/bin}"
version="${TORK_VERSION:-latest}"

case "$(uname -s) $(uname -m)" in
  "Darwin arm64") target=darwin-arm64 ;;
  "Darwin x86_64") target=darwin-amd64 ;;
  "Linux x86_64") target=linux-amd64 ;;
  "Linux aarch64" | "Linux arm64") target=linux-arm64 ;;
  *)
    echo "tork has no prebuilt binary for $(uname -s) $(uname -m)." >&2
    echo "Install with Go: go install github.com/$repo/cmd/tork@latest" >&2
    exit 1
    ;;
esac

if [ "$version" = latest ]; then
  url="https://github.com/$repo/releases/latest/download"
else
  url="https://github.com/$repo/releases/download/$version"
fi

asset="tork-$target.tar.gz"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

echo "Downloading $asset..."
for file in "$asset" "$asset.sha256"; do
  if ! curl -fsSL "$url/$file" -o "$tmp/$file"; then
    echo "Could not download $url/$file" >&2
    exit 1
  fi
done

cd "$tmp"
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum -c "$asset.sha256" >/dev/null
else
  shasum -a 256 -c "$asset.sha256" >/dev/null
fi

tar -xzf "$asset"
chmod 0755 tork
if ! ./tork --version >/dev/null 2>&1; then
  echo "Downloaded binary failed self-check (--version)." >&2
  exit 1
fi
mkdir -p "$dir"
if [ -x "$dir/tork" ]; then
  "$dir/tork" stop >/dev/null 2>&1 || true
  cp -f "$dir/tork" "$dir/tork.prev" 2>/dev/null || true
fi
mv -f tork "$dir/tork"
chmod 0755 "$dir/tork"

echo "Installed $("$dir/tork" --version) to $dir/tork"
case ":$PATH:" in
  *":$dir:"*) ;;
  *) echo "Add $dir to your PATH to run 'tork' directly." ;;
esac
