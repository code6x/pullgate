#!/bin/sh
# install.sh installs pullgate from a release on GitHub, or updates it.
#
# Run it as root on the host itself. README.md (section "Install") shows
# how to get and run it, DESIGN.md (section 16) says what it does, and
# THREAT-MODEL.md (T17) says what it trusts.
#
#   sh install.sh [--version X.Y.Z] [--bin-dir DIR] [--gh PATH] [--reinstall]
#
# "pullgate update" runs a copy of this script that is built into the
# binary, with --check-only, or with --sha256 and --forward-only (DESIGN.md
# section 15). Lines that start with "@pullgate " on the standard output
# are for it.
#
# It installs nothing unless every check passes:
#   - only root can change the bin directory, the old file, the temporary
#     directory and the gh of --gh (when the script does not run as root,
#     the user who runs it may too);
#   - the release has the tag vX.Y.Z of the version;
#   - the SHA-256 of the tarball is the one in SHA256SUMS of the release;
#   - gh attestation verify, with the bundle file of the release, says that
#     the release workflow of code6x/pullgate on main built the tarball, on
#     a runner that GitHub hosts. With --verify-with-installed, the
#     installed pullgate checks it (pullgate verify-release, the verifier
#     verify-gh of DESIGN.md section 29), so the old version checks the
#     new one; without it (a first install), this script runs gh itself;
#   - the new pullgate says that it is the version asked for. The
#     attestation proves which workflow built a file, not its version, so
#     this check stops an older build that was published under a newer
#     name.
#
# All the work is in functions, and only the last line starts it. So if a
# download stops in the middle, nothing runs.
#
# Exit codes: 0 done or nothing to do, 1 failure, 64 wrong usage.

set -eu

# The gh that checks the attestation when --gh is not given, and the
# SHA-256 of its tarball for each CPU. The SHA-256s are the lines of
# gh_2.102.0_checksums.txt of that release, and both tarballs passed
# "gh attestation verify --repo cli/cli" on 2026-10-17. Change the version
# and both SHA-256s together, and check them in the same way.
gh_version=2.102.0
gh_sha256_amd64=bb766f710eef8ede859c18578c72c327597cd4c8a85b06001b1f3843c6019386
gh_sha256_arm64=7862c86c72f43df3a2d93ddde6f473285b4e2af61b494849846827e513ef6484

# The gh of the host. Without --gh, the script uses it when only root can
# change it and it is $gh_min_version or newer. When it is missing, too
# old, or prints no version, the script downloads the pinned gh above. When
# it is there but another user can change it, the script stops.
host_gh=/usr/bin/gh

# The folder where the script keeps the pinned gh that it downloaded and
# checked: $gh_keep_dir/$gh_version/gh, with the SHA-256 of that file in
# gh.sha256 next to it (DESIGN.md section 16). pullgate checks a recipe
# with this copy when the host has no good gh, and the script uses it
# instead of a new download. The folders and the files are root's, and
# only root can change them. internal/ghkeep reads the same folder.
gh_keep_dir=/usr/local/lib/pullgate/gh

# The oldest gh that --gh, or the gh of the host, may be. Older versions have known bugs in
# gh attestation verify (GHSA-fgw4-v983-mgp8, GHSA-8xvp-7hj6-mcj9). Newer
# advisories (GHSA-mm27-mwq9-fr5g, GHSA-wjmr-j3rp-mh2g, GHSA-4mq3-hpgx-9cx8)
# are about --signer-repo, --signer-workflow and --source-ref only, which
# this script does not use.
gh_min_version=2.93.0

repo=code6x/pullgate

# Only the release workflow on main may have built the tarball. This is
# the identity of docs/releasing.md, "Verify a download".
cert_identity=https://github.com/code6x/pullgate/.github/workflows/release.yml@refs/heads/main

# As root, the script runs only the programs of these directories.
root_path=/usr/sbin:/usr/bin:/sbin:/bin

# Time limits, in seconds, of the programs that the script runs, other
# than curl (it has its own). timeout sends TERM, and KILL 10 seconds
# later.
max_run=60     # pullgate version, gh --version
max_verify=300 # gh attestation verify: it gets the trusted root of Sigstore online

# Size limits of the downloads, in bytes. An older curl checks only the
# size that the server announces.
max_small=1048576 # 1 MiB: the answer of the API, SHA256SUMS, the bundle
max_big=67108864  # 64 MiB: the tarballs of pullgate and of gh
max_notes=262144  # 256 KiB: CHANGELOG.md for --notes-out; a bigger one gives no notes

usage() {
	cat <<EOF
Usage: sh install.sh [--version X.Y.Z] [--bin-dir DIR] [--gh PATH] [--reinstall]

Install pullgate from a release on GitHub, or update it. Run it as root on
the host itself.

  --version X.Y.Z  install this version, also one that is older than the
                   installed one (default: the newest release)
  --bin-dir DIR    install pullgate as DIR/pullgate (default /usr/local/bin)
  --gh PATH        check the attestation with this gh, $gh_min_version or newer,
                   which only root can change (default: $host_gh when only
                   root can change it and it is $gh_min_version or newer, else
                   download gh $gh_version and check its SHA-256)
  --reinstall      install also when this version is installed already,
                   or when the installed pullgate has an unknown version
  --verify-with-installed
                   check the attestation with the installed pullgate
                   (pullgate verify-release, which runs the gh above),
                   not with gh directly; for pullgate update
  --check-only     check the SHA-256 and the attestation of the newest
                   release (or of --version), but run and install nothing;
                   for pullgate update
  --sha256 HEX     install only a tarball with this SHA-256; needs
                   --version; for pullgate update
  --forward-only   never install the same or an older version; for
                   pullgate update
  --from-dir DIR   take the tarball, SHA256SUMS and the bundle of the
                   release --version from DIR, a directory that only root
                   can write, and download no release file; needs --version and
                   --verify-with-installed; for pullgate update, which
                   gets the files through its release source
  --config-dir DIR --files A,B
                   before the install, ask the new pullgate whether it
                   reads the configs A and B of DIR, and stop when it
                   refuses one; for pullgate update
  --notes-out FILE with --check-only: after every check passed, write
                   CHANGELOG.md of the checked tarball to FILE (an
                   absolute path); none when it is missing or too big;
                   for pullgate update
  --help           print this help

Before it installs anything, it checks the SHA-256 and the build
attestation of the release, and the version of the new pullgate. It
restarts nothing.

GITHUB_TOKEN (optional): a GitHub token. The script sends it only to the
GitHub API (https://api.github.com/), so the API allows more requests
than the 60 an hour of an IP address with no token. It changes no check.

Exit codes: 0 done or nothing to do, 1 failure, 64 wrong usage.
EOF
}

# say prints a line for the person.
say() {
	printf '%s\n' "$*"
}

# tell prints a line for pullgate update: "@pullgate WORD VALUES". The
# values come from checks of this script (a version, a SHA-256), never
# text from the network as it came.
tell() {
	printf '@pullgate %s\n' "$*"
}

# die prints the last line of a failed run and exits with 1. The old file
# is replaced only in the very last step, so nothing is installed then.
die() {
	printf 'pullgate: %s; nothing was installed (exit 1)\n' "$*" >&2
	exit 1
}

# usage_error prints the usage, and the last line says why the usage is
# wrong. It exits with 64.
usage_error() {
	usage >&2
	printf 'pullgate: %s (exit 64)\n' "$*" >&2
	exit 64
}

# cleanup removes the temporary directory and a new file that was not
# renamed yet. It runs at every exit, also after a failure. It must return
# 0: under set -e, a failed trap would change the exit code.
cleanup() {
	if [ -n "$tmp_target" ]; then
		rm -f "$tmp_target" || :
	fi
	if [ -n "$tmp" ]; then
		rm -rf "$tmp" || :
	fi
	if [ -n "$keep_tmp" ]; then
		rm -rf "$keep_tmp" || :
	fi
	return 0
}

# on_signal ends the script after a signal. Its last line says whether the
# new file was already in place.
on_signal() {
	if [ -n "$renamed" ]; then
		printf 'pullgate: stopped by a signal after the new file was installed as %s; run %s version to check it (exit 1)\n' "$target" "$target" >&2
		exit 1
	fi
	if [ -n "$renaming" ]; then
		printf 'pullgate: stopped by a signal during the rename; the new file may be installed as %s; run %s version to check it (exit 1)\n' "$target" "$target" >&2
		exit 1
	fi
	die "stopped by a signal; run the script again"
}

# check_tools stops early when timeout is not the one of GNU coreutils
# (busybox timeout has no --foreground). Later errors would else point the
# wrong way, for example to an unknown installed version.
check_tools() {
	timeout --foreground 10 true >/dev/null 2>&1 ||
		die "timeout --foreground does not work; install GNU coreutils and run the script again"
}

# clean_env removes the variables that change what the programs of the
# script do in a way that is not safe here, sets LC_ALL=C, and sets uid.
# As root, PATH becomes root_path, so that only the programs of the system
# run. The variables:
#   - TAR_OPTIONS: options for tar, such as --to-command or
#     --checkpoint-action=exec, which run commands as root;
#   - GZIP: options for gzip;
#   - POSIXLY_CORRECT: changes how the GNU programs read their arguments;
#   - CURL_HOME: where curl finds .curlrc (download gives curl -q too);
#   - CURL_CA_BUNDLE, SSL_CERT_FILE, SSL_CERT_DIR: the TLS certificates
#     that curl and gh trust;
#   - SSLKEYLOGFILE: a file that curl writes the TLS keys to;
#   - OPENSSL_CONF, OPENSSL_MODULES, OPENSSL_ENGINES: the config of
#     OpenSSL, which curl reads at its start, and the places of the
#     modules it loads. A config can name any library to load as a
#     provider;
#   - LD_PRELOAD, LD_LIBRARY_PATH, LD_AUDIT, GCONV_PATH: code that each
#     program loads;
#   - LD_DEBUG, LD_DEBUG_OUTPUT, LD_PROFILE, LD_PROFILE_OUTPUT,
#     GLIBC_TUNABLES, MALLOC_TRACE, MALLOC_CHECK_, MALLOC_PERTURB_: files
#     that the loader and libc write as root, and how they work;
#   - HOSTALIASES, RES_OPTIONS, LOCALDOMAIN: how names are looked up;
#   - GODEBUG: how gh, a Go program, works (for example its TLS);
#   - GH_DEBUG, GH_PAGER, PAGER, GH_BROWSER, BROWSER: what gh prints and
#     runs;
#   - CDPATH and IFS: how cd finds a directory and how the shell splits
#     words;
#   - GH_TOKEN, GITHUB_TOKEN, GH_HOST, GH_ENTERPRISE_TOKEN,
#     GITHUB_ENTERPRISE_TOKEN: a token or a host for gh, the new pullgate
#     or any other program. main reads GITHUB_TOKEN before, for the API
#     calls of download only.
# The proxy variables (https_proxy and the others) stay: some hosts need a
# proxy, and TLS and the attestation protect what comes through it.
# Variables that act before the first line runs (for example SHELLOPTS
# when sh is bash) cannot be removed here. To start with a clean
# environment, run: env -i PATH=$root_path sh install.sh
clean_env() {
	unset TAR_OPTIONS GZIP POSIXLY_CORRECT CURL_HOME CURL_CA_BUNDLE SSL_CERT_FILE SSL_CERT_DIR \
		SSLKEYLOGFILE OPENSSL_CONF OPENSSL_MODULES OPENSSL_ENGINES \
		LD_PRELOAD LD_LIBRARY_PATH LD_AUDIT GCONV_PATH \
		LD_DEBUG LD_DEBUG_OUTPUT LD_PROFILE LD_PROFILE_OUTPUT GLIBC_TUNABLES MALLOC_TRACE MALLOC_CHECK_ MALLOC_PERTURB_ \
		HOSTALIASES RES_OPTIONS LOCALDOMAIN GODEBUG GH_DEBUG GH_PAGER PAGER GH_BROWSER BROWSER CDPATH IFS \
		GH_TOKEN GITHUB_TOKEN GH_HOST GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN
	LC_ALL=C
	export LC_ALL
	uid=$(
		PATH=$root_path
		export PATH
		id -u
	) || die "cannot run id -u; check that $root_path has the program id"
	case $uid in
	'' | *[!0-9]*) die "id -u does not print a user ID; check the program id in $root_path" ;;
	esac
	owners=root
	if [ "$uid" = 0 ]; then
		PATH=$root_path
		export PATH
	else
		owners="root or user $uid"
	fi
}

# is_number reports whether $1 is a number of at most 9 digits, without a
# leading zero.
is_number() {
	case $1 in
	0) return 0 ;;
	'' | 0* | *[!0-9]* | ??????????*) return 1 ;;
	esac
	return 0
}

# is_version reports whether $1 is a version X.Y.Z: three numbers, and
# nothing else.
is_version() {
	case $1 in
	*.*.*.* | *[!0-9.]*) return 1 ;;
	*.*.*) ;;
	*) return 1 ;;
	esac
	v_rest=${1#*.}
	is_number "${1%%.*}" && is_number "${v_rest%%.*}" && is_number "${v_rest#*.}"
}

# compare_versions sets cmp to -1, 0 or 1 when the version $1 is older
# than, the same as, or newer than the version $2. Both must pass
# is_version, so each part is a small number.
compare_versions() {
	cmp_a=$1
	cmp_b=$2
	cmp=0
	for _ in 1 2 3; do
		if [ "${cmp_a%%.*}" -lt "${cmp_b%%.*}" ]; then
			cmp=-1
			return 0
		fi
		if [ "${cmp_a%%.*}" -gt "${cmp_b%%.*}" ]; then
			cmp=1
			return 0
		fi
		cmp_a=${cmp_a#*.}
		cmp_b=${cmp_b#*.}
	done
}

# real_dir sets real to the path of the directory $1 without links, . or
# .. in it. The script then uses this path, so a link that someone changes
# later does not matter.
real_dir() {
	real=$(cd -P -- "$1" && pwd -P) || die "cannot find the directory $1; check the path"
}

# check_entry checks that only $owners can change the path $1: its owner
# must be one of them, and group and others must not be able to write to
# it. With $2 "shared", a directory may let them write when it has the
# sticky bit, as /tmp does: then they cannot rename or remove what is not
# theirs in it.
check_entry() {
	ce_stat=$(stat -c '%u %a' "$1") || die "cannot read the owner and the mode of $1; check that it exists and that stat works"
	ce_owner=${ce_stat%% *}
	ce_mode=${ce_stat#* }
	case $ce_owner$ce_mode in
	'' | *[!0-9]*) die "cannot read the owner and the mode of $1; check that stat is GNU stat" ;;
	esac
	if [ "$ce_owner" != 0 ] && [ "$ce_owner" != "$uid" ]; then
		die "$1 is owned by user $ce_owner; it must be owned by $owners (fix it with chown, or use another path)"
	fi
	if [ "$((0$ce_mode & 022))" != 0 ]; then
		if [ "$2" != shared ] || [ ! -d "$1" ] || [ "$((0$ce_mode & 01000))" = 0 ]; then
			die "group or others can write to $1; only $owners may (fix it with chmod go-w, or use another path)"
		fi
	fi
}

# check_tree checks the absolute path $1 as check_entry does, with $2, and
# each directory above it, up to /, as shared. $1 must have no link, . or
# .. in it (real_dir).
check_tree() {
	ct_path=$1
	check_entry "$ct_path" "$2"
	while [ "$ct_path" != / ]; do
		ct_path=${ct_path%/*}
		if [ -z "$ct_path" ]; then
			ct_path=/
		fi
		check_entry "$ct_path" shared
	done
}

# parse_args reads the arguments into want_version, bin_dir, gh and
# reinstall.
parse_args() {
	while [ "$#" -gt 0 ]; do
		case $1 in
		--version)
			if [ "$#" -lt 2 ]; then
				usage_error "--version needs a version, such as 0.2.0"
			fi
			if ! is_version "$2"; then
				usage_error "--version must be X.Y.Z, such as 0.2.0"
			fi
			want_version=$2
			shift 2
			;;
		--bin-dir)
			if [ "$#" -lt 2 ]; then
				usage_error "--bin-dir needs a directory"
			fi
			bin_dir=$2
			shift 2
			;;
		--gh)
			if [ "$#" -lt 2 ]; then
				usage_error "--gh needs the path of gh"
			fi
			gh=$2
			shift 2
			;;
		--reinstall)
			reinstall=1
			shift
			;;
		--check-only)
			check_only=1
			shift
			;;
		--verify-with-installed)
			verify_installed=1
			shift
			;;
		--forward-only)
			forward_only=1
			shift
			;;
		--from-dir)
			if [ "$#" -lt 2 ]; then
				usage_error "--from-dir needs a directory"
			fi
			if [ -z "$2" ]; then
				usage_error "--from-dir needs a directory, not an empty word"
			fi
			from_dir=$2
			shift 2
			;;
		--config-dir)
			if [ "$#" -lt 2 ]; then
				usage_error "--config-dir needs a directory"
			fi
			config_dir=$2
			shift 2
			;;
		--files)
			if [ "$#" -lt 2 ]; then
				usage_error "--files needs the names of the configs, with a comma between them"
			fi
			case $2 in
			'' | *[!a-z0-9.,-]*) usage_error "--files must be names such as listener.toml,config-repo.toml" ;;
			esac
			config_files=$2
			shift 2
			;;
		--notes-out)
			if [ "$#" -lt 2 ]; then
				usage_error "--notes-out needs a file"
			fi
			notes_out=$2
			shift 2
			;;
		--sha256)
			if [ "$#" -lt 2 ]; then
				usage_error "--sha256 needs the SHA-256 of the tarball, 64 hex digits"
			fi
			case $2 in
			*[!0-9a-f]*) usage_error "--sha256 must be 64 hex digits in lower case" ;;
			esac
			if [ "${#2}" -ne 64 ]; then
				usage_error "--sha256 must be 64 hex digits in lower case"
			fi
			pin_sha256=$2
			shift 2
			;;
		--help | -h)
			usage
			exit 0
			;;
		*)
			usage_error "unknown argument: $1"
			;;
		esac
	done
	case $bin_dir in
	/*) ;;
	*) usage_error "--bin-dir must be an absolute path" ;;
	esac
	case $gh in
	'' | /*) ;;
	*) usage_error "--gh must be an absolute path" ;;
	esac
	if [ -n "$pin_sha256" ] && [ -z "$want_version" ]; then
		usage_error "--sha256 needs --version: a SHA-256 belongs to one version"
	fi
	if [ -n "$check_only" ] && [ -n "$pin_sha256" ]; then
		usage_error "--check-only and --sha256 do not go together"
	fi
	if [ -n "$notes_out" ]; then
		case $notes_out in
		/*) ;;
		*) usage_error "--notes-out must be an absolute path" ;;
		esac
		if [ -z "$check_only" ]; then
			usage_error "--notes-out needs --check-only"
		fi
	fi
	if [ -n "$config_dir$config_files" ]; then
		case $config_dir in
		/*) ;;
		*) usage_error "--config-dir must be an absolute path, and --files needs it" ;;
		esac
		if [ -z "$config_files" ] || [ -n "$check_only" ]; then
			usage_error "--config-dir needs --files, and does not go with --check-only: that runs no code of the release"
		fi
	fi
	if [ -n "$forward_only" ] && [ -n "$reinstall" ]; then
		usage_error "--forward-only and --reinstall do not go together"
	fi
	if [ -n "$from_dir" ]; then
		case $from_dir in
		/*) ;;
		*) usage_error "--from-dir must be an absolute path" ;;
		esac
		if [ -z "$want_version" ] || [ -z "$verify_installed" ]; then
			usage_error "--from-dir needs --version and --verify-with-installed: the installed pullgate checks the files of one version"
		fi
	fi
}

# check_platform checks that this is Linux on amd64 or arm64.
check_platform() {
	os=$(uname -s) || die "cannot run uname -s; check that $root_path has the program uname"
	if [ "$os" != Linux ]; then
		die "pullgate runs on Linux only, and this is $os; run this on a Linux host"
	fi
	machine=$(uname -m) || die "cannot run uname -m; check that $root_path has the program uname"
	case $machine in
	x86_64 | amd64)
		arch=amd64
		gh_sha256=$gh_sha256_amd64
		;;
	aarch64 | arm64)
		arch=arm64
		gh_sha256=$gh_sha256_arm64
		;;
	*)
		die "pullgate has releases for amd64 and arm64 only, and this machine is $machine; build it from the source (README.md, section Install)"
		;;
	esac
}

# check_paths checks, before anything is downloaded, the places that the
# script runs programs from and writes to: the bin directory, the old
# file, and the gh of --gh or of the host. The script runs the old file
# and the gh, and as root it must not run a file that another user can
# change. A link as the old file or as the gh is refused: name the file
# itself. A gh of the host that another user can change stops the script:
# that is a broken host, not a reason to use the pinned gh.
check_paths() {
	if [ ! -d "$bin_dir" ]; then
		die "$bin_dir is not a directory; make it, or give another --bin-dir"
	fi
	real_dir "$bin_dir"
	bin_dir=$real
	check_tree "$bin_dir" own
	if [ ! -w "$bin_dir" ]; then
		die "cannot write to $bin_dir; run this as root"
	fi
	target=$bin_dir/pullgate
	if [ -L "$target" ]; then
		die "$target is a link; the script replaces only a file (remove the link, or give another --bin-dir)"
	fi
	if [ -e "$target" ]; then
		if [ ! -f "$target" ]; then
			die "$target is not a file; remove it, or give another --bin-dir"
		fi
		check_entry "$target" own
	elif [ -n "$verify_installed" ]; then
		die "--verify-with-installed needs an installed pullgate, and $target is not there; leave out --verify-with-installed for a first install"
	fi
	if [ -n "$gh" ]; then
		if [ -L "$gh" ] || [ ! -f "$gh" ] || [ ! -x "$gh" ]; then
			die "--gh $gh is not a program file; name the file itself, not a link"
		fi
		gh_named=$gh
		gh_dir=${gh%/*}
		real_dir "${gh_dir:-/}"
		gh=${real%/}/${gh##*/}
		check_tree "$gh" own
	elif [ -e "$host_gh" ] || [ -L "$host_gh" ]; then
		if [ -L "$host_gh" ] || [ ! -f "$host_gh" ]; then
			die "$host_gh is a link or not a file; put the gh program file itself there, or give its path with --gh (for /update: gh in [updates] of /etc/pullgate/listener.toml)"
		fi
		say "Checking the owner and the mode of the host's gh $host_gh and its folders."
		host_gh_dir=${host_gh%/*}
		real_dir "${host_gh_dir:-/}"
		host_gh=${real%/}/${host_gh##*/}
		check_tree "$host_gh" own
		host_gh_found=1
	fi
}

# make_tmp makes the private temporary directory in TMPDIR, or /tmp.
# TMPDIR, and each directory above it, must be safe as check_tree says:
# else another user could swap a checked file in it for another one. The
# new directory itself must have the owner and mode 0700 that mktemp
# gives. The trap of main removes it.
make_tmp() {
	real_dir "${TMPDIR:-/tmp}"
	tmp_parent=$real
	check_tree "$tmp_parent" shared
	tmp=$(mktemp -d "${tmp_parent%/}/pullgate-install.XXXXXXXX") ||
		die "cannot make a temporary directory in $tmp_parent; set TMPDIR to a directory that only root can write, such as /root"
	check_entry "$tmp" own
	tmp_fix="set TMPDIR to a directory that only root can write and where programs can run, such as /root"
	mkdir "$tmp/home" "$tmp/gh" "$tmp/new" || die "cannot make directories in $tmp; check the free space in $tmp_parent"
}

# download gets the URL $1 into the file $2, at most $3 bytes: HTTPS only,
# also after a redirect, with TLS 1.2 or newer, with retries and a time
# limit. An HTTP error is a failure. -q comes first, so curl reads no
# .curlrc.
#
# With a token (api_token, from GITHUB_TOKEN; read_token), only a URL that
# starts with https://api.github.com/ gets the header "Authorization:
# Bearer TOKEN". A token only lifts the rate limit of the API: the
# release, SHA256SUMS and the attestation are checked as without one. The
# header goes to curl through a config on its standard input (--config -),
# never on its command line, which every user of the host can read (ps).
# printf is a builtin of sh (read_token checks it), so it does not show
# the token either. These calls follow a redirect too, but curl 7.83.0 and
# newer never send a header of -H or of a config to another host, or to
# another port, after a redirect (only --location-trusted would; 7.58.0
# fixed the host, 7.83.0 the port), and --proto-redir keeps them on HTTPS;
# read_token refuses an older curl. A release file and gh never get the
# header.
download() {
	case $1 in
	https://api.github.com/*)
		if [ -n "$api_token" ]; then
			printf 'header = "Authorization: Bearer %s"\n' "$api_token" |
				curl -q --config - --proto '=https' --proto-redir '=https' --tlsv1.2 --fail --silent --show-error --location \
					--retry 3 --connect-timeout 30 --max-time 600 --max-filesize "$3" --output "$2" "$1"
			return
		fi
		;;
	esac
	curl -q --proto '=https' --proto-redir '=https' --tlsv1.2 --fail --silent --show-error --location \
		--retry 3 --connect-timeout 30 --max-time 600 --max-filesize "$3" --output "$2" "$1" </dev/null
}

# read_token checks the token that main read from GITHUB_TOKEN into
# api_token. Only the letters A-Z and a-z, the digits, _, . and - may be
# in it, at most 2048 of them: so it cannot break the config line of
# download. A personal token has only letters, digits and _; the token of
# a GitHub Actions job (ghs_) is longer than 255 characters and has dots
# too. printf must be a builtin of the shell, so the
# token is never on the command line of a program. curl must be 7.83.0 or
# newer, so that the header never follows a redirect to another host or
# port. The error never shows the token.
read_token() {
	if [ -z "$api_token" ]; then
		return 0
	fi
	case $api_token in
	*[!A-Za-z0-9_.-]*) die "GITHUB_TOKEN has a character that a GitHub token does not have (only A-Z, a-z, 0-9, _, . and -); set it to a GitHub token, or unset it to ask GitHub with no token" ;;
	esac
	if [ "${#api_token}" -gt 2048 ]; then
		die "GITHUB_TOKEN is longer than 2048 characters, so it is not a GitHub token; set it to a GitHub token, or unset it to ask GitHub with no token"
	fi
	if [ "$(command -v printf)" != printf ]; then
		die "printf is not a builtin of this sh, so GITHUB_TOKEN would be on a command line that every user can see; run the script with dash or bash, or unset GITHUB_TOKEN"
	fi
	curl_line=$(curl -q --version </dev/null) || die "cannot run curl --version; check that curl works"
	curl_version=${curl_line#curl }
	curl_version=${curl_version%%[!0-9.]*}
	if ! is_version "$curl_version"; then
		die "cannot read the version of curl, and an old curl may send GITHUB_TOKEN to another host after a redirect; update curl, or unset GITHUB_TOKEN"
	fi
	compare_versions "$curl_version" 7.83.0
	if [ "$cmp" -lt 0 ]; then
		die "curl $curl_version is older than 7.83.0 and may send GITHUB_TOKEN to another host or port after a redirect; update curl, or unset GITHUB_TOKEN"
	fi
	say "GITHUB_TOKEN is set: the calls to the GitHub API send it, no other call does."
}

# limited runs the program $2 with its arguments, at most $1 seconds.
# --foreground keeps it in the process group of the script, so Ctrl-C and
# a signal to the group reach it.
limited() {
	l_max=$1
	shift
	timeout --foreground -k 10 "$l_max" "$@"
}

# sha256_of sets file_sha256 to the SHA-256 of the file $1, in hex.
sha256_of() {
	file_sha256=$(sha256sum <"$1") || die "cannot compute the SHA-256 of $1; check that sha256sum works"
	file_sha256=${file_sha256%% *}
}

# run_gh runs gh with no login and an empty config: no token and no host
# from the environment, and the home, the config and the XDG directories
# in the temporary directory. It turns off the update notices, the prompts
# and the telemetry of gh.
run_gh() {
	(
		unset GH_TOKEN GITHUB_TOKEN GH_HOST GH_ENTERPRISE_TOKEN GITHUB_ENTERPRISE_TOKEN
		HOME=$tmp/home
		GH_CONFIG_DIR=$tmp/home/.config/gh
		XDG_CONFIG_HOME=$tmp/home/.config
		XDG_CACHE_HOME=$tmp/home/.cache
		XDG_DATA_HOME=$tmp/home/.local/share
		XDG_STATE_HOME=$tmp/home/.local/state
		GH_NO_UPDATE_NOTIFIER=1
		GH_NO_EXTENSION_UPDATE_NOTIFIER=1
		GH_PROMPT_DISABLED=1
		GH_TELEMETRY=false
		export HOME GH_CONFIG_DIR XDG_CONFIG_HOME XDG_CACHE_HOME XDG_DATA_HOME XDG_STATE_HOME \
			GH_NO_UPDATE_NOTIFIER GH_NO_EXTENSION_UPDATE_NOTIFIER GH_PROMPT_DISABLED GH_TELEMETRY
		exec timeout --foreground -k 10 "$gh_max" "$gh" "$@" </dev/null
	)
}

# choose_version sets version: the one of --version, or the newest
# release. It asks the GitHub API for the release, and its tag must be
# vX.Y.Z of that version: the files of the release are found by the tag.
choose_version() {
	if [ -n "$from_dir" ]; then
		# pullgate update found the release through its release source
		# (DESIGN.md section 31): the version is the one it asked for. The
		# notes of the checked tarball say whether it is a security
		# release.
		version=$want_version
		security=normal
		tell version "$version" "$security"
		return 0
	fi
	if [ -n "$want_version" ]; then
		say "Asking GitHub for the release v$want_version of pullgate."
		download "https://api.github.com/repos/$repo/releases/tags/v$want_version" "$tmp/release.json" "$max_small" ||
			die "cannot get the release v$want_version from GitHub; check the version at https://github.com/$repo/releases"
	else
		say "Asking GitHub for the newest release of pullgate."
		download "https://api.github.com/repos/$repo/releases/latest" "$tmp/release.json" "$max_small" ||
			die "cannot ask GitHub for the newest release; check the network, or give --version"
	fi
	tag=$(sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$tmp/release.json") ||
		die "cannot read the answer of GitHub; check that sed works"
	version=${tag#v}
	if [ "v$version" != "$tag" ] || ! is_version "$version"; then
		die "GitHub does not name the release in the form vX.Y.Z; try again later, or give --version X.Y.Z"
	fi
	if [ -n "$want_version" ] && [ "$version" != "$want_version" ]; then
		die "GitHub names the release v$want_version as $tag; check the version at https://github.com/$repo/releases"
	fi
	# A release that fixes a security problem has a section "### Security"
	# in its notes (release-please-config.json). In the JSON text of the
	# answer, the new line before it is the two characters \n.
	security=normal
	if grep -q -F '\n### Security' "$tmp/release.json"; then
		security=security
	fi
	tell version "$version" "$security"
}

# check_installed reads the version of the installed pullgate, and stops
# when there is nothing to do. A build from the source says "pullgate
# dev": its version is unknown, and only --reinstall replaces it. Only the
# text that the installed file prints counts here: the installed file is
# not checked.
check_installed() {
	installed=
	if [ ! -e "$target" ]; then
		say "Installing pullgate $version as $target."
		return 0
	fi
	if [ -x "$target" ]; then
		installed_out=$(limited "$max_run" "$target" version </dev/null 2>/dev/null) || installed_out=
		installed=${installed_out#pullgate }
		if [ "pullgate $installed" != "$installed_out" ] || ! is_version "$installed"; then
			installed=
		fi
	fi
	if [ -z "$installed" ]; then
		if [ -z "$reinstall" ]; then
			die "$target has an unknown version (a build from the source, or it does not run); to replace it with pullgate $version, run this again with --reinstall"
		fi
		say "$target has an unknown version. pullgate $version will replace it, as --reinstall asks."
		return 0
	fi
	compare_versions "$version" "$installed"
	if [ -n "$forward_only" ] && [ "$cmp" != 1 ]; then
		die "$target says that it is pullgate $installed, and $version is not newer; --forward-only installs only a newer version"
	fi
	case $cmp in
	0)
		if [ -z "$reinstall" ]; then
			tell up-to-date "$installed"
			say "$target says that it is pullgate $version already. Nothing to do."
			say "This did not check the installed file. To replace it with a checked copy, run this again with --reinstall."
			exit 0
		fi
		say "Installing pullgate $version again as $target, as --reinstall asks."
		;;
	1)
		say "Updating $target from pullgate $installed to pullgate $version."
		;;
	*)
		# pullgate update looks for a newer release: a binary that became
		# newer meanwhile (installed by hand) is up to date, never offered
		# a downgrade.
		if [ -z "$want_version" ] || { [ -n "$check_only" ] && [ -n "$from_dir" ]; }; then
			tell up-to-date "$installed"
			say "$target says that it is pullgate $installed, which is newer than $version, the newest release. Nothing to do."
			say "This did not check the installed file. To install $version anyway, run this again with --version $version."
			exit 0
		fi
		say "This is a downgrade: replacing pullgate $installed with the older pullgate $version, as --version asks."
		;;
	esac
}

# download_release gets the tarball for this machine, SHA256SUMS and the
# bundle of the build attestation.
download_release() {
	tarball=pullgate_${version}_linux_${arch}.tar.gz
	bundle=pullgate_${version}.sigstore.json
	if [ -n "$from_dir" ]; then
		copy_release
		return 0
	fi
	base=https://github.com/$repo/releases/download/v$version
	say "Downloading $tarball, SHA256SUMS and $bundle."
	download "$base/$tarball" "$tmp/$tarball" "$max_big" || die "cannot download $base/$tarball; check the network and try again"
	download "$base/SHA256SUMS" "$tmp/SHA256SUMS" "$max_small" || die "cannot download $base/SHA256SUMS; check the network and try again"
	download "$base/$bundle" "$tmp/$bundle" "$max_small" || die "cannot download $base/$bundle; check the network and try again"
}

# copy_release takes the three files of the release from --from-dir: a
# directory that only root can write (check_tree), and in it regular
# files, not links, within the size limits of a download. The copies in
# the temporary directory are what the checks below read.
copy_release() {
	if [ ! -d "$from_dir" ] || [ -L "$from_dir" ]; then
		die "--from-dir $from_dir is not a directory. Fix: give the folder that holds the tarball, SHA256SUMS and the bundle of the release"
	fi
	real_dir "$from_dir"
	check_tree "$real" own
	say "Taking $tarball, SHA256SUMS and $bundle from $from_dir."
	for f in "$tarball" SHA256SUMS "$bundle"; do
		if [ -L "$real/$f" ] || [ ! -f "$real/$f" ]; then
			die "$from_dir/$f is not a file; the release source did not get it, so try again later"
		fi
		check_entry "$real/$f" own
		lim=$max_small
		[ "$f" != "$tarball" ] || lim=$max_big
		size=$(wc -c <"$real/$f") || die "cannot read $from_dir/$f. Fix: check that root can read it, then send /update again"
		if [ "$size" -gt "$lim" ]; then
			die "$from_dir/$f is larger than $lim bytes; do not use this release, and report it at https://github.com/$repo/issues"
		fi
		cp "$real/$f" "$tmp/$f" || die "cannot copy $from_dir/$f to $tmp; check the free space"
	done
}

# check_sha256 checks the SHA-256 of the tarball against its own line in
# SHA256SUMS. There must be exactly one such line. It finds a broken
# download early. It proves nothing about who built the file: whoever can
# publish a release can publish its SHA256SUMS too. The attestation proves
# that.
check_sha256() {
	want=
	while read -r line_sum line_name || [ -n "$line_sum" ]; do
		if [ "$line_name" = "$tarball" ] || [ "$line_name" = "*$tarball" ]; then
			if [ -n "$want" ]; then
				die "SHA256SUMS of the release has more than one line for $tarball; do not use this release, and report it at https://github.com/$repo/issues"
			fi
			want=$line_sum
		fi
	done <"$tmp/SHA256SUMS"
	if [ -z "$want" ]; then
		die "SHA256SUMS of the release has no line for $tarball; do not use this release, and report it at https://github.com/$repo/issues"
	fi
	sha256_of "$tmp/$tarball"
	if [ "$file_sha256" != "$want" ]; then
		die "the SHA-256 of $tarball is not the one in SHA256SUMS; the download is broken or changed, try again later"
	fi
	tarball_sha256=$file_sha256
	if [ -n "$pin_sha256" ] && [ "$tarball_sha256" != "$pin_sha256" ]; then
		die "the SHA-256 of $tarball is not the one that was approved; the release was changed after the question, so send /update to ask again"
	fi
}

# read_gh_version sets gh_have to the version of $gh, or to nothing when
# it does not run or prints no version that this script can read. The
# first line of gh --version must be "gh version X.Y.Z", then a space or
# nothing, so a version such as 2.93.0-rc.1 does not count. gh_ran is 1
# when gh ran and exited with 0.
read_gh_version() {
	gh_max=$max_run
	gh_have=
	gh_ran=
	if gh_out=$(run_gh --version); then
		gh_ran=1
		case $gh_out in
		"gh version "*) gh_have=${gh_out#gh version } ;;
		esac
		gh_have=${gh_have%%[[:space:]]*}
		if ! is_version "$gh_have"; then
			gh_have=
		fi
	fi
}

# entry_safe is check_entry that returns 1 instead of stopping the
# script. The kept gh uses it: a kept copy that fails a check is not used,
# and the script downloads the pinned gh instead.
entry_safe() {
	es_stat=$(stat -c '%u %a' "$1" 2>/dev/null) || return 1
	es_owner=${es_stat%% *}
	es_mode=${es_stat#* }
	case $es_owner$es_mode in
	'' | *[!0-9]*) return 1 ;;
	esac
	if [ "$es_owner" != 0 ] && [ "$es_owner" != "$uid" ]; then
		return 1
	fi
	if [ "$((0$es_mode & 022))" != 0 ]; then
		if [ "$2" != shared ] || [ ! -d "$1" ] || [ "$((0$es_mode & 01000))" = 0 ]; then
			return 1
		fi
	fi
	return 0
}

# tree_safe is check_tree that returns 1 instead of stopping the script.
tree_safe() {
	ts_path=$1
	entry_safe "$ts_path" "$2" || return 1
	while [ "$ts_path" != / ]; do
		ts_path=${ts_path%/*}
		if [ -z "$ts_path" ]; then
			ts_path=/
		fi
		entry_safe "$ts_path" shared || return 1
	done
}

# kept_gh_ok reports whether the kept copy of the pinned gh can be used,
# and runs nothing: the folder $gh_keep_dir/$gh_version and its files gh
# and gh.sha256 are not links, only $owners can change them and the
# folders above them, and the SHA-256 of gh is the one recorded in
# gh.sha256 when it was kept. It sets kept_gh to the path of gh, or
# kept_why to the reason why the copy is not used.
kept_gh_ok() {
	kept_gh=
	kept_why=
	if [ ! -d "$gh_keep_dir" ]; then
		kept_why="there is no $gh_keep_dir"
		return 1
	fi
	kept_root=$(cd -P -- "$gh_keep_dir" 2>/dev/null && pwd -P) || {
		kept_why="cannot read $gh_keep_dir"
		return 1
	}
	if [ "$kept_root" != "$gh_keep_dir" ]; then
		kept_why="$gh_keep_dir or a folder above it is a link; pullgate uses only a path with no links"
		return 1
	fi
	kept_dir=$kept_root/$gh_version
	if [ ! -e "$kept_dir" ] && [ ! -L "$kept_dir" ]; then
		kept_why="there is no kept copy in $kept_dir"
		return 1
	fi
	if [ -L "$kept_dir" ] || [ ! -d "$kept_dir" ] || [ -L "$kept_dir/gh" ] || [ ! -f "$kept_dir/gh" ] ||
		[ ! -x "$kept_dir/gh" ] || [ -L "$kept_dir/gh.sha256" ] || [ ! -f "$kept_dir/gh.sha256" ]; then
		kept_why="$kept_dir, its gh or its gh.sha256 is a link or missing, or gh is not a program"
		return 1
	fi
	if ! tree_safe "$kept_dir/gh" own || ! entry_safe "$kept_dir" own || ! entry_safe "$kept_dir/gh.sha256" own; then
		kept_why="a user other than $owners can change $kept_dir/gh or a folder above it"
		return 1
	fi
	# The record is exactly 64 hex digits and a newline, as keep_new_gh
	# writes it, and as pullgate reads it.
	kept_size=$(wc -c <"$kept_dir/gh.sha256") || kept_size=0
	if [ "$((kept_size))" != 65 ]; then
		kept_why="$kept_dir/gh.sha256 holds no SHA-256"
		return 1
	fi
	kept_want=
	if ! IFS= read -r kept_want <"$kept_dir/gh.sha256"; then
		kept_why="$kept_dir/gh.sha256 holds no SHA-256"
		return 1
	fi
	case $kept_want in
	*[!0-9a-f]*) kept_want= ;;
	esac
	if [ "${#kept_want}" != 64 ]; then
		kept_why="$kept_dir/gh.sha256 holds no SHA-256"
		return 1
	fi
	kept_have=$(sha256sum <"$kept_dir/gh") || {
		kept_why="cannot compute the SHA-256 of $kept_dir/gh"
		return 1
	}
	if [ "${kept_have%% *}" != "$kept_want" ]; then
		kept_why="the SHA-256 of $kept_dir/gh is not the one recorded in gh.sha256, so the file changed after it was kept"
		return 1
	fi
	kept_gh=$kept_dir/gh
}

# keep_gh runs at the end of a good run. When this run downloaded the
# pinned gh and checked its SHA-256, it keeps that file as
# $gh_keep_dir/$gh_version/gh (keep_new_gh). Then it removes the kept
# copies of other versions. A failure here is only a warning: the work
# of the run is done, and the next run tries again.
keep_gh() {
	if [ -n "$gh_downloaded" ]; then
		if ! keep_new_gh; then
			say "Warning: the pinned gh is not kept: $keep_why. A recipe check on a host with no good gh fails until it is kept; the check of the next release by /update, or this script, tries again."
		fi
	fi
	remove_old_gh
}

# keep_new_gh writes the checked gh into a new folder in $gh_keep_dir
# and renames that folder to $gh_version, so a half copy is never used.
# A kept copy that failed kept_gh_ok is replaced; it never ran.
keep_new_gh() {
	keep_parent=${gh_keep_dir%/*}
	keep_top=${keep_parent%/*}
	if [ "$(cd -P -- "${keep_top:-/}" 2>/dev/null && pwd -P)" != "${keep_top:-/}" ] || ! tree_safe "${keep_top:-/}" shared; then
		keep_why="${keep_top:-/} is a link, or a user other than $owners can change it or a folder above it"
		return 1
	fi
	for kd in "$keep_parent" "$gh_keep_dir"; do
		if [ -L "$kd" ]; then
			keep_why="$kd is a link; make it a real folder of root"
			return 1
		fi
		if [ ! -d "$kd" ]; then
			if [ -e "$kd" ] || [ -L "$kd" ] || ! mkdir -m 0755 "$kd"; then
				keep_why="cannot make the folder $kd"
				return 1
			fi
		fi
		if ! entry_safe "$kd" own; then
			keep_why="a user other than $owners can change $kd"
			return 1
		fi
	done
	kept_root=$(cd -P -- "$gh_keep_dir" 2>/dev/null && pwd -P) || {
		keep_why="cannot read $gh_keep_dir"
		return 1
	}
	if [ "$kept_root" != "$gh_keep_dir" ]; then
		keep_why="$gh_keep_dir or a folder above it is a link; make it a real folder of root"
		return 1
	fi
	if ! tree_safe "$kept_root" own; then
		keep_why="a user other than $owners can change $kept_root or a folder above it"
		return 1
	fi
	keep_tmp=$(mktemp -d "$kept_root/.new.XXXXXXXX") || {
		keep_why="cannot make a folder in $kept_root; check the free space"
		keep_tmp=
		return 1
	}
	if ! install -m 0755 "$gh" "$keep_tmp/gh"; then
		keep_why="cannot copy gh into $keep_tmp; check the free space"
		return 1
	fi
	keep_sum=$(sha256sum <"$keep_tmp/gh") || {
		keep_why="cannot compute the SHA-256 of $keep_tmp/gh"
		return 1
	}
	keep_sum=${keep_sum%% *}
	if [ "$keep_sum" != "$gh_unpacked_sha256" ]; then
		keep_why="the copy in $keep_tmp is not the file that was unpacked from the checked tarball"
		return 1
	fi
	if ! printf '%s\n' "$keep_sum" >"$keep_tmp/gh.sha256" || ! chmod 0644 "$keep_tmp/gh.sha256" || ! chmod 0755 "$keep_tmp"; then
		keep_why="cannot write $keep_tmp/gh.sha256"
		return 1
	fi
	if [ "$uid" = 0 ] && ! chown 0:0 "$keep_tmp" "$keep_tmp/gh" "$keep_tmp/gh.sha256"; then
		keep_why="cannot make $keep_tmp owned by root"
		return 1
	fi
	sync -- "$keep_tmp/gh" "$keep_tmp/gh.sha256" 2>/dev/null || sync || :
	kept_dir=$kept_root/$gh_version
	if [ -e "$kept_dir" ] || [ -L "$kept_dir" ]; then
		say "Replacing the kept gh in $kept_dir, which is not used: $kept_why."
		keep_old=$(mktemp -d "$kept_root/.old.XXXXXXXX") || {
			keep_why="cannot make a folder in $kept_root"
			return 1
		}
		if ! mv -f -- "$kept_dir" "$keep_old/" || ! rm -rf -- "$keep_old"; then
			keep_why="cannot remove the old $kept_dir"
			return 1
		fi
	fi
	if ! mv -T -- "$keep_tmp" "$kept_dir"; then
		keep_why="cannot rename $keep_tmp to $kept_dir"
		return 1
	fi
	keep_tmp=
	sync -- "$kept_root" 2>/dev/null || sync || :
	say "Kept the pinned gh $gh_version as $kept_dir/gh (SHA-256 $keep_sum)."
}

# remove_old_gh removes the kept copies of other versions of gh, and
# folders that a run that stopped left behind. It runs only at the end of
# a good run, and only when the kept copy of this pin passes
# kept_gh_ok: so a host always keeps one good copy. A pullgate whose own
# pin has no copy uses the newest other one (DESIGN.md section 19).
remove_old_gh() {
	if ! kept_gh_ok; then
		return 0
	fi
	if ! tree_safe "$kept_root" own; then
		return 0
	fi
	for ro in "$kept_root"/* "$kept_root"/.new.* "$kept_root"/.old.*; do
		ro_name=${ro##*/}
		if [ ! -e "$ro" ] && [ ! -L "$ro" ]; then
			continue
		fi
		case $ro_name in
		.new.???????? | .old.????????) ;;
		*)
			if ! is_version "$ro_name" || [ "$ro_name" = "$gh_version" ]; then
				continue
			fi
			;;
		esac
		if rm -rf -- "$ro"; then
			say "Removed $ro: pullgate now uses the pinned gh $gh_version."
		else
			say "Warning: cannot remove $ro; remove it as root."
		fi
	done
}

# get_gh sets gh to the gh that checks the attestation: the one of --gh,
# which check_paths checked; else the gh of the host, which check_paths
# checked, when it is $gh_min_version or newer; else gh $gh_version,
# downloaded and checked against the SHA-256 in this script. It must be
# $gh_min_version or newer. It says which gh it uses, and why.
get_gh() {
	gh_kind="the gh of --gh"
	if [ -z "$gh" ] && [ -n "$host_gh_found" ]; then
		gh=$host_gh
		read_gh_version
		cmp=-1
		if [ -n "$gh_have" ]; then
			compare_versions "$gh_have" "$gh_min_version"
		fi
		if [ "$cmp" != -1 ]; then
			say "Using the host's gh to check the attestation: $gh, gh $gh_have."
			return 0
		fi
		if [ -n "$gh_have" ]; then
			say "The host's gh $host_gh is gh $gh_have, older than $gh_min_version, so the script uses the pinned gh $gh_version."
		else
			say "The host's gh $host_gh prints no version that the script can read, so the script uses the pinned gh $gh_version."
		fi
		gh=
	fi
	# A --gh in the folder of the kept gh is checked as a kept copy: a
	# changed copy never runs, also when it is named.
	case $gh_named in
	"$gh_keep_dir"/*) gh_in_keep=1 ;;
	esac
	case $gh in
	"$gh_keep_dir"/*) gh_in_keep=1 ;;
	esac
	if [ -n "$gh_in_keep" ]; then
		if ! kept_gh_ok || [ "$gh" != "$kept_gh" ] || [ "$gh_named" != "$kept_gh" ]; then
			die "--gh $gh_named is in the folder of the kept pinned gh, but it is not a kept copy that passes its checks${kept_why:+ ($kept_why)}; leave out --gh, or give another gh"
		fi
	fi
	gh_hint=" (check that $gh runs here and is gh $gh_min_version or newer)"
	if [ -z "$gh" ] && kept_gh_ok; then
		gh=$kept_gh
		gh_kind="the kept pinned gh"
		gh_hint=" (as root, remove ${kept_gh%/gh} and run the script again)"
	elif [ -z "$gh" ] && [ -e "$gh_keep_dir/$gh_version" ]; then
		say "Not using the kept gh: $kept_why."
	fi
	if [ -z "$gh" ]; then
		gh_kind="the pinned gh"
		gh_hint=" (if programs cannot run in $tmp_parent, use --gh, or $tmp_fix)"
		gh_downloaded=1
		gh_tarball=gh_${gh_version}_linux_${arch}.tar.gz
		say "Downloading gh $gh_version to check the attestation."
		download "https://github.com/cli/cli/releases/download/v$gh_version/$gh_tarball" "$tmp/$gh_tarball" "$max_big" ||
			die "cannot download $gh_tarball; check the network, or give a gh with --gh"
		sha256_of "$tmp/$gh_tarball"
		if [ "$file_sha256" != "$gh_sha256" ]; then
			die "the SHA-256 of $gh_tarball is not the one in this script; give a gh with --gh"
		fi
		tar --no-same-owner -xzf "$tmp/$gh_tarball" -C "$tmp/gh" "gh_${gh_version}_linux_${arch}/bin/gh" </dev/null ||
			die "cannot take gh out of $gh_tarball; check the free space in $tmp_parent, or give a gh with --gh"
		gh=$tmp/gh/gh_${gh_version}_linux_${arch}/bin/gh
		if [ ! -f "$gh" ] || [ ! -x "$gh" ] || [ -L "$gh" ]; then
			die "$gh_tarball holds no program gh; give a gh with --gh"
		fi
		# The SHA-256 of the file as it came out of the checked tarball,
		# before it runs: keep_new_gh keeps only this file.
		gh_unpacked_sha256=$(sha256sum <"$gh") || die "cannot compute the SHA-256 of $gh; check that sha256sum works"
		gh_unpacked_sha256=${gh_unpacked_sha256%% *}
	fi
	read_gh_version
	if [ -z "$gh_ran" ]; then
		die "cannot run $gh --version$gh_hint"
	fi
	if [ -z "$gh_have" ]; then
		die "cannot tell the version of $gh; it must be gh $gh_min_version or newer (give another gh with --gh, or leave out --gh)"
	fi
	compare_versions "$gh_have" "$gh_min_version"
	if [ "$cmp" = -1 ]; then
		die "$gh is gh $gh_have; it must be gh $gh_min_version or newer (update it, or leave out --gh)"
	fi
	say "Using $gh_kind to check the attestation: $gh, gh $gh_have."
}

# verify_attestation checks the build attestation of the tarball with the
# bundle of the release. It proves that the release workflow of
# code6x/pullgate on main built this exact file, on a runner that GitHub
# hosts. With --bundle, gh needs no login. It gets the trusted root of
# Sigstore online.
verify_attestation() {
	if [ -n "$verify_installed" ]; then
		verify_with_installed
		return 0
	fi
	say "Checking the build attestation of $tarball with gh $gh_have."
	gh_max=$max_verify
	if ! run_gh attestation verify "$tmp/$tarball" --bundle "$tmp/$bundle" \
		--repo "$repo" --cert-identity "$cert_identity" --deny-self-hosted-runners; then
		die "gh attestation verify failed or ran longer than $max_verify seconds, so it is not proven that the release workflow built $tarball; read the output of gh above: after a network error, try again; else do not use this release, and report it at https://github.com/$repo/issues"
	fi
	say "The attestation is valid: the release workflow of $repo on main built this file."
}

# verify_with_installed checks the build attestation of the tarball with
# the installed pullgate: pullgate verify-release runs the verifier
# verify-gh with the policy that is built into it (the release workflow
# of code6x/pullgate on main, the stable ID of the repository, a runner
# that GitHub hosts), and also checks that the signed name of the file is
# $tarball. It hashes the file itself, and refuses it unless the SHA-256
# is the one that check_sha256 found. So an older pullgate checks the
# newer one, and a release never checks itself.
verify_with_installed() {
	say "Checking the build attestation of $tarball with the installed $target (verify-release, gh $gh_have)."
	if ! limited "$max_verify" "$target" verify-release --file "$tmp/$tarball" --bundle "$tmp/$bundle" \
		--sha256 "$tarball_sha256" --gh "$gh" </dev/null; then
		# Also a network error of gh ends here (it gets the trusted keys of
		# Sigstore online): pullgate update must not blame the release alone.
		tell attestation-failed "$version"
		die "$target verify-release refused $tarball or ran longer than $max_verify seconds, so it is not proven that the release workflow built it; read its error above: after a network error, try again; else do not use this release, and report it at https://github.com/$repo/issues"
	fi
	say "The attestation is valid: the release workflow of $repo on main built this file."
}

# check_new_version runs the file $1 with "version". It must print
# "pullgate $version", and nothing else. $2 is added to the error when the
# file does not run.
check_new_version() {
	new_out=$(limited "$max_run" "$1" version </dev/null) || die "the new pullgate does not run, or runs longer than $max_run seconds$2"
	if [ "$new_out" != "pullgate $version" ]; then
		die "the new pullgate does not say that it is pullgate $version; do not use this release, and report it at https://github.com/$repo/issues"
	fi
}

# unpack takes only the file pullgate out of the tarball, and checks its
# version, in the temporary directory. The attestation passed already, so
# only a file that the release workflow built runs here.
unpack() {
	tar --no-same-owner -xzf "$tmp/$tarball" -C "$tmp/new" pullgate </dev/null ||
		die "cannot take pullgate out of $tarball; check the free space in $tmp_parent, or report it at https://github.com/$repo/issues"
	if [ ! -f "$tmp/new/pullgate" ] || [ -L "$tmp/new/pullgate" ]; then
		die "$tarball holds no file pullgate; do not use this release, and report it at https://github.com/$repo/issues"
	fi
	chmod 0700 "$tmp/new/pullgate" || die "cannot make the new pullgate a program; check that chmod works in $tmp_parent"
	# --check-only runs before the owner's tap (pullgate update): no code
	# of the new release runs then. The version is checked on Apply.
	if [ -n "$check_only" ]; then
		return 0
	fi
	check_new_version "$tmp/new/pullgate" " (if programs cannot run in $tmp_parent, $tmp_fix)"
}

# check_configs asks the new pullgate whether it reads the configs of the
# host that the installed one reads (pullgate check-configs, DESIGN.md
# section 15). It must print "ok". "refused: WHY" and anything else stop
# the update, so an update never stops an instance without a word.
check_configs() {
	configs_out=$(limited "$max_run" "$tmp/new/pullgate" check-configs --config-dir "$config_dir" --files "$config_files" </dev/null) ||
		die "pullgate $version could not check the configs of this host; read its error in the output of this run (the journal of pullgate-update.service), and report it at https://github.com/$repo/issues"
	case $configs_out in
	ok) say "pullgate $version reads every config that the installed pullgate reads." ;;
	"refused: "*) die "pullgate $version refuses a config of this host: ${configs_out#refused: }" ;;
	*) die "pullgate $version gave no clear answer about the configs of this host; report it at https://github.com/$repo/issues" ;;
	esac
}

# write_notes writes CHANGELOG.md of the checked tarball to $notes_out.
# It runs only after every check passed, so the text is the one the
# release workflow built. A missing, odd or too big file gives no notes,
# never a failure: the notes are only a help for the owner.
write_notes() {
	rm -f "$notes_out" || :
	mkdir "$tmp/notes" || return 0
	if ! tar --no-same-owner -xzf "$tmp/$tarball" -C "$tmp/notes" CHANGELOG.md </dev/null 2>/dev/null; then
		say "$tarball has no CHANGELOG.md, so the question shows no notes."
		return 0
	fi
	notes=$tmp/notes/CHANGELOG.md
	if [ ! -f "$notes" ] || [ -L "$notes" ]; then
		say "CHANGELOG.md in $tarball is not a regular file, so the question shows no notes."
		return 0
	fi
	if [ "$(head -c "$((max_notes + 1))" "$notes" | wc -c)" -gt "$max_notes" ]; then
		say "CHANGELOG.md in $tarball is bigger than $max_notes bytes, so the question shows no notes."
		return 0
	fi
	if ! head -c "$max_notes" "$notes" >"$notes_out.tmp" || ! mv -f "$notes_out.tmp" "$notes_out"; then
		rm -f "$notes_out.tmp" || :
		say "cannot write $notes_out, so the question shows no notes."
		return 0
	fi
	tell notes "$version"
}

# install_new copies the new pullgate into the directory of the old one,
# under a new name, and checks again that it says it is pullgate
# $version. Then it renames it over the old file. A rename in one
# directory replaces the file in one step: whoever starts pullgate gets
# the old file or the new one, never a part of one.
install_new() {
	tmp_target=$(mktemp "$bin_dir/.pullgate.XXXXXXXX") || die "cannot make a new file in $bin_dir; check the free space and that $bin_dir is not read-only"
	install -m 0755 "$tmp/new/pullgate" "$tmp_target" || die "cannot copy pullgate into $bin_dir; check the free space in $bin_dir"
	if [ "$uid" = 0 ]; then
		chown 0:0 "$tmp_target" || die "cannot make $tmp_target owned by root; check that chown works in $bin_dir"
	fi
	check_new_version "$tmp_target" " (check that programs can run in $bin_dir)"
	# Write the new file to the disk before the rename, so that a power
	# loss cannot leave an empty file under the old name. sync with a file
	# needs coreutils 8.24 or newer; else sync writes all files.
	sync -- "$tmp_target" 2>/dev/null || sync || die "cannot write $tmp_target to the disk; check the disk"
	renaming=1
	mv -f "$tmp_target" "$target" || die "cannot rename the new file to $target; check that $bin_dir is not read-only"
	tmp_target=
	renamed=1
	sync -- "$bin_dir" 2>/dev/null || sync || :
	tell installed "$version" "$tarball_sha256"
}

# print_restart prints what the new file says, and what to restart. It
# restarts nothing.
print_restart() {
	if done_out=$(limited "$max_run" "$target" version </dev/null); then
		say "Done. $target version says: $done_out"
	fi
	say "This script restarts nothing. If this host has a bot, its listener still runs the old version. Restart it:"
	say "  systemctl restart pullgate-listen.service"
	say "Do not do that on a host with no bot (README, \"A host with no bot\")."
	say "The timers (pullgate-run@NAME.timer) and the path units (pullgate-apply@NAME.path, pullgate-check@NAME.path)"
	say "start a new process each time, so they use the new file from their next start."
	say "A run or an apply that is running now ends with the old version. See them with:"
	say "  systemctl list-timers 'pullgate-run@*'"
	say "Compare the units in contrib/systemd of the new version with yours, and"
	say "run systemctl daemon-reload after you change a unit."
}

main() {
	bin_dir=/usr/local/bin
	want_version=
	gh=
	gh_named=
	gh_in_keep=
	host_gh_found=
	reinstall=
	check_only=
	verify_installed=
	forward_only=
	notes_out=
	from_dir=
	config_dir=
	config_files=
	pin_sha256=
	security=normal
	tarball_sha256=
	tmp=
	tmp_target=
	keep_tmp=
	gh_downloaded=
	gh_unpacked_sha256=
	renaming=
	renamed=
	trap cleanup EXIT
	# A signal ends the script through exit, so the EXIT trap runs too.
	trap on_signal HUP INT PIPE TERM

	# The token for the GitHub API, read once and never exported: clean_env
	# removes GITHUB_TOKEN and the other tokens from the environment, so
	# no program of the script gets one (download sends it only to the
	# API).
	# unset first: a variable api_token from the environment would stay
	# exported after the assignment.
	unset api_token
	api_token=${GITHUB_TOKEN-}
	clean_env
	parse_args "$@"
	# An old notes file never counts: only this run, after its checks,
	# writes one.
	if [ -n "$notes_out" ]; then
		rm -f "$notes_out" || die "cannot remove the old $notes_out; check that root can write there"
	fi
	check_platform
	check_tools
	check_paths
	read_token
	make_tmp
	choose_version
	check_installed
	download_release
	get_gh
	# From here on, a failure is a check of this release that failed (or
	# the trusted root of Sigstore could not be fetched).
	tell fetched "$version"
	check_sha256
	verify_attestation
	unpack
	if [ -n "$check_only" ]; then
		if [ -n "$notes_out" ]; then
			write_notes
		fi
		tell checked "$version" "$tarball_sha256" "$security"
		say "Every check of pullgate $version passed. --check-only installs nothing."
		keep_gh
		exit 0
	fi
	if [ -n "$config_dir" ]; then
		check_configs
	fi
	install_new
	keep_gh
	print_restart
}

main "$@"
