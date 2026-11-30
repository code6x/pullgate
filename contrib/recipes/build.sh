#!/bin/sh
# Packs each recipe of contrib/recipes/ as pullgate_VERSION_recipe_NAME.tar.gz
# in DIST, with the shared files of lib/, the version in its manifest, and
# a fixed owner, mode and time (README "Recipes that pullgate ships").
# The release workflow and CI both use it.
#
#   sh contrib/recipes/build.sh VERSION DIST
set -eu
[ $# -eq 2 ] || {
	echo "usage: build.sh VERSION DIST" >&2
	exit 2
}
version=$1
dist=$2
case $version in
*[!0-9.]* | .* | *. | *..* | '') echo "build.sh: the version \"$version\" is not X.Y.Z. Fix: give the version without the v." >&2; exit 2 ;;
esac
[ "$(echo "$version" | tr -cd . | wc -c)" -eq 2 ] || { echo "build.sh: the version \"$version\" is not X.Y.Z." >&2; exit 2; }
here=$(cd -P -- "$(dirname -- "$0")" && pwd)
mkdir -p -- "$dist"
dist=$(cd -P -- "$dist" && pwd)
# The time of the last commit, so a rebuild gives the same files.
mtime=@$(git -C "$here" log -1 --format=%ct 2>/dev/null || echo 0)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
n=0
for d in "$here"/*/; do
	name=$(basename -- "$d")
	[ "$name" != lib ] || continue
	[ -f "$d/pullgate-recipe.toml" ] || continue
	case $name in
	*[!a-z0-9-]*) echo "build.sh: the recipe folder \"$name\" is not a plain name." >&2; exit 1 ;;
	esac
	stage=$work/$name
	mkdir -p "$stage"
	# Only the files that git tracks, so a local file never goes out. The
	# files of lib/ go into each recipe as lib/.
	# shellcheck disable=SC2016 # the inner sh expands them
	(cd "$here" && git ls-files -z -- "$name" lib) | (cd "$here" && xargs -0 -I{} sh -c '
		case $2 in lib/*) to=$1/$2 ;; *) to=$1/${2#*/} ;; esac
		mkdir -p "$(dirname "$to")" && cp -P -- "$2" "$to"' _ "$stage" {})
	# The manifest version must be the tag of the release (DESIGN.md section 19).
	m=$stage/pullgate-recipe.toml
	[ "$(grep -c '^version = "0\.0\.0"$' "$m")" -eq 1 ] || { echo "build.sh: $name/pullgate-recipe.toml needs exactly one line version = \"0.0.0\"." >&2; exit 1; }
	sed "s/^version = \"0\\.0\\.0\"\$/version = \"$version\"/" "$m" >"$m.new"
	mv -- "$m.new" "$m"
	# A file with an execute bit in the checkout gets 0755, any other 0644.
	find "$stage" -type d -exec chmod 0755 {} +
	find "$stage" -type f -exec sh -c 'here=$0 stage=$1 name=$2; shift 2; for f; do
		rel=${f#"$stage"/}
		case $rel in lib/*) src=$here/$rel ;; *) src=$here/$name/$rel ;; esac
		if [ -x "$src" ]; then chmod 0755 "$f"; else chmod 0644 "$f"; fi
	done' "$here" "$stage" "$name" {} +
	if find "$stage" ! -type f ! -type d | grep -q .; then
		echo "build.sh: $name holds a file that is not a plain file or folder." >&2
		exit 1
	fi
	out=$dist/pullgate_${version}_recipe_${name}.tar.gz
	(cd "$stage" && find . -mindepth 1 | sed 's|^\./||' | LC_ALL=C sort) >"$work/$name.list"
	tar --owner=0 --group=0 --numeric-owner --mode=go-w --mtime="$mtime" --no-recursion \
		-C "$stage" -cf - -T "$work/$name.list" | gzip -9n >"$out"
	echo "$out"
	n=$((n + 1))
done
[ "$n" -gt 0 ] || { echo "build.sh: no recipe found in $here." >&2; exit 1; }
