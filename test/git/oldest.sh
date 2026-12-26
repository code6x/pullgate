#!/bin/sh
# The tests of internal/gitx with the oldest git that the README names
# (code6x/pullgate#233, DESIGN.md section 14). It builds the test program
# without cgo and runs it in a container that has exactly that git. It
# needs go, docker and the network (the image, and the git package of it).
#
# Usage, from any folder: sh test/git/oldest.sh
set -eu

# Alpine 3.14 is the release with git 2.32. The image is pinned by its
# digest, the package by its version; apk checks the signature of the
# package. To move to another git, change MinVersion in
# internal/gitx/version.go, the README, and these two lines together.
image='alpine:3.14@sha256:0f2d5c38dd7a4f4f733e688e3a6733cb5ab1ac6e3cb4603a5dd564e5bfb80eed'
git=2.32.7

cd "$(dirname "$0")/../.."
min="$(sed -n 's/^[[:space:]]*MinVersion = "\([0-9.]*\)"$/\1/p' internal/gitx/version.go)"
case "$git" in
"$min".*) ;;
*)
	echo "FAIL: this script tests git $git, but pullgate takes git ${min:-?} or newer. Fix: use an image with git ${min:-?} in $0" >&2
	exit 1
	;;
esac

dir="$(mktemp -d)"
trap 'rm -rf "$dir"' EXIT
chmod 0755 "$dir"
CGO_ENABLED=0 go test -c -o "$dir/gitx.test" ./internal/gitx
# CI=true: a test fails when git is missing, and does not skip.
# shellcheck disable=SC2016 # the shell in the container expands these
docker run --rm -v "$dir:/t:ro" -e CI=true -e WANT="$git" "$image" sh -euc '
	apk add --no-cache "git=$WANT-r0"
	have="$(git version)"
	echo "In the container: $have"
	if [ "$have" != "git version $WANT" ]; then
		echo "FAIL: want git version $WANT" >&2
		exit 1
	fi
	cd /tmp
	exec /t/gitx.test -test.v
' >"$dir/out" 2>&1 || {
	cat "$dir/out"
	echo "FAIL: the tests did not pass with git $git, or the container or its git package could not be fetched; see above" >&2
	exit 1
}
cat "$dir/out"
# A test that is skipped shows nothing about this git.
if grep -e '--- SKIP' "$dir/out" >&2 || ! grep -q -e '--- PASS: TestFetchAncestorLogDiff' "$dir/out"; then
	echo "FAIL: a test was skipped, or the tests did not run" >&2
	exit 1
fi
echo "ok: the tests of internal/gitx pass with git $git"
