---
name: ocp-branching-tracker
description: "Companion to the ocp-branching skill: establishing the release tracker (reuse, approved creation with the groomed label, read-back), linking approved artifacts, and reconciling the tracker's status section with live evidence. Use only when ocp-branching points here during an OCP branching run. It grants no approval and authorizes no write."
---

# OCP Branching: Tracker

Companion to the [`ocp-branching`](../ocp-branching/SKILL.md) skill. Consult it only when `ocp-branching` points
here, during a branching run with that skill active. It adds detail and grants nothing. Every rule, approval, and gate
in `ocp-branching` still applies, including the read-only phases, the stop for explicit confirmation, the tracker
gate, and the candidate gate, and nothing here authorizes a write on its own. Do not re-invoke `ocp-branching` from
here, and follow a reference to another companion only when its step applies. If `ocp-branching` is not active, load
it once through the normal skill mechanism and start there.

Phase numbers below refer to the phases of `ocp-branching`. Its Phase 2 finds or disambiguates the tracker, and its
Phase 5 tracker gate decides when any write other than establishing the tracker may happen.

## Establish the tracker (Phase 5)

Reuse the tracker chosen in Phase 2 after re-reading it live and confirming its issue key and that it belongs to this
release. If reopening it was approved, also confirm that it is open. Create a new one only if creating it was
approved. In that case, repeat the duplicate search immediately before creating:

- **Approved replacement of a closed tracker:** proceed only if the closed tracker with the issue key that the
  user approved replacing is still closed and is the only candidate. If it is missing, its state changed or
  cannot be read, or another candidate appears, stop and ask.
- **Any other approved creation:** proceed only if the search finds no candidate. Otherwise, stop and ask.

If the search allows you to proceed, create exactly one. Include the lowercase `groomed` label in the create request
itself, so that the new tracker does not appear in a "Not Groomed" filter. Do not include any link in the create
request. Read the new tracker back by its issue key, and confirm that it belongs to this release and carries the
`groomed` label. If the create request rejects the label, stop and ask, and do not retry without it. If the
read-back lacks the label, report it to the user. Do not add it in a separate write, and do not create another
tracker. A missing label does not undo the verification of the tracker's issue key. The label is part of creating a
new tracker. It is not a later label repair, and it does not authorize adding or changing labels on an existing
tracker.

## Tracker links (Phase 5)

Once the tracker gate passes, link the tracker to the following, whether you created it or it already existed:

- the approved existing Jira issues and CI artifacts
- every new PR, run, and dashboard created under the plan
- only the pre-existing PRs that the user selected

Link a PR only through the verified tracker key in its title (see the Rules of `ocp-branching`). Do not add a manual
tracker link for a PR. For the other items, re-read the tracker's links before each link and check whether the link
already exists. A newly found candidate PR is not linked until the user selects it. Use Jira issue links for Jira
items and web links for CI artifacts and dashboards, as the project and your access allow. If you lack permission,
list the missing links for a human to add. Do not work around access rules, and do not remove existing tracker links.

## Tracker reconciliation

The Jira tracker is the authoritative shared record of the branching work's status and decisions. It is not
evidence. Task status still comes from live GitHub, branches, and CI, and the canonical guide keeps its authority.
The status section is not the approved plan either. Never derive approval or task status from it.

- **Compare (read-only).** During Phases 3–4 and on resume, compare the live tracker, its status section, and its
  links with the full evidence inventory. Identify stale, missing, and conflicting entries. In the Phase 4 plan,
  propose the tracker updates, including checkpoint updates to the agreed status section as one class of write.
  Name where that section lives, and reuse an existing checklist on the tracker instead of adding a second one.
  Any other tracker write needs its own approval. If the class is not approved, report reconciliation as not
  approved. The branching work then cannot be declared complete.
- **Status section.** Once the tracker gate in Phase 5 and the candidate gate pass, keep one clearly identified
  current status section on the tracker. It records the as-of time and the release and branch scope. For each task, it
  records the target, the status (including in progress, missing, blocked, and deferred), the owner or unknown, the
  blocker or trigger, the next action, the validation evidence, the link state (for PRs: linked, title linked with the
  association not verified, incomplete, not linked, unknown, or unsupported for a contributor handoff), and, for PRs
  opened under the plan, the review monitoring state or handoff. It also records the candidate gate state, each
  candidate discarded as invalid with its reason if one was given, each candidate accepted as a handoff item, and the
  Phase 7 closeout status. Record a task whose evidence you could not check as blocked, with the access needed, not as
  its last known status. The as-of time is the time of the evidence actually checked. Never set it later than that.
- **Checkpoints.** Reconcile the affected rows promptly after each material action or observed status change: a PR
  opened, merged, or closed; a CI result that bears on a row; a blocker found or resolved; a handoff; and a guide
  change that adds, removes, or changes a task. Run a full checkpoint at the start of approved execution, on resume,
  after a PR is opened, before pausing or handing off, and at the Phase 7 closeout. When you open a PR, report its URL
  to the user first, and only then run that full checkpoint: reread the guide and recheck every checklist row against
  it. At each full checkpoint and at catch-up after a wait, compare the full tracker with live sources, as Compare
  describes, even when another person acted in between, and record only timestamps that you verified. Reconciliation
  happens at these points, not continuously in the background. While the candidate gate is open, a checkpoint only
  compares and reports the update as pending. A checkpoint update that records live state stays within the approved
  class. It may not add new tracker links (Jira issue, remote, or web links) or new scope. Write the closeout
  reconciliation only after the closeout outcome is known (after step 5 of Phase 7 in the
  [`ocp-branching-closeout`](../ocp-branching-closeout/SKILL.md) companion, or on recording "Complete, no gaps"), so
  steps 1–4 of Phase 7 stay read-only.
- **Waiting.** During an extended wait, for example for a review, a CI result, a payload, GA, or a public run, agree
  on a bounded cadence for the next check and its owner. Record them in the run's report, and in the status section's
  monitoring state at the next approved write. Use the event notifications or timed rechecks that the environment
  supports and the approved scope authorizes. If there is no scheduling capability, record an explicit owner and date
  for the next check, or rely on resume or manual follow-up, and say which. Never assume unattended polling, and do
  not acquire new permissions for it. Keep one schedule for each item, and stop it at handoff or completion. A timer,
  or a check that finds no material change, is never a reason to write to the tracker.
- **Row criteria.** Check a row only when its task is verified as Phase 3 defines, using the guide's task and the
  validation named for it in the approved plan. Merge alone does not check a row, and an optional validation does not
  hold one open. For example, the base image row is checked once every required Dockerfile stage is merged and its
  named validation passed. An optional development build proof is reported separately unless the plan requires it. A
  row whose required proof is release propagation or a runtime result, such as items 8 and 9 in the
  [`ocp-branching-task-checks`](../ocp-branching-task-checks/SKILL.md) companion, stays unchecked until that proof
  exists.
- **Writing.** Write only approved tracker updates. When PRs progress in parallel, route all tracker writes, including
  links and status updates, through a single writer, one at a time, so that no update overwrites another. Re-read the
  tracker immediately before writing, and update only the stale rows and fields of the agreed section (such as the
  as-of time, the candidate gate state, and the closeout status) that the approved class covers. Give each updated row
  its exact source links (only those approved for linking; otherwise describe the item as Links in text says) and, for
  outstanding work, its owner and next action. Preserve unrelated rows, human edits, the tracker's native formatting
  and checkboxes, and history. Treat a box that a person checked without the required proof as a discrepancy to
  report, and do not uncheck it. If the re-read shows edits that conflict with the planned update, do not overwrite
  them. Report the conflict and ask. Skip the write when nothing changed, and do not write only to change the as-of
  time. Read the tracker back afterward and verify it. If the read-back fails or differs from what was written, or an
  update cannot be applied safely even after the alternatives below (for example, because you lack edit permission),
  treat the tracker status as not current and report the update as blocked (or as pending while the candidate gate is
  open), with the reason. Do not retry beyond the approved write.
  - If the section cannot be edited safely, use an approved, dated replacement snapshot that is clearly marked as
    superseding earlier status, if that fits the tracker's conventions.
  - Otherwise, report the update as blocked and ask the tracker owner for help.
  - Never present stale or unverified status as current.
- **Links in text.** Tracker text follows the selection rules and the tracker gate. Do not put the URL of any
  artifact that was not approved for linking (a PR, commit, CI run, dashboard, or Jira issue) into tracker text.
  Describe it without the URL, and report its selection as outstanding.
- **Issue state.** Do not reopen, close, transition, or assign Jira issues automatically.
- **Completion.** Do not declare the branching work complete while a tracker discrepancy remains unresolved.
