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

## Safety

Run `bash scripts/ci-guard.sh` after every pull. It fails on the signs of the worm that hit Meshly's repository in October and November 2026.

For now the downloads on meshlycloud.com are still built from the team's earlier repository, so CI here builds and tests but releases nothing.
