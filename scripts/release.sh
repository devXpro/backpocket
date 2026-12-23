#!/bin/sh
# Builds a Backpocket release (RELEASING.md). By default a dry run: it builds into dist/ and changes nothing else.
#
#   scripts/release.sh VERSION [--beta] [--unsigned] [--publish]
#
#   VERSION     1.2.3 for stable, 1.2.3-beta.1 with --beta
#   --beta      a pre-release: only routers on the beta channel take it
#   --unsigned  no signature, the Keychain is not asked: dist/payload is then for local tests only
#   --publish   also create the GitHub release with gh (the owner's step, never by default)
#
# dist/payload/ gets backpocket-linux-arm64, start.sh, manifest.json and manifest.json.sig: the release assets, and
# what Backpocket Setup embeds. The build is reproducible: the same commit and Go version give the same bytes
# (-trimpath, CGO_ENABLED=0, no VCS stamp, the commit's date in the manifest).
#
# The signing key never touches the disk and is never printed: the script pipes it from the macOS Keychain
# (security find-generic-password -s backpocket-release-signing -w) into bp-sign's stdin. During a key rotation
# BACKPOCKET_SIGNING_ITEMS="new-item old-item" signs with both keys, one signature per line.
set -eu

REPO=devXpro/backpocket
MODULE=github.com/devXpro/backpocket
ITEMS=${BACKPOCKET_SIGNING_ITEMS:-backpocket-release-signing}

die() {
	echo "release: $*" >&2
	exit 1
}
usage() {
	sed -n '4,9p' "$0" | sed 's/^# \{0,1\}//' >&2
	exit 2
}

[ $# -ge 1 ] || usage
VERSION=$1
shift
CHANNEL=stable
SIGN=1
PUBLISH=0
for arg in "$@"; do
	case $arg in
	--beta) CHANNEL=beta ;;
	--unsigned) SIGN=0 ;;
	--publish) PUBLISH=1 ;;
	*) usage ;;
	esac
done
case $CHANNEL in
stable) echo "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$' || die "a stable version is X.Y.Z, not $VERSION" ;;
beta) echo "$VERSION" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+-[0-9A-Za-z.-]+$' || die "a beta version is X.Y.Z-beta.N, not $VERSION" ;;
esac
[ "$PUBLISH" = 0 ] || [ "$SIGN" = 1 ] || die "--publish needs the signature"

cd "$(dirname "$0")/.."
export GOTOOLCHAIN=local CGO_ENABLED=0
GOVERSION=$(go env GOVERSION)
WANT_GO=go$(sed -n 's/^go //p' go.mod)
COMMIT=$(git rev-parse --short=7 HEAD)
DATE=$(TZ=UTC git log -1 --date=format-local:%Y-%m-%dT%H:%M:%SZ --format=%cd HEAD)
TAG=v$VERSION

if [ "$PUBLISH" = 1 ]; then
	[ -z "$(git status --porcelain)" ] || die "the tree has changes: commit them first"
	[ "$GOVERSION" = "$WANT_GO" ] || die "Go is $GOVERSION, go.mod says $WANT_GO: official builds use that one"
	! git rev-parse -q --verify "refs/tags/$TAG" >/dev/null || die "the tag $TAG exists"
	! gh release view "$TAG" --repo "$REPO" >/dev/null 2>&1 || die "the release $TAG exists on GitHub"
	gh api -X GET "repos/$REPO/commits/$(git rev-parse HEAD)" >/dev/null 2>&1 || die "commit $COMMIT is not on GitHub: push it first"
elif [ "$GOVERSION" != "$WANT_GO" ]; then
	echo "release: note: Go is $GOVERSION, go.mod says $WANT_GO: the bytes will differ from an official build" >&2
fi

TOOLS=$(mktemp -d)
trap 'rm -rf "$TOOLS"' EXIT
go build -o "$TOOLS/bp-sign" ./cmd/bp-sign

rm -rf dist/payload
mkdir -p dist/payload
P=dist/payload
LDFLAGS="-s -w -X $MODULE/internal/buildinfo.Version=$VERSION -X $MODULE/internal/buildinfo.Commit=$COMMIT"
GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags "$LDFLAGS" -o "$P/backpocket-linux-arm64" ./cmd/backpocket
cp deploy/start.sh "$P/start.sh"
chmod 755 "$P/backpocket-linux-arm64" "$P/start.sh"
sh -n "$P/start.sh"
"$TOOLS/bp-sign" manifest -version "$VERSION" -channel "$CHANNEL" -date "$DATE" -commit "$COMMIT" \
	-notes "https://github.com/$REPO/releases/tag/$TAG" "$P/backpocket-linux-arm64" "$P/start.sh" >"$P/manifest.json"

if [ "$SIGN" = 1 ]; then
	: >"$P/manifest.json.sig"
	for item in $ITEMS; do
		security find-generic-password -s "$item" -w | "$TOOLS/bp-sign" sign "$P/manifest.json" >>"$P/manifest.json.sig" ||
			die "signing with the Keychain item $item failed (RELEASING.md tells how to make the key)"
	done
	if ! "$TOOLS/bp-sign" verify "$P/manifest.json" "$P/manifest.json.sig"; then
		[ "$PUBLISH" = 0 ] || die "the signature does not verify with the keys built into Backpocket: routers would refuse it"
		echo "release: warning: routers would refuse this signature: the key is not in internal/update/keys.go" >&2
	fi
else
	echo "release: unsigned: dist/payload is for local tests only" >&2
fi

echo "release: Backpocket $VERSION ($CHANNEL), commit $COMMIT, $GOVERSION"
(cd "$P" && shasum -a 256 ./* && wc -c ./*)

if [ "$PUBLISH" = 1 ]; then
	PRE=
	[ "$CHANNEL" = stable ] || PRE=--prerelease
	# shellcheck disable=SC2086 # PRE is one flag or nothing
	gh release create "$TAG" --repo "$REPO" --target "$(git rev-parse HEAD)" --title "Backpocket $VERSION" $PRE --generate-notes \
		"$P/backpocket-linux-arm64" "$P/start.sh" "$P/manifest.json" "$P/manifest.json.sig"
	echo "release: published $TAG"
else
	beta=
	[ "$CHANNEL" = stable ] || beta=" --beta"
	echo "release: dry run, nothing published. To publish: scripts/release.sh $VERSION$beta --publish"
fi
