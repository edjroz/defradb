#!/usr/bin/env bash
set -euo pipefail

# Optional: allow passing in build flags from the Makefile
BUILD_FLAGS="${1:-}"

if [ "$(uname -s)" != "Darwin" ]; then
  echo "This script must be run on macOS (Darwin). Detected: $(uname -s)"
  exit 1
fi

if ! command -v clang >/dev/null 2>&1; then
  echo "clang not found. Install Xcode Command Line Tools: xcode-select --install"
  exit 1
fi

case "$(uname -m)" in
  arm64)  GOARCH=arm64 ;;
  x86_64) GOARCH=amd64 ;;
  *)
    echo "Unsupported host architecture: $(uname -m)"
    exit 1
    ;;
esac

echo "Building c-shared library for macOS ($GOARCH)..."

search="package cbindings"
replace="package main"

# Escape special characters for sed
search_escaped=$(echo "$search" | sed 's/[\/&]/\\&/g')
replace_escaped=$(echo "$replace" | sed 's/[\/&]/\\&/g')

# Always restore package names on exit. BSD sed requires `-i ''` for in-place
# without backup, so we use `-i.bak` and clean up the backup files.
trap '
  echo "Restoring package names..."
  find ./cbindings -type f -name "*.go" ! -path "*/.git/*" ! -path "*/vendor/*" \
    -exec sed -i.bak "s/$replace_escaped/$search_escaped/g" {} +
  find ./cbindings -type f -name "*.go.bak" ! -path "*/.git/*" ! -path "*/vendor/*" -delete
' EXIT

echo "Temporarily replacing '$search' with '$replace'..."
find ./cbindings -type f -name "*.go" ! -path "*/.git/*" ! -path "*/vendor/*" \
  -exec sed -i.bak "s/$search_escaped/$replace_escaped/g" {} +
find ./cbindings -type f -name "*.go.bak" ! -path "*/.git/*" ! -path "*/vendor/*" -delete

mkdir -p build

echo "Removing existing .dylib and .h files..."
rm -f build/libdefradb.dylib build/libdefradb.h

echo "Building shared object..."
CGO_ENABLED=1 GOOS=darwin GOARCH=$GOARCH go build -tags "cshared ${BUILD_TAGS:-}" $BUILD_FLAGS \
  -buildmode=c-shared \
  -ldflags='-extldflags "-Wl,-install_name,@rpath/libdefradb.dylib"' \
  -o build/libdefradb.dylib ./cbindings

# Copy extra headers if needed
cp ./cbindings/defra_structs.h ./build/

echo "Build complete: build/libdefradb.dylib"
