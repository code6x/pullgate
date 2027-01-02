# Contributing to pullgate

Thank you for your help. pullgate runs as root on other people's hosts, so
the rules for a change are strict. This page is the short form. The full
rules, for people and for AI agents, are in [AGENTS.md](AGENTS.md).

**A security problem?** Do not open a public issue. Read
[SECURITY.md](SECURITY.md).

## Before you start

- For a small fix, open a pull request directly. For a new feature, open an
  [issue](https://github.com/code6x/pullgate/issues) first and wait for an
  answer, so you do not build something that does not fit.
  [docs/architecture.md](docs/architecture.md) says what fits.
- [DESIGN.md](DESIGN.md) and [THREAT-MODEL.md](THREAT-MODEL.md) are the
  rules the code must follow. Read the parts about the code you change.

## Build and test

You need Linux, `git`, a C compiler (for `-race`) and Go, at least the
version in [go.mod](go.mod). Some tests also need `ssh-keygen`, `node`,
and `/usr/bin/python3` with PyYAML. Without them, these tests are skipped.
The lint command needs [golangci-lint](https://golangci-lint.run/) version 2.

```sh
go build ./cmd/pullgate
go test -race ./...
go vet ./...
golangci-lint run --build-tags e2e
go test -race -tags e2e ./test/e2e/...
```

**Run the tests as a normal user, not as root.** They check what other
users may do, so as root some tests skip or fail.

CI runs all of this again. It also tests on Windows, checks the shell
scripts with ShellCheck, and runs the install commands of the README.

### Fuzz tests

The tests with a name that starts with `Fuzz` check a rule with made-up
input, for example that a recipe archive writes nothing outside of its
folder. `go test` runs them only with their start inputs, which is fast. To
look for new inputs, run one test for some minutes:

```sh
go test -run '^$' -fuzz '^FuzzQuestion$' -fuzztime 10m -parallel 4 ./internal/message
```

`grep -rn '^func Fuzz' internal` lists all of them. When you change what a
test checks, run that test for 10 minutes. Say in the pull request how long
it ran, and the plain bugs that it found.

When an input breaks the rule, Go writes it to `testdata/fuzz/` next to the
test, and `go test` runs it from then on. First find out what it breaks:

- **It can be a security problem**, or you are not sure: do not commit the
  input, and do not write about it in an issue or a pull request. Report it
  in private, as [SECURITY.md](SECURITY.md) says.
- **It is a plain bug:** commit the input together with the fix.
- **The test is wrong:** correct the test, and delete the input.

## Send a pull request

- One change in each pull request, on its own branch. Keep it small. If it
  closes an issue, write `Fixes #N` in the text.
- **The title follows
  [Conventional Commits](https://www.conventionalcommits.org/)**, for
  example `fix: refuse an empty branch name`. CI checks it. The title
  becomes the commit message and, for types like `feat` and `fix`, a line of
  the release notes. The types are in
  [docs/releasing.md](docs/releasing.md#pull-request-titles).
- **Add tests**, also for the cases that must be refused. For a bug, start
  with a test that fails without your fix.
- Change the docs in the same pull request.
- **No private data**: no real host names, addresses, tokens, keys or IDs.
  Use `example-host`, `git.example.com` and `192.0.2.0/24`.
- You may use AI tools. You answer for what you send: understand it, run
  it, and keep it small. Say in the pull request which tool wrote a big
  part of it.

## Review

1. On your first pull request, CI can wait until a maintainer starts it.
2. AI agents help with the review. Every change gets a review for
   correctness and a security review
   ([what it checks](.claude/agents/security-reviewer.md)). If your AI tool
   can run the security review, run it before you commit. If not, we run it.
3. You get comments on the pull request. If you do not agree with one, say
   why.
4. When all checks pass and no comment is open, a maintainer merges it as
   one commit. It comes out with the next release.

You get a first answer within 7 days. If you hear nothing by then, write a
comment on the issue or the pull request.

## License

pullgate is under the [Apache License 2.0](LICENSE). What you send is under
the same license (section 5). There is no extra agreement to sign. The pull
request form has one box about the license: tick it when you wrote the
change, or may send it under this license.
