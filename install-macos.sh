#!/bin/sh
# install-macos.sh installs pullgate on a Mac from a release on GitHub, or
# updates it. README.md (section "macOS") shows how to get and run it, and
# DESIGN.md (section "macOS") says what it does.
#
#   sudo sh install-macos.sh [--version X.Y.Z] [--from-dir DIR]
#                            [--gh PATH | --sha256 HEX]
#   sudo sh install-macos.sh --remove
#
# It installs nothing unless every check passes:
#   - the SHA-256 of the archive is the one in SHA256SUMS of the release;
#   - the build attestation: the release workflow of code6x/pullgate on main
#     built the archive, on a runner that GitHub hosts. The installed
#     pullgate checks it (pullgate verify-release), so the old version
#     checks the new one. At a first install, gh checks it;
#   - the new pullgate says that it is the version asked for.
# With --sha256, the owner checked the archive on another computer, and the
# archive must have that SHA-256. This is for macOS 10.15 and 11, where gh
# does not run.
#
# All the work is in functions, and only the last line starts it. So if a
# download of this file stops in the middle, nothing runs.
#
# Exit codes: 0 done, 1 failure, 64 wrong usage.

set -eu

# The gh that checks the attestation, and the SHA-256 of its zip file for
# each CPU: the lines of gh_2.102.0_checksums.txt of that release. Both files
# passed "gh attestation verify --repo cli/cli" on 2026-12-26. Change the
# version and both SHA-256s together (docs/releasing.md, "Move the pinned
# gh").
gh_version=2.102.0
gh_sha256_amd64=b245f24eb2bf5f75b426b4c26da3651a107f8d5b6f4fddfbfccc5679041378b3
gh_sha256_arm64=da922c20d1792e5b2cbf375593d7a658acf034c12c84e007e71c76ef959c337e

repo=code6x/pullgate
cert_identity=https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main
root=/Library/pullgate
bin=$root/bin/pullgate
label=io.github.code6x.pullgate

say() { printf '%s\n' "$*"; }
die() {
	printf 'install-macos.sh: %s\n' "$*" >&2
	exit 1
}
usage() {
	[ $# -eq 0 ] || printf 'install-macos.sh: %s\n' "$*" >&2
	cat >&2 <<'EOF'
usage: sudo sh install-macos.sh [--version X.Y.Z] [--from-dir DIR] [--gh PATH | --sha256 HEX]
       sudo sh install-macos.sh --remove

  --version X.Y.Z  the version to install (default: the newest release)
  --from-dir DIR   take the three files of the release from DIR; needs --version
  --gh PATH        check the release with this gh, which only root can change
                   (default: download gh and check its SHA-256)
  --sha256 HEX     do not run gh: the archive must have this SHA-256, which you
                   checked on another computer (macOS 10.15 and 11)
  --remove         stop pullgate and remove its launchd job; the files stay
EOF
	exit 64
}

# download gets the https URL $1 into the new file $2, at most $3 bytes.
download() {
	curl -q --proto '=https' --proto-redir '=https' --tlsv1.2 --fail --silent --show-error --location \
		--retry 3 --connect-timeout 30 --max-time 900 --max-filesize "$3" --output "$2" "$1" </dev/null ||
		die "cannot download $1. Fix: check the network and the version, then run this again"
}

# sha256 prints the SHA-256 of the file $1.
sha256() { shasum -a 256 <"$1" | cut -d ' ' -f 1; }

# check_dir stops unless $1 is a folder of root that no other user can
# change, also not by an ACL, and no link.
check_dir() {
	if [ -L "$1" ] || [ ! -d "$1" ]; then
		die "$1 is not a plain folder. Fix: remove it, or look at what made it"
	fi
	[ "$(stat -f %u "$1")" = 0 ] || die "$1 does not belong to root. Fix: sudo chown root:wheel $1"
	case $(stat -f %Sp "$1") in
	?????w* | ????????w*) die "other users can write in $1. Fix: sudo chmod go-w $1" ;;
	esac
	# The first line of ls is the folder; the others are its ACL.
	# shellcheck disable=SC2012 # find does not show an ACL
	if ls -lde "$1" | tail -n +2 | grep -q ' allow '; then
		die "$1 has an ACL that gives rights. Fix: sudo chmod -N $1"
	fi
}

# agent_pid prints the process ID of the agent, or nothing.
agent_pid() {
	launchctl print "system/$label" 2>/dev/null | sed -n 's/^[[:space:]]*pid = \([0-9][0-9]*\)$/\1/p' | head -n 1
}

# agent_stays says whether the agent runs, and still runs a bit later.
agent_stays() {
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		first=$(agent_pid)
		[ -z "$first" ] || break
		sleep 1
	done
	[ -n "$first" ] || return 1
	sleep 6
	[ "$(agent_pid)" = "$first" ]
}

remove() {
	if [ -x "$bin" ]; then
		"$bin" stop || die "pullgate did not stop. Fix: read the error above, then run this again"
	else
		rm -f "/Library/LaunchDaemons/$label.plist"
		if launchctl print "system/$label" >/dev/null 2>&1; then
			launchctl bootout "system/$label" || die "the launchd job did not stop. Fix: restart the Mac"
		fi
	fi
	say "The files are still in $root. README.md, \"Remove pullgate from a Mac\", says how to delete them and the two users."
}

# run_gh runs gh with no token and an empty home.
run_gh() {
	env -i PATH=/usr/bin:/bin LC_ALL=C HOME="$tmp/home" GH_CONFIG_DIR="$tmp/home" GH_NO_UPDATE_NOTIFIER=1 \
		GH_NO_EXTENSION_UPDATE_NOTIFIER=1 GH_PROMPT_DISABLED=1 GH_TELEMETRY=false NO_COLOR=1 "$gh" "$@" </dev/null
}

get_gh() {
	case $arch in
	arm64) want=$gh_sha256_arm64 ;;
	*) want=$gh_sha256_amd64 ;;
	esac
	name=gh_${gh_version}_macOS_$arch
	say "Downloading gh $gh_version, which checks the release."
	download "https://github.com/cli/cli/releases/download/v$gh_version/$name.zip" "$tmp/gh.zip" 67108864
	[ "$(sha256 "$tmp/gh.zip")" = "$want" ] || die "gh $gh_version does not have the SHA-256 in this script. Nothing was installed. Fix: run this again; do not go on when it fails again"
	unzip -p "$tmp/gh.zip" "$name/bin/gh" >"$tmp/gh"
	chmod 700 "$tmp/gh"
	gh=$tmp/gh
}

check_release() {
	if [ -n "$sum" ]; then
		[ "$got" = "$sum" ] || die "the SHA-256 of $archive is $got, not the one of --sha256. Nothing was installed. Fix: check the file on the other computer again"
		say "The archive has the SHA-256 that you gave. Its build attestation is not checked here."
		return
	fi
	[ -n "$gh" ] || get_gh
	if ! run_gh --version >/dev/null 2>&1; then
		die "gh does not run on this Mac (it needs a newer macOS). Fix: check the release on another computer, then give its SHA-256 with --sha256 (README.md, \"An old macOS\")"
	fi
	if [ -x "$bin" ]; then
		check_dir "$root/bin"
		say "The installed pullgate checks the release."
		"$bin" verify-release --file "$tmp/$archive" --bundle "$tmp/$bundle" --sha256 "$got" --gh "$gh" ||
			die "the installed pullgate refused the release. Nothing was installed. Fix: read the error above, and download the files again"
		return
	fi
	run_gh attestation verify "$tmp/$archive" --bundle "$tmp/$bundle" --repo "$repo" \
		--cert-identity "$cert_identity" --deny-self-hosted-runners ||
		die "the build attestation of the release is not valid. Nothing was installed. Fix: download the files again; do not use them when this fails again"
}

# put_new installs the checked program, and restarts an agent that ran.
# When the new one does not stay up, the old one comes back.
put_new() {
	before=$(agent_pid)
	old=
	if [ -f "$bin" ]; then
		old=$tmp/old
		cat "$bin" >"$old"
		chmod 700 "$old"
	fi
	"$tmp/pullgate" install-binary || die "the new pullgate was not installed. Fix: read the error above"
	if [ -z "$before" ]; then
		say "Installed pullgate $version in $bin."
		if [ -f "$root/listener.toml" ]; then
			say "It does not run. To start it: sudo $bin start"
		else
			say "Next: sudo $bin setup (README.md, \"macOS\")."
		fi
		return
	fi
	if "$bin" start && agent_stays; then
		say "Updated pullgate to $version, and it runs."
		return
	fi
	say "The new pullgate did not start. The old one comes back."
	"$old" install-binary || die "the old pullgate was not put back. Fix: install its version with --version"
	if [ "$(agent_pid)" != "$before" ]; then # else the old agent never stopped
		"$bin" start || die "the old pullgate is back, but it did not start. Fix: sudo $bin doctor"
	fi
	die "pullgate $version was not installed; the old version runs. Fix: read the errors above, and sudo tail -n 50 $root/log/agent.log"
}

main() {
	version='' from='' gh='' sum='' remove=''
	while [ $# -gt 0 ]; do
		case $1 in
		--version | --from-dir | --gh | --sha256)
			[ $# -ge 2 ] || usage "$1 needs a value"
			case $1 in
			--version) version=$2 ;;
			--from-dir) from=$2 ;;
			--gh) gh=$2 ;;
			--sha256) sum=$2 ;;
			esac
			shift 2
			;;
		--remove)
			remove=1
			shift
			;;
		*) usage "unknown option $1" ;;
		esac
	done
	[ "$(uname -s)" = Darwin ] || die "this is not a Mac. Fix: README.md says how to install on Linux and Windows"
	[ "$(id -u)" = 0 ] || die "this must run as root. Fix: sudo sh install-macos.sh"
	if [ -n "$remove" ]; then
		[ -z "$version$from$gh$sum" ] || usage "--remove takes no other option"
		remove
		return
	fi
	[ -z "$from" ] || [ -n "$version" ] || usage "--from-dir needs --version"
	[ -z "$gh" ] || [ -z "$sum" ] || usage "give --gh or --sha256, not both"
	case $gh in '' | /*) ;; *) usage "--gh needs an absolute path" ;; esac
	if [ -n "$sum" ]; then
		[ -n "$version" ] || usage "--sha256 needs --version"
		printf '%s\n' "$sum" | grep -Eqx '[0-9a-f]{64}' || usage "--sha256 needs 64 hex digits in lower case"
	fi
	if [ -z "$version" ]; then
		latest=$(curl -q --proto '=https' --tlsv1.2 --fail --silent --show-error --max-time 60 --output /dev/null \
			--write-out '%{redirect_url}' "https://github.com/$repo/releases/latest") ||
			die "cannot ask GitHub for the newest release. Fix: check the network, or give --version"
		version=${latest##*/v}
	fi
	printf '%s\n' "$version" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+' || usage "the version is not X.Y.Z (without a v)"
	arch=amd64
	# Also in a shell that runs under Rosetta.
	[ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" != 1 ] || arch=arm64

	check_dir /Library
	[ -e "$root" ] || [ -L "$root" ] || mkdir -m 755 "$root"
	check_dir "$root"
	[ -e "$root/tmp" ] || [ -L "$root/tmp" ] || mkdir -m 700 "$root/tmp"
	check_dir "$root/tmp"
	umask 077
	tmp=$(mktemp -d "$root/tmp/install.XXXXXXXX")
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' HUP INT TERM
	mkdir "$tmp/home"

	archive=pullgate_${version}_darwin_$arch.tar.gz
	bundle=pullgate_$version.sigstore.json
	for f in SHA256SUMS "$bundle" "$archive"; do
		if [ -n "$from" ]; then
			# cat: no owner, mode, ACL or quarantine mark comes along.
			cat "$from/$f" >"$tmp/$f" || die "cannot read $from/$f. Fix: put the three files of the release there"
		else
			max=1048576
			[ "$f" != "$archive" ] || max=67108864
			download "https://github.com/$repo/releases/download/v$version/$f" "$tmp/$f" "$max"
		fi
	done
	got=$(sha256 "$tmp/$archive")
	[ "$(grep -Ex "[0-9a-f]{64}  $archive" "$tmp/SHA256SUMS")" = "$got  $archive" ] ||
		die "the SHA-256 of $archive is not the one line of SHA256SUMS. Nothing was installed. Fix: download the files again, all from the same release"
	check_release
	tar -xOzf "$tmp/$archive" pullgate >"$tmp/pullgate" || die "the archive holds no pullgate. Nothing was installed"
	chmod 700 "$tmp/pullgate"
	said=$("$tmp/pullgate" version) || die "the new pullgate does not run on this Mac. Nothing was installed. Fix: README.md, \"macOS\", names the oldest macOS"
	[ "$said" = "pullgate $version" ] || die "the new pullgate says \"$said\", not \"pullgate $version\". Nothing was installed. Do not use this release"
	put_new
}

# A clean environment: nothing of the user's shell changes what root runs.
if [ "${PULLGATE_INSTALL-}" != clean ]; then
	exec env -i PULLGATE_INSTALL=clean LC_ALL=C PATH=/usr/bin:/bin:/usr/sbin:/sbin /bin/sh "$0" "$@"
fi
main "$@"
