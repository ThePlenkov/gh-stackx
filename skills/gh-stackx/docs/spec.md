# Specification

This document describes the behavior of `gh-stackx` in enough detail that another agent or contributor can modify it safely.

## Purpose

`gh-stackx` is a `gh` CLI extension that enables stacked pull requests on repositories that do not have the GitHub Stacked PRs API. It delegates local stack management to `github/gh-stack` and implements the remote workflow (`submit`, `sync`, `merge`) with standard `gh pr` commands.

## Commands

| Command | Implemented by | Behavior |
| --- | --- | --- |
| `init`, `add`, `view`, `up`, `down`, `top`, `bottom`, `trunk`, `checkout` | `github/gh-stack` | Pass through unchanged. |
| `config` | `gh-stackx` | Manage `.gh-stackx.{yaml,yml,json}` config. `config init` creates a local template (refuses if `.gh-stackx.yaml`, `.gh-stackx.yml`, or `.gh-stackx.json` already exists; `config init --force` overwrites the existing file at its own path); `config get/set` read and write individual keys. |
| `submit` | `gh-stackx` | Push the stack, then create or update PRs bottom-up with the correct `--base` and `--head`. Draft by default unless config or `--open` says otherwise. |
| `sync` | `gh-stackx` | Run `gh stack sync`, then ensure every open PR has the correct base via `gh pr edit --base`. |
| `merge` | `gh-stackx` | Merge PRs from top to bottom using `gh pr merge`. Config or flags choose merge method, branch deletion, admin merge, and auto-merge. |
| `version`, `--version`, `-v` | `gh-stackx` | Print `ThePlenkov/gh-stackx <tag>` read from `manifest.yml` (falls back to repo only). |
| `view` (no args) | `github/gh-stack` | Pass through unchanged. |

## Data model

The extension reads stack state from `gh stack view --json` into the following Go structs:

```go
type Stack struct {
    Trunk     string   `json:"trunk"`
    Current   string   `json:"currentBranch"`
    Branches  []Branch `json:"branches"`
}

type Branch struct {
    Name        string `json:"name"`
    Head        string `json:"head"`
    Base        string `json:"base"`
    IsCurrent   bool   `json:"isCurrent"`
    IsMerged    bool   `json:"isMerged"`
    IsQueued    bool   `json:"isQueued"`
    NeedsRebase bool   `json:"needsRebase"`
}

type Config struct {
    Submit SubmitConfig `json:"submit" yaml:"submit"`
    Sync   SyncConfig   `json:"sync" yaml:"sync"`
    Merge  MergeConfig  `json:"merge" yaml:"merge"`
}

type SubmitConfig struct {
    Draft     *bool    `json:"draft,omitempty" yaml:"draft,omitempty"`
    Open      *bool    `json:"open,omitempty" yaml:"open,omitempty"`
    Auto      *bool    `json:"auto,omitempty" yaml:"auto,omitempty"`
    Remote    string   `json:"remote,omitempty" yaml:"remote,omitempty"`
    Labels    []string `json:"labels,omitempty" yaml:"labels,omitempty"`
    Reviewers []string `json:"reviewers,omitempty" yaml:"reviewers,omitempty"`
    Assignees []string `json:"assignees,omitempty" yaml:"assignees,omitempty"`
}

type SyncConfig struct {
    Remote string `json:"remote,omitempty" yaml:"remote,omitempty"`
}

type MergeConfig struct {
    Squash    *bool `json:"squash,omitempty" yaml:"squash,omitempty"`
    Rebase    *bool `json:"rebase,omitempty" yaml:"rebase,omitempty"`
    NoDelete  *bool `json:"no-delete-branch,omitempty" yaml:"no-delete-branch,omitempty"`
    Admin     *bool `json:"admin,omitempty" yaml:"admin,omitempty"`
    AutoMerge *bool `json:"auto,omitempty" yaml:"auto,omitempty"`
}
```

A `Branch.Base` is considered during `sync` and `merge`; the actual PR base is computed by `baseForBranch`, which returns `stack.Trunk` for the bottom layer and the previous branch name for all others.

## Configuration

`gh-stackx` searches for a config file in this order and uses the first one found:

1. `.gh-stackx.{yaml,yml,json}` in the current working directory
2. `~/.config/gh-stackx/config.{yaml,yml,json}`
3. `~/.gh-stackx.{yaml,yml,json}`

`cmdSubmit`, `cmdSync`, and `cmdMerge` load the effective config with `loadConfig` and apply values only for flags the user did not explicitly pass. CLI flags always win over config values. `submit` also appends configured `labels`, `reviewers`, and `assignees` to new `gh pr create` invocations.

## Remote resolution

The extension resolves three pieces of information for every remote operation:

1. **Current repo**: from `gh repo view` (`nameWithOwner`, `url`, `parent`).
2. **Push remote / head repo**: from `git remote get-url --push <remote>`.
3. **Base repo for PRs**: for the bottom branch in a fork, the upstream parent repo; otherwise the current repo.

Remote URLs are parsed by `parseGitRemote`, which supports:

- `https://host/owner/repo.git`
- `git@host:owner/repo.git`
- `host:owner/repo.git`
- bracketed IPv6 hosts in scp-style URLs

The function rejects local paths and Windows drive-letter paths to avoid treating filesystem paths as GitHub remotes.

## PR creation rules

`submit` walks the stack bottom-up. For each branch it first tries to find an existing open PR.

- If an open PR exists and its base is wrong, update it with `gh pr edit --base`.
- If an open PR exists and is already ready, leave it.
- If no open PR exists, create one with `gh pr create` (or the REST API for organization-owned forks).

New PRs are created as drafts unless `--open` is passed.

## PR title and body

For each new PR, `submit` reads the commits between the base and the branch with `git log --format=%s --reverse`.

- If there is one commit, the title is the commit subject and the body contains only the stack table.
- If there are multiple commits, the title is the first subject and the remaining subjects are listed under a `### Commits` section after the stack table.

The body always includes a `## Stack` GFM table that renders the whole stack from top to trunk. Each row shows the PR title, a linked PR number (when known), and the branch name. The PR being edited is bold, and the trunk branch appears at the bottom with no PR number.

## Merge rules

`merge` walks the stack top-down. For each branch it finds the open PR and runs `gh pr merge` with the chosen method (`--merge`, `--squash`, or `--rebase`). It optionally deletes branches and enables auto-merge.

## Error handling

Each subcommand collects per-branch errors and prints a summary. If any branch fails, the process exits with code `1` after attempting every branch.

## Dependencies

Direct dependencies:

- `github.com/cli/go-gh/v2` — `gh` API and command execution.
- `github.com/spf13/pflag` — POSIX-style flags.
- `gopkg.in/yaml.v3` — YAML config file parsing and writing.

Indirect dependencies:

- `github.com/cli/safeexec` — safe command execution.

## CI / CD

- `.github/workflows/ci.yml` runs on pushes and pull requests to `main`: format check, `go vet`, `go test`, and `go build`.
- `.github/workflows/release.yml` runs on `v*` tags and uses `cli/gh-extension-precompile` to build cross-platform binaries and publish a GitHub release.

## Versioning

Releases follow semantic versioning. The `release.yml` workflow is triggered by tags of the form `v*`.

## Security notes

- The extension does not persist credentials; it relies on `gh` authentication.
- It validates owner and repository slugs before using them in API calls.
- It rejects local filesystem paths and Windows drive letters as remotes.
