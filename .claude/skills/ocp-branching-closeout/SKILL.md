---
name: ocp-branching-closeout
description: "Companion to the ocp-branching skill: the contents of the verification report (status groups, tracker linkage, contributor handoff, candidate gate, guide drift) and the required closeout that keeps the canonical branching guide current. Use only when ocp-branching points here during an OCP branching run. It grants no approval and authorizes no write."
---

# OCP Branching: Report and Closeout

Companion to the [`ocp-branching`](../ocp-branching/SKILL.md) skill. Consult it only when `ocp-branching` points
here, during a branching run with that skill active. It adds detail and grants nothing. Every rule, approval, and gate
in `ocp-branching` still applies, including the tracker gate and the candidate gate, and nothing here authorizes a
write on its own. Do not re-invoke `ocp-branching` from here, and follow a reference to another companion only when
its step applies. If `ocp-branching` is not active, load it once through the normal skill mechanism and start there.

Phase numbers below refer to the phases of `ocp-branching`. Its Phase 6 defines when a task and the branching work as a
whole are complete. This companion gives the report's contents and the Phase 7 procedure.

## Report contents (Phase 6)

Report every task, with its target, including tasks that were not approved or not executed, in exactly one of these
status groups. For each PR opened under the approved plan that is not verified, also give its review monitoring state
or its handoff. Then report Tracker and Guide drift:

- **Verified:** PR or commit links and validation links.
- **In progress:** link, what remains, and owner.
- **Missing:** the task, its owner (or unknown), and the next action. Cite any closed, unmerged PR as context.
- **Blocked:** blocker and who can clear it.
- **Deferred:** trigger condition and owner. Deferred items do not count as done.
- **Tracker:** its link, and confirmation that every approved link and every new PR, run, and dashboard created under
  the plan is linked to it, or is listed as missing for a human to add. A PR is linked through the tracker key in its
  title. A PR that lacks it is listed with its failed or handed-off title repair, not as a link for a human to add.
  For each PR, report the title result and the association separately (see the linkage states in the
  [`ocp-branching-pr-linkage`](../ocp-branching-pr-linkage/SKILL.md) companion). List each PR whose title is
  linked but whose association is absent or not observable, with which one it is. List separately the candidate PRs
  that were not approved for linking (other than those discarded as invalid or accepted as handoff items), the PRs in
  the title conflict list, and the ones whose linkage is unknown. Do not count any of them as linked. Do not report
  tracker linkage as complete while any of them remain. They do not lower the verification requirement for any task,
  and task verification does not depend on them. If the tracker gate did not pass, report linking and the writes that
  wait on it as blocked, with the reason. Tracker linkage is complete only when every required link exists on the
  tracker and every required PR is linked. An absent or unverified association keeps it incomplete until the
  association is observed or the user resolves the reported discrepancy. For a pre-existing candidate, only the
  candidate gate resolutions apply. Never resolve it with a manual link. Links and title edits listed for a human
  to make do not count. Report the candidates discarded as invalid separately, with any reasons given. They are not
  counted as linked, and they do not keep tracker linkage incomplete.
  Report contributor-handoff PRs and branches separately, with their linkage as unsupported and any association that
  evidence shows. They are not required to be linked, and they do not keep tracker linkage incomplete. A handoff
  candidate that the requester has not yet accepted or discarded stays unresolved under the candidate gate, which
  blocks completion, and does not count toward tracker linkage either way. Also report the status section's state: its
  as-of time and any remaining discrepancies, or a blocked, unapproved, or pending (candidate gate open) update with
  the reason (see the [`ocp-branching-tracker`](../ocp-branching-tracker/SKILL.md) companion).
- **Contributor handoff:** for each item, everything in the Hand off step of the
  [`ocp-branching-testgrid-handoff`](../ocp-branching-testgrid-handoff/SKILL.md) companion (N and selected jobs, the
  branch URL and exact SHA, the target repository and base branch, the diff, the validation results and gaps, any
  existing PR or blocker, and the next action), plus the owner. A handoff is not completion.
- **Candidate gate:** its state when rechecked live, each unresolved candidate with its resolution path (see the
  `ocp-branching-pr-linkage` companion), each candidate discarded as invalid, with the requester's reason if one was
  given, and each candidate accepted as a handoff item.
- **Guide drift:** places where the guide no longer matches the repositories or the work. These are inputs to
  the closeout in Phase 7, together with the closeout's status. In the first report, that status is "Not complete
  (not started)". Reporting drift does not close it.

## Closeout: keep the canonical guide current (Phase 7)

This phase is required before the branching work is declared complete. Start it once the Phase 6 report exists, even
while tasks are still in progress, blocked, or deferred. It does not depend on the completion it gates. Before
declaring completion, re-run the comparison if the inventory or evidence has changed since the last review. Also
recheck tracker linkage, including any docs PR created in this phase, recheck the candidate gate live, and reconcile
the tracker status section. This phase does not waive task verification, required tracker links, or scope approval.

1. **Compare.** Re-read the current canonical guide from upstream `main`. Compare it with the complete inventory and
   evidence across all repositories and branches, including conditional and deferred tasks and the guide drift
   recorded earlier. Look for required tasks that the guide does not list, steps that are stale or incomplete, and
   missing prerequisites. Also look for wrong sequencing and for conditional or deferred triggers (such as GA gates
   or image availability) that the guide does not describe.
2. **Classify.** A difference is a canonical gap when the guide should describe it. That is either a step that
   applies to future branchings, or a release-specific or conditional step that the guide must state. Qualify the
   second kind explicitly with its release or condition. Record other one-off work without changing the guide. Do
   not turn an incidental workaround into a mandatory generic instruction.
3. **Draft.** For each gap, draft the canonical update. State what to do, where (repository, file, and branch),
   and when (sequence or trigger). Include the prerequisites, the validation, and public example PRs where they
   help. Include only public information. Updating these skills or reporting drift does not replace updating the
   canonical guide.
4. **Propose.** Search for existing docs PRs that cover the gaps, including open, merged, and closed PRs. Prefer
   reusing an existing PR. Reusing a PR means tracking it, or adding to it only with its author's consent.
   Otherwise, propose a new PR that references it. Pre-existing PRs follow the selection rules in Phase 4, and
   every link, including a tracker key in a PR title, follows the tracker gate in Phase 5. Present the discovered
   docs scope: the repository, base branch, files, a summary, and the PR to reuse or open. Get explicit approval
   that names this docs scope before any docs write, unless that exact docs PR was already in the approved plan. A
   generic approval does not cover it.
5. **Execute and verify.** Execute the approved docs writes under the Phase 5 rules, including the fresh-state and
   duplicate rechecks and the PR rules. A docs PR opened under the approved plan is new work. Open it only after the
   tracker gate passes, with the verified tracker key in its title from creation (see PRs in Phase 5). A reused
   pre-existing docs PR is a candidate. Link it only through an approved title repair, and only if the user
   selected it (see Phase 4). Track the docs PR to merge. Then read the canonical source on upstream `main` and confirm
   that the approved update is there. An open, in-review, or blocked docs PR does not complete the closeout. Review
   follow-through in Phase 5 applies to a docs PR opened under the plan. A reused pre-existing docs PR stays with its
   author.

Steps 1–4 are read-only. Report exactly one closeout outcome:

- **Complete, updated:** at least one acknowledged canonical gap exists, every acknowledged gap has an approved
  update, and each of those updates is verified in the canonical source on upstream `main`. Cite the merged PR and the
  file for each one. A difference that the user decided is not a canonical gap is recorded as a classification with
  its reason (see Complete, no gaps) and needs no update. If any acknowledged gap lacks an approved update that is
  verified on upstream `main`, the outcome is Not complete.
- **Complete, no gaps:** the full comparison found no canonical gaps. Record this explicitly with the evidence
  compared and each difference judged not to be a gap, with its reason. Do not open a PR. If the user decides
  that a difference is not a canonical gap, record that decision and its reason as a classification, not as an
  unapproved update.
- **Not complete:** list what is missing, its owner (or unknown), and the next action. This applies when coverage
  cannot be verified (for example, because evidence or access is missing), when a docs PR is open or blocked, or
  when the update for an acknowledged gap was not approved. It also applies while any acknowledged gap remains
  without a verified merged update, even when the updates for other gaps are verified.

On resume, recheck the closeout state from live state, including any docs PR and the canonical source on upstream
`main`.
