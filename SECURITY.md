# Security

Russian version: [SECURITY.ru.md](SECURITY.ru.md).

## The point

`box` exists so that an agent cannot steal tokens or reach the host. If you found a way around that,
tell us before you tell anyone else.

A vulnerability is a broken [guarantee](docs/security.md#гарантии): a token is visible inside the VM,
the VM reaches a host outside the allowlist, code runs on the host without a human acting. Accepted
risks (code goes to the LLM, a token is visible to your own processes through `ps -E`) are not
vulnerabilities: they are listed in the [threat model](docs/security.md#чего-box-не-гарантирует).

## How to report

Use GitHub's private vulnerability reporting on this repository
(**Security → Report a vulnerability**), or write to the maintainer directly. A public issue, a pull
request or a shared chat is not the place for this.

What to include:

- versions: `box version`, `msb --version`, macOS;
- what you managed to do and which guarantee it breaks (see the [threat model](docs/security.md#гарантии));
- reproduction steps — best with a dummy token, as in `selftest.sh`;
- **do not attach real tokens.** If a token could have leaked, revoke it first.

## What counts as a vulnerability

- a real token is visible inside the VM: in env, files, memory, responses;
- a token is substituted for a host it does not belong to, or into a header that is not allowlisted;
- the VM reaches a host outside the allowlist: by IP, through DNS, loopback, the local network;
- a name outside `services` resolves, or a request to it leaves the machine;
- writes to the project's `.git`, escaping the mounted folder, access to `~/.config/box`, `~/.box` or the Keychain;
- a request other than GET, HEAD and git fetch (`POST …/git-upload-pack`) to a service (not the agent's
  LLM) from `box ask` (mode `read_only`), or bypassing a `deny` rule on a path it covers;
- code execution on the host without a human acting;
- another process reading `box` tokens from the Keychain without a password prompt;
- a personal PAT or an admin token passing the agent-account check.

## What is not a vulnerability

Accepted risks are described in the [threat model](docs/security.md#чего-box-не-гарантирует), for
example:

- code goes to the LLM;
- the agent exfiltrates data through an allowed host with its own account;
- a token is visible to your host processes through `ps -E` while a session runs;
- the agent mints a new GitLab token from inside the VM where the profile's rules do not cover it
  (machines, paths the rules do not know about);
- the agent works with the rights of a personal token when `box login` stored a personal one instead
  of an agent account's.

If you found a way to make one of these risks noticeably worse, that is interesting too — tell us.

## Supported versions

There are no releases yet: fixes land on `main`. Update with `box upgrade` (or `git pull && ./install.sh`
in a clone) — with Homebrew, `brew upgrade box`.

## Dependencies

Secret safety rests on [microsandbox](https://github.com/superradcompany/microsandbox). Report a
vulnerability in its secret substitution or network stack both to them and to us: we pin the version
(`internal/deps/deps.lock`) and run `selftest.sh` before every bump.
