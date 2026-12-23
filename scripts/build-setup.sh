#!/usr/bin/env bash
# Builds Backpocket Setup for every platform into dist/setup/:
#
#   Backpocket-Setup-macOS.zip          universal .app (arm64 + amd64), zipped
#   Backpocket-Setup-Windows-x64.zip    the .exe (GUI, icon, asInvoker manifest), zipped
#   Backpocket-Setup-Linux-x64.tar.gz
#   Backpocket-Setup-Linux-arm64.tar.gz
#   SHA256SUMS
#
# The names are fixed: the site links to
# https://github.com/devXpro/backpocket/releases/latest/download/<name>.
#
# It embeds dist/payload (the core's scripts/release.sh writes it). Without a
# payload it stops; SETUP_DEV=1 builds with the test stub instead (never ship
# that: it refuses to install).
#
# Environment:
#   SETUP_VERSION   Setup's own version (default: the payload's version)
#   SIGN_IDENTITY   codesign identity, e.g. "Developer ID Application: … (TEAMID)"; unset: no signing
#   NOTARY_PROFILE  notarytool keychain profile; unset: no notarization (needs SIGN_IDENTITY)
#   SETUP_DEV=1     build with the stub payload
#
# Needs: Go (the module's toolchain), zip, tar; for macOS packaging lipo
# (Xcode command line tools). No cgo anywhere.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
OUT=dist/setup
PAYLOAD=dist/payload
EMBED=internal/setup/payload/release
APP_NAME="Backpocket Setup"
BUNDLE_ID=net.devxpro.backpocket.setup
WINRES=github.com/tc-hib/go-winres@v0.3.3

say() { printf '\n==> %s\n' "$*"; }
die() { printf 'build-setup: %s\n' "$*" >&2; exit 1; }

command -v zip >/dev/null || die "zip is missing"
command -v tar >/dev/null || die "tar is missing"
sha256() { if command -v sha256sum >/dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

# --- Payload --------------------------------------------------------------
TAGS=release
rm -rf "$EMBED"
if [ -f "$PAYLOAD/manifest.json" ]; then
	for f in backpocket-linux-arm64 start.sh manifest.json; do
		[ -f "$PAYLOAD/$f" ] || die "$PAYLOAD/$f is missing: run the core's scripts/release.sh first"
	done
	mkdir -p "$EMBED"
	cp "$PAYLOAD/backpocket-linux-arm64" "$PAYLOAD/start.sh" "$PAYLOAD/manifest.json" "$EMBED/"
	[ -f "$PAYLOAD/manifest.json.sig" ] && cp "$PAYLOAD/manifest.json.sig" "$EMBED/"
	PAYLOAD_VERSION=$(sed -n 's/^[[:space:]]*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$PAYLOAD/manifest.json" | head -n 1)
	[ -n "$PAYLOAD_VERSION" ] || die "no version in $PAYLOAD/manifest.json"
elif [ "${SETUP_DEV:-}" = 1 ]; then
	TAGS=
	PAYLOAD_VERSION=0.0.0-dev
	echo "build-setup: SETUP_DEV=1: the stub payload, for testing only"
else
	die "no $PAYLOAD/manifest.json: run the core's scripts/release.sh first (or SETUP_DEV=1 for a test build)"
fi
trap 'rm -rf "$ROOT/$EMBED" "$ROOT"/cmd/backpocket-setup/rsrc_windows_*.syso' EXIT

VERSION=${SETUP_VERSION:-$PAYLOAD_VERSION}
# Windows wants four numbers: 1.2.3 → 1.2.3.0 (pre-release suffixes dropped).
WINVER=$(printf '%s' "$VERSION" | sed 's/[-+].*//' | awk -F. '{printf "%d.%d.%d.0", $1, $2, $3}')
LDFLAGS="-s -w -buildid= -X main.version=$VERSION"
gobuild() { # GOOS GOARCH OUT [extra ldflags]
	CGO_ENABLED=0 GOOS=$1 GOARCH=$2 go build -trimpath -tags "$TAGS" -ldflags "$LDFLAGS ${4:-}" -o "$3" ./cmd/backpocket-setup
}

rm -rf "$OUT"
mkdir -p "$OUT"
printf '*\n' >"$OUT/.gitignore"
WORK=$(mktemp -d)
trap 'rm -rf "$ROOT/$EMBED" "$ROOT"/cmd/backpocket-setup/rsrc_windows_*.syso "$WORK"' EXIT

say "Setup $VERSION carrying Backpocket $PAYLOAD_VERSION"
go vet -tags "$TAGS" ./internal/setup/... ./cmd/backpocket-setup

# --- macOS: universal .app --------------------------------------------------
say "macOS"
gobuild darwin arm64 "$WORK/setup-arm64"
gobuild darwin amd64 "$WORK/setup-amd64"
APP="$WORK/$APP_NAME.app"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
command -v lipo >/dev/null || die "lipo is missing (Xcode command line tools): the macOS app needs it"
lipo -create -output "$APP/Contents/MacOS/backpocket-setup" "$WORK/setup-arm64" "$WORK/setup-amd64"
go run ./internal/setup/cmd/mkicns -o "$APP/Contents/Resources/AppIcon.icns" -dir cmd/backpocket-setup/icon -prefix mac-
cat >"$APP/Contents/Info.plist" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key><string>en</string>
	<key>CFBundleDisplayName</key><string>$APP_NAME</string>
	<key>CFBundleName</key><string>$APP_NAME</string>
	<key>CFBundleExecutable</key><string>backpocket-setup</string>
	<key>CFBundleIconFile</key><string>AppIcon</string>
	<key>CFBundleIdentifier</key><string>$BUNDLE_ID</string>
	<key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleShortVersionString</key><string>$VERSION</string>
	<key>CFBundleVersion</key><string>$VERSION</string>
	<key>LSMinimumSystemVersion</key><string>12.0</string>
	<key>LSUIElement</key><true/>
	<key>NSHumanReadableCopyright</key><string>MIT licence. Not affiliated with ZTE.</string>
</dict>
</plist>
EOF
if [ -n "${SIGN_IDENTITY:-}" ]; then
	say "codesign"
	codesign --force --options runtime --timestamp --sign "$SIGN_IDENTITY" "$APP"
	codesign --verify --strict --verbose=2 "$APP"
	if [ -n "${NOTARY_PROFILE:-}" ]; then
		say "notarize"
		ditto -c -k --keepParent "$APP" "$WORK/notarize.zip"
		xcrun notarytool submit "$WORK/notarize.zip" --keychain-profile "$NOTARY_PROFILE" --wait
		xcrun stapler staple "$APP"
		xcrun stapler validate "$APP"
	fi
else
	echo "build-setup: SIGN_IDENTITY unset: the app is not signed"
fi
if command -v ditto >/dev/null; then
	ditto -c -k --keepParent "$APP" "$OUT/Backpocket-Setup-macOS.zip"
else
	(cd "$WORK" && zip -qry "$ROOT/$OUT/Backpocket-Setup-macOS.zip" "$APP_NAME.app")
fi

# --- Windows: GUI exe with icon and manifest, zipped ------------------------
say "Windows"
go run "$WINRES" simply --arch amd64 --out cmd/backpocket-setup/rsrc --manifest gui \
	--icon cmd/backpocket-setup/icon/icon-256.png --product-name "$APP_NAME" --file-description "$APP_NAME" \
	--original-filename "Backpocket Setup.exe" --copyright "MIT licence. Not affiliated with ZTE." \
	--product-version "$WINVER" --file-version "$WINVER"
mkdir -p "$WORK/win"
gobuild windows amd64 "$WORK/win/$APP_NAME.exe" "-H windowsgui"
rm -f cmd/backpocket-setup/rsrc_windows_*.syso
(cd "$WORK/win" && zip -qX "$ROOT/$OUT/Backpocket-Setup-Windows-x64.zip" "$APP_NAME.exe")

# --- Linux -------------------------------------------------------------------
for arch in amd64 arm64; do
	say "Linux $arch"
	name=x64
	[ "$arch" = arm64 ] && name=arm64
	dir="$WORK/linux-$arch/backpocket-setup"
	mkdir -p "$dir"
	gobuild linux "$arch" "$dir/backpocket-setup"
	cp cmd/backpocket-setup/icon/icon-256.png "$dir/backpocket-setup.png"
	tar -C "$WORK/linux-$arch" -czf "$OUT/Backpocket-Setup-Linux-$name.tar.gz" backpocket-setup
done

# --- Checksums --------------------------------------------------------------
say "SHA256SUMS"
(cd "$OUT" && sha256 Backpocket-Setup-macOS.zip Backpocket-Setup-Windows-x64.zip \
	Backpocket-Setup-Linux-x64.tar.gz Backpocket-Setup-Linux-arm64.tar.gz >SHA256SUMS)
cat "$OUT/SHA256SUMS"
ls -l "$OUT"
