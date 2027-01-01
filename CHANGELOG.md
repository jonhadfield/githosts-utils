# Changelog

## Unreleased

### Fixed

- Verify bundle packs by checksum instead of restoring a temporary mirror and running `git fsck --full`, so backup verification no longer exhausts memory on large repositories.

## v2.3.8

### Changed

- Azure DevOps now backs up and lists repositories across all configured organisations. The PAT needs access to each one.

### Fixed

- Follow every page of GitHub organisation memberships and refresh wildcard selections on each backup without changing the caller's configuration.
- Report authentication and access failures during repository discovery on GitLab, Gitea, GitHub and Azure DevOps.
- Collect every Bitbucket backup result and wait for workers to exit, even when a repository fails.

## v2.3.7

### Fixed

- Prune expired bundles and matching manifests and LFS archives by timestamp. Preserve unrelated files.
- Honour `BUNDLE_PASSPHRASE` when the host has no explicit passphrase. Apply encryption changes even when remote refs are unchanged.
- Check bundle restores and encrypted checksums before reuse. Stage matching files together and publish the bundle before retiring its predecessor.

### Security

- Use private, temporary mirrors and keep credentials out of Git URLs and clone errors.

### Docs

- README documents backup verification, credential-free clone URLs, retention matching, and encryption transitions.

## v2.3.6

### Fixed

- SHA-256 backup regression test now asserts `refs/heads/main` after cloning a bundle, so CI does not fail when git leaves `HEAD` unborn.

### Docs

- README notes SHA-256 object-format support and the git version requirement.

## v2.3.5

### Changed

- Bump `filippo.io/age` to v1.4.0 and `gitlab.com/tozd/go/errors` to v0.12.0.

### Tests

- Add regression coverage for cloning and bundling repositories that use the SHA-256 object format, including refs-based skip when remote refs already match.

## v2.3.4

### Fixed

- golangci-lint `wsl_v5` spacing in path validation helpers (no behaviour change).

## v2.3.3

Security fix for [GHSA-fhw3-78h5-85rv](https://github.com/jonhadfield/soba/security/advisories/GHSA-fhw3-78h5-85rv) (affects `githosts-utils` via soba and other consumers).

### Fixed

- **LFS encryption:** When a passphrase is set, LFS archives are now age-encrypted to `.lfs.tar.gz.age` and their metadata to a distinct `.lfs.manifest.age`. Plaintext LFS artifacts are removed only after encryption succeeds. Bundle manifests are no longer at risk of being overwritten by LFS manifests that reuse the same timestamp.
- **Clone argument injection:** `git clone` and `git ls-remote` pass provider-supplied URLs after `--`, so a leading-dash URL cannot be interpreted as a git option (for example `--upload-pack=...`). This matters when the configured provider API endpoint is untrusted or compromised.
- **Backup path traversal:** Provider-supplied `Domain` / `PathWithNameSpace` values are validated (no absolute paths, no `..` segments) and checked for containment under the backup directory before any `RemoveAll` of the working path.

### Docs

- README documents encrypted LFS archives and the `.lfs.manifest(.age)` naming.
