# Install & update guide

This page is the exhaustive install/update reference for semidx. The
[README](../README.md#install) is the short version.

## Availability (roll-out)

Channels go live in phases. Until a channel is marked **live**, use the
universal installers or `go install`.

| Channel | Status | Notes |
|---|---|---|
| GitHub Releases (binaries) | **live** | `semidx` × 6 platforms + checksums |
| GHCR (`ghcr.io/lgldsilva/semidx`) | **live** | Public Docker image (`latest` + version tags) |
| `install.sh` (Unix) | live | SHA-256 verified |
| `install.ps1` (Windows) | live | SHA-256 verified |
| `go install` | live | needs Go 1.27.4+ |
| Homebrew | seeded | tap [`lgldsilva/homebrew-tap`](https://github.com/lgldsilva/homebrew-tap) has `semidx` 0.44.9; needs clean macOS/Linux smoke before **live** |
| Scoop | seeded | bucket [`lgldsilva/scoop-bucket`](https://github.com/lgldsilva/scoop-bucket) has `semidx` 0.44.9; needs clean Windows smoke before **live** |
| winget | pending | PR to `microsoft/winget-pkgs` |
| Chocolatey | pending | package review |
| AUR (`yay` / `paru`) | prepared | verified PKGBUILD template; requires AUR maintainer publication |
| Snap | prepared | verified classic-confinement manifest; requires Snap Store registration/review |
| Flatpak | not supported | CLI/server needs arbitrary host repositories; a broad sandbox exception is not an acceptable Flathub package |

"Seeded" means the tap/bucket repository exists with a package for the current
release, but the channel is **not** advertised as installable until a
clean-machine install + update smoke test passes. Track progress in
[Packaging status #16](https://github.com/lgldsilva/semidx/issues/16).

## Universal installers

### Unix — `install.sh`

```sh
curl -fsSL https://raw.githubusercontent.com/lgldsilva/semidx/main/install.sh | sh
```

| Flag | Meaning |
|---|---|
| `--version vX.Y.Z` | install a specific tag |
| `--os linux\|darwin\|windows` | download only (no install) |
| `--arch amd64\|arm64` | download only (no install) |
| `--dest DIR` | write archive(s) to DIR |
| `--all` | download every artifact + checksums |
| `--bin-dir DIR` | install binary to DIR (default `~/.local/bin`) |

Env overrides: `SEMIDX_API`, `SEMIDX_DOWNLOAD_BASE`, `SEMIDX_BIN_DIR`,
`SEMIDX_INSECURE=1`, `CURL=…`.

### Windows — `install.ps1`

```powershell
irm https://raw.githubusercontent.com/lgldsilva/semidx/main/install.ps1 | iex
```

| Parameter | Meaning |
|---|---|
| `-Version vX.Y.Z` | install a specific tag |
| `-Destination DIR` | write archive(s) to DIR |
| `-All` | download every artifact + checksums |
| `-NoInstall` | download only |

Default install path: `%LOCALAPPDATA%\semidx\bin\` (added to the user PATH).

Env overrides: `$env:SEMIDX_API`, `$env:SEMIDX_DOWNLOAD_BASE`, `$env:SEMIDX_BIN_DIR`.

## Package managers

Homebrew and Scoop taps are **seeded** (repos + package for v0.44.9) but not
marked live yet — no clean-machine smoke test has passed, and GoReleaser does
not auto-publish to them until `TAP_GITHUB_TOKEN` is configured. AUR, Snap,
winget and Chocolatey have checksum-verified source templates under
`packaging/`, but are not yet published: their stores require a maintainer
account and review. `yay` is an AUR client, so it becomes available when the
AUR package is published. Flatpak is intentionally unsupported for the headless
CLI/server; details and the security rationale are in
[`packaging/README.md`](../packaging/README.md).

When a release is created from a `v*` tag, GitHub Releases also receives an
`semidx-vX.Y.Z-package-manifests.tar.gz` bundle plus its SHA-256 file. It
contains the rendered AUR, Snap, winget and Chocolatey inputs for that exact
release; maintainers must still publish them through the respective account
and review flow.

Until a channel is **live**, use the universal installers, GitHub Releases,
GHCR or `go install`.

### Docker / GHCR

```sh
docker pull ghcr.io/lgldsilva/semidx:latest
docker pull ghcr.io/lgldsilva/semidx:v0.44.9
```

Reference compose files live under `deploy/`.

### Release candidates (`-rc`)

Use RCs to validate a branch/PR without promoting `:latest` or a stable GitHub
Release.

| Goal | How |
|---|---|
| Downloadable CI artifacts only | Actions → **rc** workflow → Run workflow (leave `version` empty, or set `0.48.0-rc.1` with publish off). On a PR, add the `rc` label to build a snapshot artifact. |
| Published GitHub **prerelease** + GHCR `vX.Y.Z-rc.N` | After `rc.yml` is on `main`: Actions → **rc** → `version=0.48.0-rc.1` + `publish_prerelease=true`, **or** push tag `v0.48.0-rc.1` |
| Stable release | leave to `autotag` / push `vX.Y.Z` (no hyphen) |

```sh
# After publishing an RC prerelease:
curl -fsSL https://raw.githubusercontent.com/lgldsilva/semidx/main/install.sh \
  | sh -s -- --version v0.48.0-rc.1

docker pull ghcr.io/lgldsilva/semidx:v0.48.0-rc.1
# note: RCs never move :latest
```

`release.yml` treats any `v*` tag containing `-` as a prerelease (GoReleaser
`prerelease: auto`). Homebrew/Scoop/AUR/Snap packaging stays on stable tags.

### Go

```sh
go install github.com/lgldsilva/semidx/cmd/semidx@latest
go install github.com/lgldsilva/semidx/cmd/chatrag@latest
```

## Updating

| How you installed | How to update |
|---|---|
| `install.sh` / `install.ps1` | `semidx upgrade` (or re-run the installer) |
| Docker | pull a newer tag |
| `go install` | re-run with `@latest` |

`semidx upgrade --check` reports whether a newer release exists without
installing. If the binary was installed by a package manager, `semidx upgrade`
detects that and refuses to overwrite it — use the package manager instead.

## Private / self-hosted release mirrors

```sh
export SEMIDX_API=https://gitea.example.com/api/v1/repos/owner/semidx
export SEMIDX_DOWNLOAD_BASE=https://gitea.example.com/owner/semidx/releases/download
export SEMIDX_UPDATE_API=$SEMIDX_API
export SEMIDX_UPDATE_URL=$SEMIDX_DOWNLOAD_BASE
export SEMIDX_UPDATE_TOKEN=…   # optional
```

## Verify

```sh
semidx version
semidx --help
```

Checksums for every release artifact are published as `checksums.txt` next to
the archives on the GitHub Release.
