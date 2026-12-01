# Creating a Release

## Prerequisites

- All changes committed to the release branch or `main`.
- A semantic version tag, for example `v1.2.3`.
- Repository Actions permission to write releases.

## Test and release gate

GitHub Actions runs `go test ./...` before creating release archives. A release workflow is allowed to proceed to GoReleaser only when the test job succeeds.

Pull requests and pushes to `main` run `go test ./...`, validate `.goreleaser.yaml`, and build snapshot archives without publishing a GitHub release.

## Create and publish a release

```sh
git tag v1.2.3
git push origin v1.2.3
```

Pushing a tag matching `v*` starts `.github/workflows/release.yml`.

GoReleaser creates:

- Linux amd64 and arm64 `.tar.gz` archives
- macOS amd64 and arm64 `.tar.gz` archives
- Windows amd64 and arm64 `.zip` archives
- `checksums.txt`
- GitHub release notes

Windows ARM64 and macOS/Linux arm64 can be removed from `.goreleaser.yaml` if they are not supported targets.

## Archive contents

Each archive contains the executable, documentation, `web/`, and `default-config/`. The executable creates editable OS-specific copies of configuration and resources on first launch; root-level developer `config.yaml` and `resources/` directories are not release defaults.

## First-run behavior

Release archives use OS-specific editable user files. Before tagging or distributing an archive, review [FIRST_RUN.md](FIRST_RUN.md) for detection, copy, override, and subsequent-run behavior.

## Local validation

Install GoReleaser v2, then run:

```sh
goreleaser check
goreleaser release --snapshot --clean
```

Verify the contents of `dist/` before tagging. GoReleaser snapshot builds do not publish a GitHub release.
