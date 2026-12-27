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

# The oldest gh that --gh may be, as in install.sh.
gh_min_version=2.93.0

repo=code6x/pullgate
cert_identity=https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main
root=/Library/pullgate
bin=$root/bin/pullgate
label=io.github.code6x.pullgate

# A message that cannot be shown does not stop put_new, which ignores SIGPIPE.
say() { printf '%s\n' "$*" || :; }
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

# download gets the https URL $1 into the new file $2, at most $3 bytes. An
# old curl checks only the size that the server announces, so the shell
# limits the file too.
download() {
	(
		ulimit -f 140000
		exec curl -q --proto '=https' --proto-redir '=https' --tlsv1.2 --fail --silent --show-error --location \
			--retry 3 --connect-timeout 30 --max-time 900 --max-filesize "$3" --output "$2" "$1" </dev/null
	) || die "cannot download $1. Fix: check the network and the version, then run this again"
	check_size "$2" "$3"
}

check_size() {
	size=$(stat -f %z "$1") || die "cannot read the size of $1"
	[ "$size" -le "$2" ] || die "$1 is larger than $2 bytes. Nothing was installed. Fix: download it again"
}

# sha256 prints the SHA-256 of the file $1.
sha256() { shasum -a 256 <"$1" | cut -d ' ' -f 1; }

# at_least says whether the version X.Y.Z $1 is $2 or newer.
at_least() {
	/usr/bin/awk -v a="$1" -v b="$2" 'BEGIN {
		split(a, x, "."); split(b, y, ".")
		for (i = 1; i <= 3; i++) if (x[i] + 0 != y[i] + 0) exit !(x[i] + 0 > y[i] + 0)
		exit 0
	}'
}

# limit runs the program $2 with its arguments for at most $1 seconds. (macOS
# has no timeout command.) Give it a program, not a function: only that
# process is ended.
limit() {
	max=$1
	shift
	"$@" &
	child=$!
	# The time of its start: when the script is cut off and the number of the
	# process is used again, the new one is not ended.
	born=$(ps -o lstart= -p "$child") || :
	(
		nap=''
		trap 'kill $nap; exit 0' TERM
		sleep "$max" &
		nap=$!
		wait "$nap"
		[ -n "$born" ] && [ "$(ps -o lstart= -p "$child")" = "$born" ] && kill -9 "$child"
	) >/dev/null 2>&1 &
	guard=$!
	code=0
	wait "$child" || code=$?
	kill "$guard" 2>/dev/null || :
	return "$code"
}

# check_safe stops unless $1 belongs to root and no other user can change it:
# by its mode, by an ACL, or as the volume ignores owners. Each answer that
# is not clear stops too.
check_safe() {
	owner=$(stat -f %u "$1") || die "cannot read the owner of $1"
	[ "$owner" = 0 ] || die "$1 does not belong to root. Fix: use a file or folder of root (sudo chown root:wheel $1, when you know what it holds)"
	mode=$(stat -f %Lp "$1") || die "cannot read the mode of $1"
	case $mode in
	[0-7][014-5][014-5]) ;;
	*) die "other users can write to $1 (mode $mode). Fix: sudo chmod go-w $1" ;;
	esac
	# The first line of ls is the file; the others are its ACL.
	# shellcheck disable=SC2012 # find does not show an ACL
	acl=$(ls -lde "$1") || die "cannot read the ACL of $1"
	case $acl in
	'' | *' allow '*) die "$1 has an ACL that gives rights. Fix: sudo chmod -N $1" ;;
	esac
	volume=$(df -P "$1" | sed -n '2s/.*[0-9]% *//p')
	options=$(mount | grep -F " on $volume (") || die "cannot find the volume of $1"
	case $options in
	*noowners*) die "the volume of $1 ignores owners, so every user can change it. Fix: use another volume" ;;
	esac
}

# check_dir is check_safe for a folder that is no link.
check_dir() {
	if [ -L "$1" ] || [ ! -d "$1" ]; then
		die "$1 is not a plain folder. Fix: remove it, or look at what made it"
	fi
	check_safe "$1"
}

# check_program is check_safe for a program and each folder above it.
check_program() {
	if [ -L "$1" ] || [ ! -f "$1" ]; then
		die "$1 is not a regular file. Fix: give the program itself, not a link"
	fi
	check_safe "$1"
	dir=$(dirname "$1")
	while [ "$dir" != / ]; do
		check_dir "$dir"
		dir=$(dirname "$dir")
	done
	check_dir /
}

# look_agent sets loaded (launchd has the job: 1, else empty) and pid (its
# process, when it runs). It fails when launchd gives no clear answer.
look_agent() {
	loaded='' pid=''
	if job=$(launchctl print "system/$label" 2>/dev/null); then
		loaded=1
		pid=$(printf '%s\n' "$job" | sed -n 's/^[[:space:]]*pid = \([0-9][0-9]*\)$/\1/p' | head -n 1)
	else
		[ $? -eq 113 ] # 113: no such job
	fi
}

# look_all is look_agent, and sets listener: the listener that the agent
# started, when it runs.
look_all() {
	look_agent || return 1
	listener=''
	[ -z "$pid" ] || listener=$(pgrep -P "$pid" -f "$bin listen\$") || :
}

# agent_stays says whether the agent and its listener run, and are the same
# a bit later. The agent starts a listener that ended again after 5 seconds,
# so one that ends again and again is not the same.
agent_stays() {
	for _ in 1 2 3 4 5 6 7 8 9 10; do
		look_all || return 1
		[ -z "$listener" ] || break
		sleep 1
	done
	[ -n "$listener" ] || return 1
	first="$pid $listener"
	sleep 10
	look_all || return 1
	[ "$pid $listener" = "$first" ]
}

# end_update ends the launchd job of an /update that is not finished: what
# the administrator does now counts. It sets updating when there was one: the
# update may have stopped the agent.
end_update() {
	updating=''
	[ ! -e "/Library/LaunchDaemons/$label-update.plist" ] || updating=1
	rm -f "/Library/LaunchDaemons/$label-update.plist"
	n=0
	while
		code=0
		launchctl print "system/$label-update" >/dev/null 2>&1 || code=$?
		[ "$code" -ne 113 ] # 113: no such job; any other error is no answer
	do
		updating=1
		[ "$n" -lt 90 ] || die "the job of an unfinished /update did not stop, and pullgate may not run. Nothing was installed. Fix: restart the Mac, then run this again"
		[ $((n % 10)) -ne 0 ] || launchctl bootout "system/$label-update" 2>/dev/null || :
		n=$((n + 1))
		sleep 1
	done
}

# start_again starts the agent that an unfinished update may have stopped,
# before the script ends with an error.
start_again() {
	[ -n "$updating" ] && [ -n "$installed" ] || return 0
	"$bin" start || say "pullgate does not run now. Fix: sudo $bin start"
}

# keep_gh keeps the gh that checked the release, for the next /update. No
# error here stops the install.
keep_gh() {
	[ -n "$gh" ] && [ "$gh" != "$root/bin/gh" ] || return 0
	if ! { cat "$gh" >"$root/bin/gh.new" && chmod 755 "$root/bin/gh.new" && mv -f "$root/bin/gh.new" "$root/bin/gh"; }; then
		rm -f "$root/bin/gh.new" || :
		say "gh was not kept, so /update cannot check a release. To see why: sudo $bin doctor"
	fi
}

remove() {
	end_update
	if [ -n "$installed" ]; then
		"$bin" stop || die "pullgate did not stop. Fix: read the error above, then run this again"
	else
		rm -f "/Library/LaunchDaemons/$label.plist"
		look_agent || die "launchd did not say if pullgate runs. Fix: run this again, or restart the Mac"
		if [ -n "$loaded" ]; then
			launchctl bootout "system/$label" || die "the launchd job did not stop. Fix: restart the Mac"
		fi
	fi
	say "The files are still in $root. README.md, \"Remove pullgate from a Mac\", says how to delete them and the two users."
}

# run_gh runs gh with no token and an empty home. The proxy variables stay:
# gh gets the trusted root of Sigstore online.
run_gh() {
	limit 300 /usr/bin/env -i PATH=/usr/bin:/bin LC_ALL=C HOME="$tmp/home" GH_CONFIG_DIR="$tmp/home" GH_NO_UPDATE_NOTIFIER=1 \
		GH_NO_EXTENSION_UPDATE_NOTIFIER=1 GH_PROMPT_DISABLED=1 GH_TELEMETRY=false NO_COLOR=1 \
		https_proxy="${https_proxy-}" no_proxy="${no_proxy-}" "$gh" "$@" </dev/null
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
	if [ -n "$gh" ]; then check_program "$gh"; else get_gh; fi
	if ! have=$(run_gh --version 2>/dev/null); then
		die "gh does not run on this Mac (most often it needs a newer macOS). Fix: check the release on another computer, then give its SHA-256 with --sha256 (README.md, \"An old macOS\")"
	fi
	have=$(printf '%s\n' "$have" | sed -n '1s/^gh version \([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\).*/\1/p')
	if [ -z "$have" ] || ! at_least "$have" "$gh_min_version"; then
		die "$gh is not gh $gh_min_version or newer. Fix: leave out --gh, or give a newer one"
	fi
	if [ -n "$installed" ]; then
		say "The installed pullgate checks the release."
		limit 330 "$bin" verify-release --file "$tmp/$archive" --bundle "$tmp/$bundle" --sha256 "$got" --gh "$gh" && return
		[ -n "$current" ] || die "the installed pullgate does not run, or is no release, and it did not take the new one. Nothing was installed. Fix: read the error above. When $bin does not run, check the release on another computer and give its SHA-256 with --sha256 (README.md, \"An old macOS\")"
		die "the installed pullgate refused the release. Nothing was installed. Fix: read the error above, and download the files again"
	fi
	run_gh attestation verify "$tmp/$archive" --bundle "$tmp/$bundle" --repo "$repo" \
		--cert-identity "$cert_identity" --deny-self-hosted-runners ||
		die "the build attestation of the release is not valid. Nothing was installed. Fix: download the files again; do not use them when this fails again"
}

# put_new installs the checked program, and restarts an agent that launchd
# has. When the new one does not stay up, the old one comes back.
put_new() {
	# From here on, a Ctrl-C or a lost connection does not stop the script:
	# it may have to start the agent that an update stopped, and the old
	# program must come back when the new one does not start.
	trap '' HUP INT TERM PIPE
	end_update
	if ! look_agent; then
		start_again
		die "launchd did not say if pullgate runs. Nothing was installed. Fix: run this again, or restart the Mac"
	fi
	before=$pid
	loaded=$loaded$updating
	if [ -n "$installed" ]; then
		if ! { cat "$bin" >"$tmp/old" && chmod 700 "$tmp/old"; }; then
			start_again
			die "the installed pullgate cannot be copied to $tmp. Nothing was installed. Fix: check the free space of the disk, then run this again"
		fi
	fi
	if ! "$tmp/pullgate" install-binary; then
		start_again
		die "the new pullgate was not installed. Fix: read the error above"
	fi
	keep_gh
	if [ -z "$loaded" ]; then
		say "Installed pullgate $version in $bin."
		if [ -f "$root/listener.toml" ]; then
			say "It does not run. To start it: sudo $bin start"
		else
			say "Next: sudo $bin setup (README.md, \"macOS\")."
		fi
		return
	fi
	if "$bin" start && agent_stays; then
		say "Updated pullgate to $version, and it runs. To see if Telegram answers it, in six minutes: sudo $bin doctor"
		return
	fi
	[ -n "$installed" ] || die "the new pullgate did not start, and there was no old one. Fix: sudo $bin doctor"
	say "The new pullgate or its listener did not stay up. The old one comes back."
	"$tmp/old" install-binary || die "the old pullgate was not put back. Fix: install its version with --version"
	look_agent || pid=''
	if [ -z "$before" ] || [ "$pid" != "$before" ]; then # else the old agent never stopped
		"$bin" start || die "the old pullgate is back, but it did not start. Fix: sudo $bin doctor"
	fi
	agent_stays || die "the old pullgate is back, but it or its listener does not stay up. Fix: sudo $bin doctor, and sudo tail -n 50 $root/log/agent.log"
	die "pullgate $version was not installed; the old version runs. Fix: read the errors above, and sudo tail -n 50 $root/log/agent.log"
}

main() {
	version='' from='' gh='' sum='' remove=''
	while [ $# -gt 0 ]; do
		case $1 in
		--version | --from-dir | --gh | --sha256)
			[ -n "${2-}" ] || usage "$1 needs a value"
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
	installed=''
	if [ -e "$bin" ] || [ -L "$bin" ]; then
		check_program "$bin"
		installed=1
	fi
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
		case $sum in *[!0-9a-f]*) usage "--sha256 needs 64 hex digits in lower case" ;; esac
		[ ${#sum} -eq 64 ] || usage "--sha256 needs 64 hex digits in lower case"
	fi
	asked=$version
	if [ -z "$version" ]; then
		latest=$(curl -q --proto '=https' --tlsv1.2 --fail --silent --show-error --max-time 60 --output /dev/null \
			--write-out '%{redirect_url}' "https://github.com/$repo/releases/latest") ||
			die "cannot ask GitHub for the newest release. Fix: check the network, or give --version"
		version=${latest##*/v}
		[ -n "$version" ] || die "GitHub did not name the newest release. Fix: give --version"
	fi
	case $version in *[!0-9.]*) usage "the version is not X.Y.Z (without a v)" ;; esac
	printf '%s\n' "$version" | grep -Eqx '[0-9]+\.[0-9]+\.[0-9]+' || usage "the version is not X.Y.Z (without a v)"
	# Empty for a binary with no such version: it does not run, or it is a
	# build by hand. It is replaced when it takes the release, or with --sha256.
	current=''
	[ -z "$installed" ] || current=$(limit 60 "$bin" version 2>/dev/null | sed -n 's/^pullgate \([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\)$/\1/p')
	if [ -n "$current" ] && at_least "$current" "$version"; then
		if [ -z "$asked" ]; then
			say "The installed pullgate $current is the newest release or newer ($version). Nothing to do. To install $version anyway, run this again with --version $version."
			return
		fi
		[ "$current" = "$version" ] || say "This is a downgrade: replacing pullgate $current with the older pullgate $version, as --version asks."
	fi
	arch=amd64
	# Also in a shell that runs under Rosetta.
	[ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" != 1 ] || arch=arm64

	check_dir /Library
	[ -e "$root" ] || [ -L "$root" ] || mkdir -m 755 "$root"
	check_dir "$root"
	[ -e "$root/tmp" ] || [ -L "$root/tmp" ] || mkdir -m 700 "$root/tmp"
	check_dir "$root/tmp"
	# What a power loss left. Not one that is new: another run may use it.
	find "$root/tmp" -maxdepth 1 -name 'install.*' -mmin +1440 -exec rm -rf {} +
	umask 077
	tmp=$(mktemp -d "$root/tmp/install.XXXXXXXX")
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' HUP INT TERM
	mkdir "$tmp/home"

	archive=pullgate_${version}_darwin_$arch.tar.gz
	bundle=pullgate_$version.sigstore.json
	for f in SHA256SUMS "$bundle" "$archive"; do
		max=1048576
		[ "$f" != "$archive" ] || max=67108864
		if [ -n "$from" ]; then
			if [ -L "$from/$f" ] || [ ! -f "$from/$f" ]; then
				die "$from/$f is not a file. Fix: put the three files of the release there"
			fi
			check_size "$from/$f" "$max"
			# head: no owner, mode, ACL or quarantine mark comes along.
			head -c "$max" "$from/$f" >"$tmp/$f" || die "cannot read $from/$f. Fix: put the three files of the release there"
		else
			download "https://github.com/$repo/releases/download/v$version/$f" "$tmp/$f" "$max"
		fi
		[ "$f" != SHA256SUMS ] || grep -Eqx "[0-9a-f]{64}  $archive" "$tmp/SHA256SUMS" ||
			die "the release $version has no file $archive. Nothing was installed. Fix: give another version with --version; 0.18.0 and older have no macOS files"
	done
	got=$(sha256 "$tmp/$archive")
	[ "$(grep -Ex "[0-9a-f]{64}  $archive" "$tmp/SHA256SUMS")" = "$got  $archive" ] ||
		die "the SHA-256 of $archive is not the one line of SHA256SUMS. Nothing was installed. Fix: download the files again, all from the same release"
	check_release
	tar -xOzf "$tmp/$archive" pullgate >"$tmp/pullgate" || die "the archive holds no pullgate. Nothing was installed"
	chmod 700 "$tmp/pullgate"
	said=$(limit 60 "$tmp/pullgate" version) || die "the new pullgate does not run on this Mac. Nothing was installed. Fix: README.md, \"macOS\", names the oldest macOS"
	[ "$said" = "pullgate $version" ] || die "the new pullgate says \"$said\", not \"pullgate $version\". Nothing was installed. Do not use this release"
	put_new
}

# A clean environment: nothing of the user's shell changes what root runs.
# Only a proxy stays. The mark is an argument, so no variable can skip this.
PATH=/usr/bin:/bin:/usr/sbin:/sbin
export PATH
if [ "${1-}" != --clean-env ]; then
	exec /usr/bin/env -i LC_ALL=C PATH="$PATH" https_proxy="${https_proxy-${HTTPS_PROXY-}}" \
		no_proxy="${no_proxy-${NO_PROXY-}}" /bin/sh "$0" --clean-env "$@"
fi
shift
main "$@"
