# Releases

## Download and run

Download the Linux archive for your architecture and `SHA256SUMS` from the [GitHub Releases page](https://github.com/Ramin-RX7/Switchyard/releases). The archive contains `Switchyard`, the MIT license, and a standalone config that serves a health response on loopback.

```bash
sha256sum --check --ignore-missing SHA256SUMS
mkdir switchyard
tar -xzf switchyard_v0.2.0_linux_amd64.tar.gz -C switchyard
cd switchyard
./Switchyard version
./Switchyard check
./Switchyard
```

Replace the example version and architecture with those of your download. The bundled config responds on `http://127.0.0.1:8091/health` without an upstream service. Run the archive from its extracted directory so the binary picks up the bundled config.

## Build packages locally

On Linux `amd64` or `arm64`, run `make release VERSION=v0.0.0` from the repository root. The target uses Go, Git, Bash, GNU tar, sha256sum, file, and curl. It builds both archives under `dist/`, verifies their contents and architectures, and smoke-tests the native binary. On GitHub's Linux `amd64` runner, the `arm64` binary is cross-built and checked for its architecture.

## Prepare a GitHub release

1. Merge changes with passing CI and review the upgrade notes in [the changelog](../CHANGELOG.md).
2. Run the **Release** workflow manually to rehearse packaging. The workflow produces downloadable test archives marked `v0.0.0`.
3. Create a stable annotated tag such as `v0.2.0` on the intended commit and push that tag. The workflow reruns CI, packages the exact commit, and creates a draft GitHub Release with generated notes.
4. Review the draft notes and assets, add any upgrade instructions, then publish the release.

Rerunning a tagged workflow fills in missing assets on its draft. It leaves an already published release alone.
