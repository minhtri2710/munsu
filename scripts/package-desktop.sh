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
app=dist/macos/munsu.app/Contents
build "$app/MacOS"
cat > "$app/Info.plist" <<'EOF'
<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>CFBundleName</key><string>munsu</string>
<key>CFBundleExecutable</key><string>munsu-desktop</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleIdentifier</key><string>io.github.minhtri2710.munsu</string>
</dict></plist>
EOF

export GOOS=linux
build dist/linux
cat > dist/linux/munsu.desktop <<'EOF'
[Desktop Entry]
Type=Application
Name=munsu
Comment=Run the local workbench until interrupted
Exec=/bin/sh -c "exec \"$(dirname \"$1\")/munsu-desktop\"" sh %k
Terminal=true
Categories=Development;
EOF
chmod +x dist/linux/munsu.desktop
