# QuackFS

- Before the first build or test, start that worktree's container with `TMPDIR="$(mktemp -d)" devcontainer up --workspace-folder .`. See [README.md](README.md#terminal-or-coding-agent) if the CLI is missing.
- Run `devcontainer exec --workspace-folder . make test` with the FUSE test enabled.
- Each issue branch lives in a sibling worktree (`~/dev/quackfs-issue-<N>`); locate a branch's tree with `git worktree list` before reading or editing it.

## Agent skills

### Issue tracker

Issues and specs are tracked in GitHub Issues at `vinimdocarmo/quackfs`. See `docs/agents/issue-tracker.md`.

### Triage labels

Triage uses the five default state labels. See `docs/agents/triage-labels.md`.

### Domain docs

QuackFS uses a single-context layout. Before exploring the codebase, see `docs/agents/domain.md`.
