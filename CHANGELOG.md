# Changelog

## Unreleased

- Added HTTPS termination with an optional HTTP-to-HTTPS redirect listener.
- Added JSONC config support, config preflight with `switchyard check`, and upstream path rewriting.
- Added `switchyard version` and automated Linux release packaging.
- Fixed expired in-memory rate-limit entries and bundled a static file for the sample config.

### Upgrade notes

- Source builds and SDK consumers require Go 1.26 or newer. The preferred toolchain is Go 1.27.5.
- Config validation now rejects unknown fields. Correct misspellings or remove unused fields before upgrading.
- The checkout's sample config uses a static root relative to the repository. Run it from the repository root.

## v0.1.0

Initial tagged release.
