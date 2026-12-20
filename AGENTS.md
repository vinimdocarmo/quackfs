# QuackFS

- Before the first build or test, start that worktree's container with `TMPDIR="$(mktemp -d)" devcontainer up --workspace-folder .`. See [README.md](README.md#terminal-or-coding-agent) if the CLI is missing.
- Run `devcontainer exec --workspace-folder . make test` with the FUSE test enabled.
