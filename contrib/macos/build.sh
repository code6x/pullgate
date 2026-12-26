#!/bin/sh
# Builds pullgate for macOS (Apple silicon and Intel) on Linux, and packs
# pullgate_VERSION_darwin_ARCH.tar.gz in DIST, with a fixed owner, mode and
# time. The release workflow and CI both use it (docs/releasing.md, "The
# macOS builds").
#
#   sh contrib/macos/build.sh VERSION DIST
#
# Go's linker signs the program for Apple silicon ad hoc, as that Mac starts
# no program without a signature. The Intel build has a small patch of Go, so that it
# starts on macOS 10.15 and 11 (internal/macosbuild). The build stops when
# Go changed the files of the patch, or when the program imports a symbol
# that macOS 10.15 may not have.
set -eu
[ $# -eq 2 ] || {
	echo "usage: build.sh VERSION DIST" >&2
	exit 2
}
version=$1
dist=$2
case $version in
*[!0-9.]* | .* | *. | *..* | '')
	echo "build.sh: the version \"$version\" is not X.Y.Z. Fix: give the version without the v." >&2
	exit 2
	;;
esac
mkdir -p -- "$dist"
dist=$(cd -P -- "$dist" && pwd)
cd -P -- "$(dirname -- "$0")/../.."
mtime=@$(git log -1 --format=%ct)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

overlay=$(go run ./cmd/macos-build overlay "$work/overlay")
for arch in arm64 amd64; do
	name=pullgate_${version}_darwin_${arch}
	stage=$work/$name
	mkdir "$stage"
	set --
	[ "$arch" != amd64 ] || set -- -overlay "$overlay"
	CGO_ENABLED=0 GOOS=darwin GOARCH=$arch \
		go build "$@" -trimpath -ldflags "-w -X main.version=${version}" -o "$stage/pullgate" ./cmd/pullgate
	[ "$arch" != amd64 ] || go run ./cmd/macos-build symbols "$stage/pullgate"
	cp LICENSE README.md CHANGELOG.md install-macos.sh "$stage/"
	tar --owner=0 --group=0 --numeric-owner --mode=go-w --mtime="$mtime" \
		-C "$stage" -cf - pullgate LICENSE README.md CHANGELOG.md install-macos.sh >"$work/$name.tar"
	gzip -9n <"$work/$name.tar" >"$dist/$name.tar.gz"
	echo "$dist/$name.tar.gz"
done
