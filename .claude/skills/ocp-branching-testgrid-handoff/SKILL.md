---
name: ocp-branching-testgrid-handoff
description: "Companion to the ocp-branching skill: the contributor handoff for TestGrid configuration in kubernetes/test-infra, covering discovery, planning, preparation and validation in an authorized fork, branch reuse, handoff to the requester, limits, and task status. Use only when ocp-branching points here during an OCP branching run. It grants no approval and authorizes no write."
---

# OCP Branching: Upstream TestGrid Contributor Handoff

Companion to the [`ocp-branching`](../ocp-branching/SKILL.md) skill. Consult it only when `ocp-branching` points
here, during a branching run with that skill active. It adds detail and grants nothing. Every rule, approval, and gate
in `ocp-branching` still applies, and nothing here authorizes a write on its own: pushing to an authorized fork is a
planned write that needs approval like any other. Do not re-invoke `ocp-branching` from here, and follow a reference to
another companion only when its step applies. If `ocp-branching` is not active, load it once through the normal skill
mechanism and start there.

Phase numbers below refer to the phases of `ocp-branching`. N, the dashboard inventory, and the selected jobs come
from item 8 of the [`ocp-branching-task-checks`](../ocp-branching-task-checks/SKILL.md) companion.

## Scope

TestGrid configuration in kubernetes/test-infra, which the guide's TestGrid task changes, is a contributor handoff. It
is not part of the agent's PR path. You prepare and validate the change. The requester submits it upstream and follows
it through under that repository's public contribution rules (for example, its contributor license agreement, `OWNERS`
review, and testing policy). Only TestGrid configuration in kubernetes/test-infra is a contributor-handoff target.
Never treat an OpenShift repository, or any other repository, as one. Every other repository follows the normal PR,
approval, and tracking rules.

## Workflow

- **Discover (read-only, Phase 3).** Search the target repository for open, merged, and closed PRs and for public
  branches that cover the jobs selected in item 8 of `ocp-branching-task-checks`, and read the current configuration
  on its default branch. Record what each one covers as evidence. Reuse what exists, and do not duplicate it. Record
  each existing PR's state. An open PR stays with its author. A merged PR is evidence, and the task still needs public
  deployment and dashboard results. A closed, unmerged PR is terminal: report it as context, and do not reopen or
  replace it automatically. Partial coverage, or coverage only by a closed, unmerged PR, does not hide the work that
  is still needed. List that remaining work separately.
- **Plan (Phase 4).** For each handoff item, present N, the dashboard inventory, and the selected jobs with their
  evidence, the target repository and base branch, the existing PRs or branches and their coverage, whether a new
  change is needed, the authorized fork and branch that you would push to, or the existing branch that you would reuse
  with its SHA and owner, the planned validation, and the handoff recipient. Pushing to that fork is a planned write
  that needs approval like any other. Report an existing open or merged PR to the requester instead of planning
  another one for the work that it covers, and plan only the remaining work.
- **Prepare (Phase 5).** Only when the plan approved it and no existing open or merged PR, or reusable branch, covers
  the remaining change, prepare that change on the target base branch. Validate it with the repository's real TestGrid
  configuration consumers (for kubernetes/test-infra, the config tests that its `config/testgrids` README names). If a
  required check fails, fix the change within the approved scope and validate it again, or stop and report the
  failure. Never push or hand off a branch whose required check fails, and never skip or weaken a check. If a required
  check cannot run, stop and report the gap. Push only if the requester explicitly accepts that gap, and then mark the
  check as not run in the handoff and the report, and never call the branch validated. Push it to the authorized fork,
  then fetch the branch back and confirm that it resolves to the exact commit that you checked.
- **Reuse an existing branch.** When the approved plan reuses an existing public branch instead, fetch it, record its
  exact SHA, confirm that it is based on, or merges cleanly onto, the current target base branch, and validate that
  commit the same way. Report a stale base or a conflict as a gap or blocker. Do not push to it or rewrite it. Hand it
  off as below, with its owner, only when its required checks pass, or when the requester accepts a gap for a check
  that cannot run, marked as not run. Otherwise, report the failure.
- **Hand off.** Give the requester N and the selected jobs, the repository and branch URL (the authorized fork's, or
  the reused branch's), the exact commit SHA, the target repository and base branch, the diff, the validation results
  and any gaps (for example, a check that you could not run), any existing PR or blocker, and the next action. The
  requester owns the upstream submission and all contributor follow-through.
- **Limits.** In the target repository, do not open, edit, or close a PR, comment on it, request reviews, post
  commands, or trigger CI. Do not push to another author's branch or take over an existing PR. Do not assume or
  require OpenShift's Jira integration or title-key linking there; they are not part of this handoff workflow. Record
  the tracker linkage of handoff PRs and branches as **unsupported** and report it separately. Report an actual
  tracker association only from evidence that you read, and never attempt an upstream title edit or add a manual
  tracker link for them. This does not waive linkage or any approval gate for any other PR.
- **Status.** A handoff does not complete the task. Classify the task with the existing statuses and name the human
  dependency. It is **missing** while its prerequisites are met and the remaining work has no open or merged PR and no
  handoff branch (cite any closed, unmerged PR as context), **blocked** on the requester's upstream submission while
  only the handoff branch exists, and **in progress** while an upstream PR is open, or merged without dashboard
  evidence, with its author as owner. It is **verified** only after the change is merged, deployed to the public
  TestGrid, and the dashboards show results for the selected jobs, and no job in the approved dashboard inventory is
  still waiting for its first public run (item 8 of `ocp-branching-task-checks`).

## Resume

On resume, recheck each contributor handoff item: confirm that the handed-off branch still resolves to its SHA, and
check the state of any upstream PR, read-only. If the branch is gone or points to another commit, report the
discrepancy, and push it again only to the authorized fork and only with approval. Never touch an upstream PR that was
opened from it. Present such a PR as a new candidate. Also recheck that N, the dashboard inventory, and the jobs
selected in item 8 of `ocp-branching-task-checks` are unchanged. If they changed, treat the handoff item as a material
change and ask for reapproval.
