# Meshly agent

This repository holds what runs on the machines people share with Meshly:

- `cmd/agent` and `internal/agent`: the agent. It joins a machine to the platform, runs apps in Podman, VPSs and Edorax's labs as Firecracker microVMs (`internal/microvm`, `internal/nbd`), and keeps the owner first.
- `cmd/meshly`: the `meshly` CLI. On a Linux server it joins the machine and manages the agent as a systemd service (`meshly join`, `meshly limits`, `meshly labs`). On any computer it logs people in to their VPSs (`meshly login`, `meshly ssh`). Run `meshly help` for every command.
- `cmd/meshly-desktop`: the Meshly app for Windows laptops (the agent runs in WSL) and Macs with Apple chips (the agent runs in a Lima VM).
- `cmd/labguest`: the guest agent inside each lab microVM.
- `packaging/agent`: the install, start, stop and update scripts the app and the CLI use.
- `scripts/`: the builds of what providers download (`package-provider.sh`, `build-desktop.sh`), the lab tools (`labs-tools.sh`) and the lab kernel (`labs-kernel/`).

Meshly is a DevWeekends project, open source under the MIT license. Its code lives in four repositories, each with its full history:

| Repository | What is in it |
| --- | --- |
| [meshly-control-plane](https://github.com/devweekends/meshly-control-plane) | the API, the database, the scheduler, the Labs API, the VPS gateway, the contracts and the docs |
| [meshly-agent](https://github.com/devweekends/meshly-agent) (this one) | what runs on shared machines |
| [meshly-frontend](https://github.com/devweekends/meshly-frontend) | the dashboard and landing page |
| [meshly-sdk](https://github.com/devweekends/meshly-sdk) | the JavaScript SDK for the Labs API |

The agent and the control plane share the protocol, the tunnel, the lab guest agent, VPS disks and WireGuard keys. Those packages live in the control plane's `pkg/`, and this module imports them from there (see `go.mod`). How the agent and the control plane talk is in the control plane's [contracts/agent-protocol.md](https://github.com/devweekends/meshly-control-plane/blob/main/contracts/agent-protocol.md).

## Build and test

Go 1.26 or later:

```bash
go build ./...
go test ./...
```

Most of the agent's tests need Linux. The CLI and the desktop app build for Linux, Windows and macOS (see `.github/workflows/ci.yml` for every target).

To change a shared package and the agent together, point this module at a local checkout of the control plane while you work:

```bash
go mod edit -replace github.com/devweekends/meshly-control-plane=../meshly-control-plane
```

Drop the replace before you commit, and require the control plane's new commit instead.

## Versions and releases

The agent, the `meshly` CLI and the desktop app carry one version, from `internal/version`. Versions are semantic ([semver.org](https://semver.org)), `vMAJOR.MINOR.PATCH`:

- **Patch** (v0.1.0 to v0.1.1): fixes only.
- **Minor** (v0.1.1 to v0.2.0): new features that keep working with what came before.
- **Major**: a change that breaks what people, scripts or older agents rely on. Under v1.0.0 the first number stays 0, and a minor release may still break things; its notes say so.

To release:

1. Merge to `main` and check CI. If the gateway or `pkg/` changed in meshly-control-plane, update it in `go.mod` too: the gateway is built from there, and the release stops if it is behind.
2. Tag it with `git tag -a v0.1.0 -m "v0.1.0"`, then `git push origin v0.1.0`.
3. CI tests the tag, builds every file with `scripts/package-provider.sh`, and publishes the GitHub release. Edit its notes to say what changed.
4. meshly-control-plane notices the release and puts it on meshlycloud.com by itself (its decision 0074). Laptops then update themselves, so tag only what may reach everyone.

Any other build is stamped from `VERSION`, or from `git describe` when `VERSION` is unset (`scripts/package-provider.sh`, `scripts/build-desktop.sh`). A build that isn't stamped says `dev` and the commit it came from.

Where it shows:

- `meshly version` prints the CLI's version.
- `meshly status` prints the agent's version and the CLI's.
- `meshly-agent -version` prints the agent's, and the agent logs it when it starts.
- The agent's local API has it as `version` in `GET /local/status`.
- The desktop app shows its own version and the agent's under Settings, Updates.
- Since v0.1.1 the agent sends it with each sync (`agent_version`), and the dashboard shows each machine's version. A machine older than the release the platform hands out shows "Update to vX" (the control plane's decision 0057). The release build writes `dist/download/VERSION` for that, only for a clean release tag.

An agent from before versions sends no `version`, and the CLI and the app call it "older than v0.1.0". The control plane's decision 0056 says why versions came in.

To update:

- **A Linux server:** `sudo meshly update`. It downloads the agent and the CLI from the platform the server joined, keeps the old ones as `.old`, restarts the agent, and puts the old agent back if the new one doesn't answer within a minute. The settings and identity stay, and the machine's apps run on: the new agent takes them over. The lab tools change only with `--labs`, because new ones make the server prepare each lab again. A CLI older than v0.1.1 has no `update`: download the new CLI first (the dashboard's notice gives the command).
- **A Windows or Mac laptop:** from v0.2.0 the Meshly app updates itself: it checks a minute after it opens and every 6 hours, downloads a newer release in the background, checks its SHA-256, and offers **Restart to update** (or puts it in place the next time it opens). The agent it brings follows. Meshly v0.1.1 and older have no updater: download the app again and open it once; it keeps its settings. The control plane's decision 0060 says how. Release builds put `VERSION` inside Meshly.zip too (`Meshly/VERSION`), which is what the server offers apps.

## Safety

Run `bash scripts/ci-guard.sh` after every pull. It fails on the signs of the worm that hit Meshly's repository in October and November 2026.

The downloads on meshlycloud.com are the files of a release here. A merge to `main` is built and tested, and reaches nobody until a release is tagged.
