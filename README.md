# box

[![ci](https://github.com/viartemev/box/actions/workflows/ci.yml/badge.svg)](https://github.com/viartemev/box/actions/workflows/ci.yml)
[![license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)
![platform](https://img.shields.io/badge/platform-macOS%20Apple%20Silicon-lightgrey)
![go](https://img.shields.io/badge/go-1.26-00ADD8)

`box` runs a coding agent (Claude Code, Codex, pi or your own) in a separate microVM on your Mac.
The agent works as usual — edits code, runs tests, talks to GitLab, Jira and an LLM — but **there are
no real tokens inside the VM**. Only placeholders are. The real token is substituted by the network
stack on the host, and only for the host that token belongs to.

Why: if the agent catches a prompt injection from a repository, a dependency or a ticket, it cannot
steal the token — the token is not where the agent works.

- 🔐 **No tokens in the VM.** Not in env, not on disk, not in memory. A placeholder sent to a foreign host is blocked.
- 🌐 **Allowlisted network.** Only the hosts of the mode; DNS answers NXDOMAIN for everything else and logs it.
- 📁 **Host closed.** Only the project folder is visible, `.git` is read-only, and after a session you get a report of files that would run on the host.
- 🤖 **Any agent.** Claude Code, Codex and pi out of the box, your own npm agent in two commands.
- 🧩 **Background tasks.** `box task` clones the repo into the VM, does the job and opens a draft MR. Merging stays with a human.
- ⚡ **Fast.** VM start under a second, Go builds no slower than on the host.

## Quick start

You need macOS on Apple Silicon, Go and Docker with buildx. No admin rights.

```sh
git clone https://github.com/viartemev/box.git && cd box
./install.sh                 # microsandbox, CoreDNS, box, then box setup: role, agents, services, tokens
box doctor                   # check that the protection works

cd ~/Projects/service
box ask "how does the payment module work?"   # answer only: folder and services read-only
box                                    # work together with the agent
```

With Homebrew instead — built from your clone, no tap and no release needed:

```sh
bash scripts/brew-local.sh install   # tarball from the working tree → formula → local tap → brew
box setup                            # once: profile, agents, tokens, resolver
box version                          # "установка из пакета (Homebrew)"
```

`brew-local.sh` puts box into the brew prefix (state in `<prefix>/var/box`) and leaves an existing
`install.sh` install in `~/.box` alone — `~/.local/bin` comes first in `PATH`. Do not run `box setup`
from the brew build while the `install.sh` one is in place: it rewrites the resolver's LaunchAgent to
its own path. Remove it again with `bash scripts/brew-local.sh uninstall`; publishing a real tap is in
[PUBLISHING.md](PUBLISHING.md).

Next: [install and first session](docs/getting-started.md) (docs are in Russian).

## How it works

```mermaid
flowchart LR
  subgraph host["Mac, your user"]
    kc[("Keychain<br/>real tokens")]
    box["box"]
    dns["CoreDNS :5353<br/>LaunchAgent"]
    subgraph msb["microsandbox process"]
      net["VM network stack<br/>• host allowlist<br/>• TLS interception<br/>• placeholder → token"]
    end
    subgraph vm["microVM (own kernel)"]
      agent["agent<br/>GITLAB_TOKEN=$MSB_GITLAB_TOKEN"]
      work[("project folder<br/>.git read-only")]
    end
  end
  llm["LLM API"]
  gl["GitLab"]
  jira["Jira"]
  other["any other host"]

  kc -->|"token at session start"| box
  box -->|"starts"| msb
  agent --> net
  agent -. "DNS" .-> dns
  net -->|"with the real token"| llm
  net -->|"with the real token"| gl
  net -->|"with the real token"| jira
  net -. "blocked" .-x other
```

1. Tokens live in the Keychain. Only `box` itself reads them, without asking for a password.
2. `box` starts a microVM through [microsandbox](https://github.com/superradcompany/microsandbox). The real tokens are held by the microsandbox process on the host; inside the VM `GITLAB_TOKEN` contains the placeholder `$MSB_GITLAB_TOKEN`.
3. All VM traffic goes through the microsandbox network stack. It passes only the hosts of the mode, decrypts TLS with its own CA and swaps the placeholder for the token only in allowlisted headers and only for the host that token belongs to.
4. DNS for the VM is served by a local CoreDNS: internal names go to the corporate DNS, allowed public ones to the public resolver, everything else is NXDOMAIN.

Components and the session lifecycle — [architecture](docs/architecture.md). What is and is not
protected — [threat model](docs/security.md).

## Modes

Four modes: the stricter the mode, the less the agent sees.

| Command | What the agent sees | Network | On violation |
| --- | --- | --- | --- |
| `box [folder]` | the folder writable, `.git` read-only | LLM, GitLab, Jira, Go modules | request blocked, logged |
| `box ask "question"` | the folder read-only | LLM; GitLab, Jira, Go modules read-only | request blocked, logged |
| `box task "task"` | nothing from the host: a clone in the VM | LLM, GitLab, Jira, Go modules | sandbox is terminated |
| `box --untrusted [folder]` | the folder read-only | LLM only | sandbox is terminated |

```sh
box --agent codex ~/Projects/service     # Codex with write access to the folder
box --docker                             # Docker inside the VM: compose with Postgres, Kafka
box --dry-run                            # what the agent would get here, without starting
box task -d "fix the flaky test TestOrders" # in the background, repo of the current folder, result: draft MR
```

In detail — [usage](docs/usage.md), all flags — [CLI](docs/cli.md).

## Profiles and the catalog

A profile is a role: which agents and services `box setup` marks by default. Roles and services come
from a catalog: the built-in one lives in `catalog/`, the choice is changed in `box setup`, shown by
`box profile`.

| Profile | Agents | Services |
| --- | --- | --- |
| `dev` — developer | Claude Code, Codex, pi | GitLab, GitHub; PyPI and npm in `box` mode |
| `analyst` — analyst | Claude Code | PyPI in `box` mode |

A company does not fork box: it drops its own catalog over the built-in one — its GitLab, Jira,
Confluence, Grafana, its roles and its DNS.

```sh
box catalog source git@gitlab.example.corp:infra/box-catalog.git   # the company catalog
box catalog update                                                 # update it
box catalog none                                                   # back to the built-in one
```

A file with the same name replaces the built-in one, the rest is added; `box catalog --check <folder>`
validates a catalog without installing it — the gate for a catalog's own CI. How to write one —
[catalog](docs/catalog.md).

Ahead of time: `box setup --profile dev` or `BOX_PROFILE=analyst ./install.sh`.

## Documentation

Docs are in Russian; the English README is the front door.

| | |
| --- | --- |
| **Start** | [Install and first session](docs/getting-started.md) · [Documentation index](docs/README.md) |
| **Guides** | [Modes](docs/usage.md) · [Agents](docs/agents.md) · [Services and tokens](docs/services.md) · [Company catalog](docs/catalog.md) · [Tools](docs/tools.md) · [Machines](docs/machine.md) |
| **Reference** | [CLI](docs/cli.md) · [Configuration](docs/configuration.md) · [Troubleshooting](docs/troubleshooting.md) |
| **Design** | [Architecture](docs/architecture.md) · [Threat model](docs/security.md) |

## Main limitations

- **macOS on Apple Silicon:** microsandbox uses Hypervisor.framework, tokens live in the Keychain. Linux is [experimental](README.ru.md#linux-экспериментально).
- **Code goes to the LLM** by design. `box` protects tokens and the machine, not the code from the model provider.
- **An allowed host is a channel out.** With your account an agent can publish something to an allowed host. Do not give modes extra services.
- **Agent code is untrusted code.** Read the MR before merging and look at the report after a session before running anything on the host.

The full list is in the [threat model](docs/security.md#чего-box-не-гарантирует).

## Contributing

Bugs and ideas go to [issues](https://github.com/viartemev/box/issues); how to build and check a
change is in [CONTRIBUTING.md](CONTRIBUTING.md). Report vulnerabilities privately, not in a public
issue: [SECURITY.md](SECURITY.md). Release, Homebrew and publishing steps — [PUBLISHING.md](PUBLISHING.md).
