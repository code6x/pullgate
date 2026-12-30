# Security policy

pullgate runs as root and decides what may change a host. So security
reports are very important to us.

## Report a security problem

Please do **not** open a public issue or pull request for it.

Report it in private on GitHub:

1. Open [Report a vulnerability](https://github.com/code6x/pullgate/security/advisories/new).
   You can also get there from the **Security** tab of this repository,
   with the button **Report a vulnerability**. You need a GitHub account.
2. Say what you found, the version (`pullgate version`) and the operating
   system, how to repeat it, and what an attacker can do with it.
3. Remove every token, key, host name and address of your own setup.

You get an answer within 7 days. Please keep the problem private until a
release with the fix is out.

## What counts

Anything that breaks a promise in
[THREAT-MODEL.md section 4](THREAT-MODEL.md#4-what-pullgate-promises), or
gets around a defense of a threat that the file lists: in
[section 5](THREAT-MODEL.md#5-threats), and from
[Windows](THREAT-MODEL.md#windows) to the end. For example:

- a commit is applied without the approval that the host's config asks
  for, or another commit is applied than the one in the question;
- code from a new commit runs before the approval;
- a commit changes who approves or what runs, without an approved apply;
- another local user, or a user of pullgate without root (the listener or a
  check user), gets root through pullgate (SYSTEM on Windows);
- the bot token, a deploy key or another secret shows in a message, a log
  or an error;
- `install.sh`, `install-macos.sh`, `install.ps1` or `/update` installs a file that is not
  from a real release.

The threat model also says what is left open: under "Left" or "What is
left" in a threat, and in [section 6](THREAT-MODEL.md#6-out-of-scope).
These limits are known. Ideas to make them smaller are welcome as normal
issues. If you are not sure, report it in private.

## Supported versions

Only the [latest release](https://github.com/code6x/pullgate/releases/latest)
gets security fixes. A fix comes in a new release, not as a patch for an
older version.

To get it, update. On Linux, use
[`/update`](README.md#update-pullgate-update), or run `install.sh` by hand
([README](README.md#install-on-linux)). On macOS, use
`/update` or `install-macos.sh` ([README](README.md#update-pullgate-on-a-mac)). On Windows, use
[`install.ps1`](README.md#update-or-remove).

A release that fixes a security problem has a `Security` section in its
notes and in [CHANGELOG.md](CHANGELOG.md).
