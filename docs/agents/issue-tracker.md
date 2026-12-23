# Issue tracker: GitHub

Issues and specs live in GitHub Issues at `vinimdocarmo/quackfs`. Use the `gh` CLI. Before the first issue creation in a session, verify the target with `gh repo view --json nameWithOwner`; if it differs, pass `--repo vinimdocarmo/quackfs` explicitly.

## Conventions

- **Create or publish**: `gh issue create --title "..." --body "..."`. Use a heredoc for multi-line bodies.
- **Read or fetch**: `gh issue view <number> --json number,title,body,labels,comments`.
- **List**: `gh issue list --state open --json number,title,body,labels,comments`. Use `--label` and `--state` to filter.
- **Sub-issues**: `gh api --method POST repos/vinimdocarmo/quackfs/issues/<parent>/sub_issues -F sub_issue_id=<child-db-id>`. If sub-issues are unavailable, put `Part of #<parent>` at the top of the child issue.
- **Blocking**: Use GitHub's native issue dependencies: `gh api --method POST repos/vinimdocarmo/quackfs/issues/<child>/dependencies/blocked_by -F issue_id=<blocker-db-id>`. If dependencies are unavailable, put `Blocked by: #<n>, #<n>` at the top of the blocked issue. A ticket is unblocked when every blocker is closed.
- **Database IDs**: Both POST commands require numeric database IDs. Get one with `gh api repos/vinimdocarmo/quackfs/issues/<number> --jq .id`.
- **Count open blockers**: `gh api repos/vinimdocarmo/quackfs/issues/<number> --jq .issue_dependencies_summary.blocked_by`.
- **Comment**: `gh issue comment <number> --body "..."`.
- **Apply or remove labels**: `gh issue edit <number> --add-label "..."` or `--remove-label "..."`.
- **Close**: Post the explanation with `gh issue comment`, then run `gh issue close <number>`.

## Pull requests as a triage surface

**PRs as a request surface: no.** Set to `yes` to include external PRs in triage.

GitHub shares issue and PR numbers. Resolve a bare `#42` with `gh pr view 42`; if it isn't a PR, use `gh issue view 42`.

When enabled, read PRs with `gh pr view <number>`, `gh pr view <number> --comments`, and `gh pr diff <number>`. List open PRs with `gh api --paginate 'repos/vinimdocarmo/quackfs/pulls?state=open'`, excluding authors whose `author_association` is `OWNER`, `MEMBER`, or `COLLABORATOR`. Use `gh pr comment`, `gh pr edit --add-label` or `--remove-label`, and `gh pr close` for triage actions.

## Wayfinding

- **Map**: Create an issue labeled `wayfinder:map` with Notes, Decisions so far, and Fog sections.
- **Tickets**: Link tickets as sub-issues and label them `wayfinder:<type>` (`research`, `prototype`, `grilling`, or `task`). If sub-issues are unavailable, list tickets in a task list in the map.
- **Next ticket**: List the map's children with `gh api --paginate repos/vinimdocarmo/quackfs/issues/<map>/sub_issues`, or read the task list. Take the first open, unassigned ticket with no open blockers in map order.
- **Claim**: Run `gh issue edit <number> --add-assignee @me` as the session's first write.
- **Resolve**: Comment with the answer, close the ticket, and add a short takeaway with a link under the map's Decisions so far.
