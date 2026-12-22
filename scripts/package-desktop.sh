#!/bin/sh
# Build only, from the repo root. Go and the module cache must already be present.
# Writes dist/{macos,linux}; no installation, signing identity or launch service.
set -eu
export CGO_ENABLED=0 GOPROXY=off
export GOARCH="${GOARCH:-$(go env GOARCH)}"

build() {
    mkdir -p "$1"
    go build -p 2 -trimpath -buildvcs=false -o "$1/munsu" .
    go build -p 2 -trimpath -buildvcs=false -o "$1/munsu-desktop" ./cmd/munsu-desktop
}

export GOOS=darwin
build dist/macos
cat > dist/macos/munsu.command <<'EOF'
#!/bin/sh
set -eu
exec "$(dirname "$0")/munsu-desktop"
EOF
chmod +x dist/macos/munsu.command

export GOOS=linux
build dist/linux
