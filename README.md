# githosts-utils

`githosts-utils` is a Go library for backing up repositories from major hosting providers. It powers [soba](https://github.com/jonhadfield/soba) and can be embedded in your own tools.

## Features

- Minimal dependencies and portable code
- Supports GitHub, GitLab, Bitbucket, Azure DevOps, Gitea, Codeberg, and Sourcehut
- Clones repositories using `git --mirror` and stores timestamped bundle files
- Works with repositories that use Git's SHA-256 object format (requires a git that supports it)
- **Encryption support**: Optional age-based encryption for bundles, LFS archives, and their manifests
- Optional reference comparison to skip cloning when refs have not changed
- Ability to keep a configurable number of previous bundles
- Optional Git LFS archival alongside each bundle (encrypted when a passphrase is set)
- Pluggable HTTP client and simple logging via the `GITHOSTS_LOG` environment variable

## Installation

```bash
go get github.com/jonhadfield/githosts-utils/v2
```

Requires Go 1.26 or later. SHA-256 object-format repositories need a git build that supports `--object-format=sha256` (Git 2.29+).

## Quick Start

Create a host for the provider you want to back up and call `Backup()` on it. Each provider has its own input struct with the required options. The example below backs up a set of GitHub repositories:

```go
package main

import (
    "log"
    "os"

    "github.com/jonhadfield/githosts-utils/v2"
)

func main() {
    backupDir := "/path/to/backups"

    host, err := githosts.NewGitHubHost(githosts.NewGitHubHostInput{
        Caller:               "example",
        BackupDir:            backupDir,
        Token:                os.Getenv("GITHUB_TOKEN"),
        BackupLFS:            true,
        EncryptionPassphrase: os.Getenv("BUNDLE_PASSPHRASE"), // Optional encryption
    })
    if err != nil {
        log.Fatal(err)
    }

    results := host.Backup()
    failed := false
    for _, r := range results.BackupResults {
        if r.Error != nil {
            log.Printf("%s failed: %v", r.Repo, r.Error)
            failed = true
            continue
        }
        log.Printf("%s: %s", r.Repo, r.Status)
    }
    if results.Error != nil {
        log.Fatal(results.Error)
    }
    if failed {
        os.Exit(1)
    }
}
```

Check both `ProviderBackupResult.Error` and each repository’s `Error`. Authentication and discovery failures can leave `BackupResults` empty. Bitbucket returns all repository results and also reports the first failure in `ProviderBackupResult.Error`.

Bundles are written beneath `<backupDir>/<provider>/<owner>/<repo>/`.

### Backing up multiple organisations

For GitHub, set `Orgs: []string{"*", "extra-org"}` to combine all organisations the token owner belongs to with an explicitly named organisation. Each backup refreshes the complete membership list, including organisations beyond the first 100.

For Azure DevOps, set `Orgs: []string{"first-org", "second-org"}`. Both `Backup()` and `ListOwnRepos(ctx)` include every configured organisation. The PAT must have access to each one. Bundles are stored under `<backupDir>/dev.azure.com/<organisation>/<project>/<repository>/`.

Both providers query each organisation once per run, ignoring duplicate names and differences in case. If discovery fails, `Backup()` returns an error before starting any clones.

### Diff Remote Method

Each host accepts a `DiffRemoteMethod` value of either `"clone"` or `"refs"`:

- `clone` (default) – clone the repository and discard a duplicate bundle after verification
- `refs` – skip the remote clone only if the latest bundle passes its integrity check, its encryption mode matches and its refs match the remote

### Codeberg

Codeberg runs Forgejo, which serves the same `/api/v1` surface as Gitea, so it has its own host rather than reusing the Gitea one. The difference is ownership: the Gitea host discovers repositories through the instance-admin endpoints (`/admin/users` and `/orgs`), which a Codeberg personal access token cannot reach, and whose `/orgs` listing would return every organisation on the instance rather than yours. The Codeberg host uses the token-scoped endpoints (`/user/repos` and `/user/orgs`) instead.

```go
host, err := githosts.NewCodebergHost(githosts.NewCodebergHostInput{
    BackupDir: backupDir,
    Token:     os.Getenv("CODEBERG_TOKEN"),
    Orgs:      []string{"*"}, // "*" expands to every org the token belongs to
})
```

`APIURL` defaults to `https://codeberg.org/api/v1` and can be pointed at any other Forgejo instance. The `"*"` entry expands to every organisation the token belongs to and is combined with any organisations named alongside it, so organisations the token is not a member of can still be backed up. Two further options control the breadth of the backup:

- `SkipUserRepos` – omit `/user/repos`, backing up only the organisations named in `Orgs`
- `LimitUserOwned` – keep only repositories owned by the authenticated user, excluding those they are merely a collaborator on

`/user/repos` already includes repositories owned by your organisations, so repositories reachable both ways are backed up once.

Codeberg is a donation-funded shared host, so this provider defaults to lower concurrency and a longer delay between repositories than the Gitea one. See [Backup concurrency](#backup-concurrency) for the override variables and defaults.

### Sourcehut

Sourcehut has users rather than organisations. The host's `Orgs` field still accepts a list of usernames (with or without a leading `~`); Backup includes each named user's public repositories alongside the token owner's, unless `SkipUserRepos` is set. Private and unlisted repositories are skipped because they cannot be cloned over HTTPS with a personal access token.

### Listing Repositories

Every host also implements `Lister`, for tools that need a provider's repositories without backing them up:

```go
host, err := githosts.NewGitHubHost(githosts.NewGitHubHostInput{Token: os.Getenv("GITHUB_TOKEN")})
if err != nil {
    log.Fatal(err)
}

repos, err := host.ListOrgRepos(ctx, "my-org")
```

| Host | `ListOwnRepos(ctx)` | `ListUserRepos(ctx, user)` | `ListOrgRepos(ctx, org)` | `ListOrgMembers(ctx, org)` |
|---|---|---|---|---|
| GitHub | the token owner's repositories, honouring `LimitUserOwned` | repositories the user owns | the organisation's repositories | member logins (`read:org` shows private members) |
| GitLab | projects at `ProjectMinAccessLevel` or above | the user's personal projects | the group's projects, including subgroups (`org` is the full path) | usernames, including inherited members |
| Bitbucket | repositories in the configured or discovered workspaces | the user's personal workspace (`user` is its workspace ID or UUID) | the workspace's repositories | member UUIDs in braces, which `ListUserRepos` accepts |
| Azure DevOps | every repository across all configured organisations | not supported | every repository in every project of the organisation | users' principal names (needs the Member Entitlement Management read scope) |
| Gitea | every user's repositories, through the admin endpoints `Backup()` uses (needs a site-admin token) | the user's repositories | the organisation's repositories | member logins (non-members see public members only) |
| Codeberg | the token's repositories (`/user/repos`), honouring `LimitUserOwned` | the user's repositories | the organisation's repositories | member logins (non-members see public members only) |
| Sourcehut | the token owner's public repositories (Backup also adds `Orgs` usernames) | the user's repositories the token can see (`~` optional) | not supported | not supported |

Each `Repository` reports `IsFork`, `IsArchived`, `IsEmpty`, `IsPrivate` and `SizeKB`, and carries a `CloneURL` without credentials plus the `Auth` it needs, so a caller can clone with its own git implementation without credentials appearing in URLs. A method a provider cannot support returns an error wrapping `ErrNotSupported`. Where a provider has no such field, the value is false or 0:

- `SizeKB` is 0 for GitLab and Sourcehut, which do not report a size.
- `IsArchived` is always false for Bitbucket, Azure DevOps and Sourcehut, which have no archived state. A disabled Azure DevOps repository cannot be cloned at all, so it is not reported as archived.
- `IsFork` is always false for Sourcehut.
- GitLab internal projects, Gitea and Codeberg internal repositories, and Sourcehut unlisted repositories count as private.

The GitLab, Gitea and Codeberg listers also work without a token, listing only public repositories and returning no `Auth`; their `ListOwnRepos` still needs one. Sourcehut's lister needs a token with git.sr.ht's read-only objects scope, to tell whether a repository is empty.

### Retaining Bundles

Set `BackupsToRetain` to keep the most recent _n_ bundles per repository. Zero disables pruning. Retention removes expired bundles and the manifests and LFS archives that share their repository name, timestamp and encryption mode. Older LFS archives with different timestamps are left alone because the library cannot reliably match them to a bundle.

### Backup verification and storage

Each run stages its mirror in a private temporary directory beside the destination. Git receives HTTPS credentials through a temporary credential helper scoped to the remote host. The library removes the temporary directory on success, failure and skipped backups. A forced process termination can leave temporary files behind.

Before publishing a new bundle, the library restores it to a temporary mirror and runs `git fsck --full`. It publishes the matching manifests and any LFS archive first, then the bundle, and only then removes a replaced backup or applies retention. Allow space for the working mirror and staged files on the backup volume, and a temporary mirror in the system temporary directory.

With `refs`, checking an existing plaintext bundle also requires a local restore. Encrypted bundles with a current manifest use a SHA-256 checksum of the encrypted file instead. A legacy or unreadable manifest triggers a temporary decryption and local restore. A failed integrity check forces a fresh remote backup.

## Encryption

The library supports optional age-based encryption for backup bundles, Git LFS archives, and their associated manifests. When encryption is enabled:

- Bundle files are encrypted and saved with a `.age` extension (e.g., `repo.20240101000000.bundle.age`)
- Bundle manifest files containing metadata and git refs are also encrypted (`.manifest.age`)
- LFS archives are encrypted as `.lfs.tar.gz.age`, with a distinct `.lfs.manifest.age` so they never overwrite bundle manifests
- The system can seamlessly work with both encrypted and unencrypted bundles in the same repository

### Enabling Encryption

A non-empty `EncryptionPassphrase` takes precedence over `BUNDLE_PASSPHRASE`. Leave both empty to create plaintext backups.

1. **Via environment variable**: Set `BUNDLE_PASSPHRASE` to your encryption passphrase
2. **Via host configuration**: Pass the `EncryptionPassphrase` parameter when creating a host

```go
host, err := githosts.NewGitHubHost(githosts.NewGitHubHostInput{
    BackupDir:            backupDir,
    Token:                token,
    EncryptionPassphrase: "your-secure-passphrase",
})
```

### Encryption Behavior

- When encryption is enabled, an identical latest plaintext bundle is replaced only after its encrypted replacement has been published. Its matching LFS archive is encrypted too, even when fetching LFS is disabled.
- Older snapshots keep their existing encryption mode until retention removes them. Enabling encryption does not convert the entire backup history.
- If the passphrase changes, the library can create a new encrypted backup. Keep the old passphrase for older snapshots. The normal retention limit still applies.

## Environment Variables

The library reads the following variables where relevant:

- `GITHOSTS_LOG` – set to `debug` to emit verbose logs
- `GIT_BACKUP_DIR` – used by the tests to determine the backup location
- `BUNDLE_PASSPHRASE` – optional passphrase for encrypting backup bundles

### Backup concurrency

Each host backs up several repositories at once. Lower the concurrent count when memory is tight (each worker clones and writes a bundle); raise the delay when a provider rate-limits aggressive runs. Non-positive or unparsable values keep the default.

| Host | Concurrent repos | Default | Delay between repos (ms) | Default |
|---|---|---|---|---|
| GitHub | `GITHUB_MAX_CONCURRENT` | 10 | `GITHUB_WORKER_DELAY` | 500 |
| GitLab | `GITLAB_MAX_CONCURRENT` | 5 | `GITLAB_WORKER_DELAY` | 500 |
| Bitbucket | `BITBUCKET_MAX_CONCURRENT` | 5 | `BITBUCKET_WORKER_DELAY` | 500 |
| Azure DevOps | `AZURE_DEVOPS_MAX_CONCURRENT` | 10 | `AZURE_DEVOPS_WORKER_DELAY` | 500 |
| Gitea | `GITEA_MAX_CONCURRENT` | 5 | `GITEA_WORKER_DELAY` | 500 |
| Codeberg | `CODEBERG_MAX_CONCURRENT` | 5 | `CODEBERG_WORKER_DELAY` | 1000 |
| Sourcehut | `SOURCEHUT_MAX_CONCURRENT` | 5 | `SOURCEHUT_WORKER_DELAY` | 500 |

Provider-specific tests require credentials through environment variables such as `GITHUB_TOKEN`, `GITLAB_TOKEN`, `BITBUCKET_EMAIL` and `BITBUCKET_API_TOKEN` (or `BITBUCKET_KEY` and `BITBUCKET_SECRET` for OAuth2), `AZURE_DEVOPS_USERNAME`, `AZURE_DEVOPS_PAT`, and `AZURE_DEVOPS_ORGS`, `GITEA_TOKEN` and `GITEA_APIURL`, `CODEBERG_TOKEN`, and `SOURCEHUT_PAT`.

## Running Tests

```bash
export GIT_BACKUP_DIR=$(mktemp -d)
go test ./...
```

Integration tests are skipped unless the corresponding provider credentials are present.

## License

This project is licensed under the MIT License. See [LICENSE](LICENSE) for details.
