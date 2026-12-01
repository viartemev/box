# Contributing to box

Russian version: [CONTRIBUTING.ru.md](CONTRIBUTING.ru.md).

## The point

`box` is a security tool, so changes here have a few more rules than usual. The important ones are in
[Changes to the protection](#changes-to-the-protection): do not break the principles, do not turn a
mandatory flag into an option, describe every new way out in the threat model.

## Quick start

```sh
./install.sh                             # full install from a clone: box, microsandbox, CoreDNS, images
gofmt -l $(git ls-files '*.go')          # must print nothing
go vet ./... && go test -race ./...
box doctor && ./selftest.sh              # on a Mac, if you touched protection, network, mounts or images
```

Adding a CLI tool (gitleaks, yq, shellcheck…) is one catalog entry and no Go:
[docs/tools.md](docs/tools.md#добавить-инструмент-в-каталог-box-mr).

Branch: `feat/…`, `fix/…`, `refactor/…` or `docs/…`. Commit: `<area>: <what changed>`, lowercase, in
English (code, comments and commits are English; docs are Russian). One pull request — one change, CI
green. User-visible behaviour changed — update `docs/` in the same PR.

## What you need

- macOS on Apple Silicon — to run `box` end to end. Tests and linters run on Linux too (that is what CI does).
- Go 1.26.
- Docker with buildx — for images.
- [shellcheck](https://www.shellcheck.net/) — for shell scripts.
- `jq` and `git` — for tests that run image scripts (hooks, `box-task`): without them those tests are
  skipped, and in CI they fail.

## Build and run

```sh
go build -o /tmp/box ./cmd/box     # fast build to check
/tmp/box doctor

./install.sh                       # full install from a clone: box, microsandbox, CoreDNS, images
```

## Checks

| Command | When |
| --- | --- |
| `gofmt -l $(git ls-files '*.go')` | always, must be empty |
| `go vet ./...` | always |
| `go test ./...` | always (`-race` on a Mac) |
| `box catalog --check catalog` | after editing the built-in catalog |
| `./selftest.sh` | after touching protection, network, mounts or images |
| `shellcheck install.sh selftest.sh agentproxy-test.sh scripts/*.sh` | after editing shell scripts |

CI runs the same set on Linux and on macOS; `.gitlab-ci.yml` is the corporate mirror of
`.github/workflows/ci.yml`.

## How the code is laid out

| Path | What |
| --- | --- |
| `cmd/box/` | the CLI: one file per command, `catalog.go` and `catalogdir.go` read the catalog |
| `internal/sandbox/` | the microVM: build, mounts, network, state |
| `internal/config/` | `box.yaml` and `box.d`: defaults, layering, validation |
| `internal/policy/` | the rules proxy on the host |
| `internal/dns/` | CoreDNS and the Corefile |
| `internal/auth/`, `internal/keychain/` | logins and the token store |
| `catalog/` | the built-in catalog: `company.yaml`, `services/`, `roles/` |
| `docs/` | documentation (Russian), `docs/catalog.md` — writing a company catalog |

## Style

- Comments and messages explain *why*; the code says *what*.
- Errors are lowercase, in Russian for user-facing messages, in English for code comments.
- No new flags "just in case", no legacy shims: remove before adding.
- A dependency is a liability: `go.mod` has one.

## Changes to the protection

- The principles do not bend: no real token inside the VM, the host closed, the network allowlisted.
- A new host or a new way out is described in `docs/security.md` in the same PR, with what it allows.
- A rule that is optional in the config is not protection.

## Bumping pinned versions

Versions and sha256 of microsandbox and CoreDNS live in `internal/deps/deps.lock` and are used by
`install.sh`, `box doctor` and the Homebrew formula (`scripts/formula.sh`). Bump them with
`scripts/bump-deps.sh <version>`, look at the diff, and run `./selftest.sh` — the token substitution is
microsandbox code.

## Documentation

User-visible behaviour changed — `docs/` in the same PR. The English `README.md` and the Russian
`README.ru.md` describe the same thing: keep both true, or change both.

## Vulnerabilities

Not in a public issue: [SECURITY.md](SECURITY.md).
