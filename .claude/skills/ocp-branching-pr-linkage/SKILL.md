---
name: ocp-branching-pr-linkage
description: "Companion to the ocp-branching skill: tracker linkage states for candidate PRs, title-only repairs through the tracker key, and the exact candidate gate resolutions and resolution paths. Use only when ocp-branching points here during an OCP branching run. It grants no approval and authorizes no write."
---

# OCP Branching: PR Linkage and Candidate Gate

Companion to the [`ocp-branching`](../ocp-branching/SKILL.md) skill. Consult it only when `ocp-branching` points
here, during a branching run with that skill active. It adds detail and grants nothing. Every rule, approval, and gate
in `ocp-branching` still applies, including the read-only phases, the tracker gate, and the stop for explicit
confirmation, and nothing here authorizes a write on its own. Do not re-invoke `ocp-branching` from here, and follow a
reference to another companion only when its step applies. If `ocp-branching` is not active, load it once through the
normal skill mechanism and start there.

Phase numbers below refer to the phases of `ocp-branching`. The title key is the PR linking step: a PR is linked
through the verified tracker key in its title, never through a manual tracker link.

## Linkage states (Phase 3)

For each candidate PR, record its **tracker linkage**. Check two things live and keep them apart. The **title** is
linked when the live PR title carries the verified tracker key in the repository's title format (for example,
`<TRACKER-KEY>: <subject>`, as CONTRIBUTING.md describes, or a comma-separated list such as
`<OTHER-KEY>,<TRACKER-KEY>: <subject>`, as the
[OpenShift CI Jira integration](https://github.com/openshift/ci-docs/blob/main/content/en/architecture/jira.md)
describes). The **association** is an entry in the live tracker's links (a remote, web, or issue link) whose URL
matches the PR's URL: present, absent, or not observable (you cannot read the tracker's links). Its source does not
matter, and you need not determine it. A URL in the tracker's description, comments, or status section is not an
entry. Then record one state:

- **linked:** the title is linked and the association is present.
- **title linked, association not verified:** the title is linked, and the association is absent or not
  observable. Record which. This is not a title failure. Do not add a manual link to fill the gap.
- **incomplete:** the tracker already has an entry for the PR's URL (an explicit link or an earlier association),
  but the title lacks the verified key, for example because it has `NO-JIRA` or no key. An incomplete PR is a
  candidate for an approved title repair (see Title repairs in the plan). It is not unknown. The existing entry does
  not prove that the title changed or that the integration ran. Once the live title carries the verified key, that
  entry satisfies the association check. If you cannot tell whether the integration created or updated it, do not
  claim that it did, and do not require evidence that it changed after the title change.
- **not linked:** the title lacks the verified key and the tracker has no entry for the PR's URL. When no tracker
  exists yet, every PR is not linked. When the title lacks the key but you cannot read the tracker's links, record
  "not linked or incomplete (tracker entry not observable)". The PR is still a candidate for an approved title
  repair, because the repair does not depend on the tracker entry.
- **unknown:** you cannot read the PR title.
- **unsupported:** the PR is in a contributor-handoff target, where title-key linking is not assumed or required
  for this workflow (see the [`ocp-branching-testgrid-handoff`](../ocp-branching-testgrid-handoff/SKILL.md)
  companion). Report it separately, with any tracker association that evidence actually shows. It does not count
  toward tracker linkage.

A mention of the tracker in the PR description or comments does not link the title. Labels such as
`jira/valid-reference`, bot comments, posted commands, and CI history are not evidence of either the title or the
association. Record any other Jira key in the title, because the Phase 4 plan must preserve it or surface it.

## Title repairs in the plan (Phase 4)

In the plan, present the unlinked candidate PRs, whose linkage is not linked or incomplete: each PR URL, its task and
actual coverage, its linkage state and PR state (open, merged, or closed), any existing tracker entry for its URL, and
the proposed tracker (an existing key, or "to be created"). For each PR, list the exact title-only repair:

- **Title edit:** the current title and the exact proposed title. Replace the `NO-JIRA:` prefix, including its
  colon, with `<TRACKER-KEY>:` and keep the rest of the title, including the technical subject, unchanged. When
  the title has no prefix, prepend `<TRACKER-KEY>:` and a space. When the tracker is "to be created",
  `<TRACKER-KEY>` stays a placeholder that is filled only with the verified key.
- **Mechanism:** one of the following, and only where it is available for this PR:
  - an authorized title edit by an identity that the repository's permissions and policy allow to edit the title
  - a standalone `/retitle <new-title>` comment, which contains only that command, where the repository's Prow
    plugin configuration enables the
    [retitle plugin](https://github.com/kubernetes-sigs/prow/tree/main/pkg/plugins/retitle), the PR's state is
    supported (the plugin acts on a closed or merged PR only when `allow_closed_issues` is configured), and the
    acting identity is trusted by the plugin (for example, a repository collaborator) and allowed by policy to
    post it. The new title must not contain GitHub's issue-closing keywords, which the plugin rejects.

  If no mechanism is available, plan a handoff of the exact title to the PR's author or a repository maintainer.
- **Expected association:** whether the integration is expected to associate the PR after the title change. For
  a PR that is already merged or closed, the integration might not act on a title change, so mark the
  association as "to be checked", not expected. No manual tracker link is planned. An existing tracker entry for
  the URL stays as it is.

Never strip another Jira key from a title. If a title carries another legitimate key, propose adding the tracker
key after the existing keys only where the repository's title format accepts more than one key. Do not propose a
repair for a PR when the title already has another legitimate key and the format accepts only one, when the
repository's title policy does not allow the edit (for example, the branch requires a different kind of key), or
when an existing key in the title is ambiguous (for example, it cannot be verified or might belong to another
release). Put that PR in the **title conflict list** instead, with what is needed to resolve the conflict, and
keep presenting the rest of the plan. Do not edit or link a PR in that list, even if the user names it, until the
conflict is resolved and a repair is presented and approved. Ask explicitly which of the unlinked candidate PRs to
link with their listed repairs. List PRs whose title is linked but whose association is not verified separately,
with the association state. They need no title edit and no manual link. Any further trigger for them, such as a
`/jira refresh` comment, is a separate write that needs its own approval. PRs with unknown linkage go in another
separate list, with the access needed to resolve them. Do not link or edit those PRs until their linkage is known
and the user selects them.

Which approval covers a repair is defined in Phase 4 of `ocp-branching`: only an approval that names the PR, or the
presented list, covers its presented repair.

## Candidate gate

Before starting branching execution, and again before resuming it, resolve every existing candidate PR from Phase 3
in one of the following ways. Until then, only the writes that the Candidate gate section of `ocp-branching` allows
may proceed.

- **Linked:** its tracker linkage is **linked** as Linkage states defines, checked live. The live title carries the
  verified tracker key, and the live tracker's links include an entry whose URL matches the PR. A readback by an
  identified person with tracker access counts. Record who checked, when, and what they saw. An unsupported claim
  does not count.
- **Discarded as invalid:** the requester explicitly discarded that PR as an invalid candidate and named it by URL, or
  by repository and number. An explicit rejection of the named PR as unrelated to the branching work, or to every task
  it was presented for, is such a discard. That explicit discard is enough. Record the PR and when the decision was
  given, and record the reason if the requester gives one. Do not require a reason, and do not ask a follow-up
  question only to get one. A discarded PR is not edited or linked, is not presented for repair again, and is reported
  with its reason, if any. A discard carries over to a resumed or new session only from this conversation or from the
  user, like the approved plan, never from the tracker's status section. If the PR's live state changes materially
  (for example, it is reopened, gets new commits, or its title changes), present it again.
- **Accepted as a handoff item:** only for a candidate in a contributor-handoff target (see the
  `ocp-branching-testgrid-handoff` companion), the requester explicitly accepts that PR, named by URL, or by
  repository and number, as an existing handoff item. Record its linkage as unsupported. It is not edited, linked, or
  taken over, and it is reported with its state, coverage, and owner. Like a discard, the acceptance carries over only
  from this conversation or from the user, and a material change in the PR's live state means presenting it again.

Nothing else resolves a candidate. Silence, approval of the plan or scope alone, a disposition that covers only some
candidates, an exclusion without the invalid disposition, a posted `/retitle` or other comment, an existing manual
tracker link alone, and an association that is absent, inaccessible, or cannot be verified all leave it unresolved.
Task verification does not resolve a candidate, and a resolved candidate does not verify a task.

The gate covers only pre-existing candidate PRs. PRs that the approved plan would open do not exist yet. They are new
work, not candidates, and never prerequisites of the gate. The gate does not wait on task verification, on Phase 6 or
Phase 7, or on any write other than the ones it allows, so it cannot depend on itself. When every required search ran
successfully and found no candidates, the gate passes. Record that no candidates were found and which searches were
run. If any search could not run, the gate is blocked. Name the access needed.

The writes allowed while any candidate is unresolved, and the points at which to recheck the gate live, are listed
in the Candidate gate section of `ocp-branching`. Every other write waits. A new candidate is unresolved until it is
resolved as above.

Present every unresolved candidate, including those whose title is linked but whose association is not verified:

| PR URL | Current title | Linkage state | Resolution path |
|---|---|---|---|

For each candidate, give exactly one resolution path, and offer the requester the option to discard it as invalid
by its URL, or by repository and number:

- **Executor repair:** the exact title repair and mechanism from Title repairs in the plan, when you can apply it
  yourself once the requester approves it.
- **Copy-ready command:** when you cannot post or edit but an authorized human, such as a trusted repository
  collaborator, can, give one standalone line, `/retitle <new-title>`, with the verified key already filled in. Give
  it only where it is safe and applicable: the tracker key has been verified live, the repository's Prow plugin
  configuration enables the retitle plugin and supports the PR's current state, the new title keeps the technical
  subject and every legitimate other key, fits on one line, and contains no issue-closing keyword, and the PR is not
  in the title conflict list. The repair still needs the requester's explicit approval, as in Phase 4. Giving the
  line does not approve posting it. After someone posts it, recheck the live title and the association. The posted
  comment does not resolve the candidate.
- **Blocker:** otherwise, name the specific blocker, its owner (or unknown), and the next action. Examples:
  - The tracker key is not verified yet. Next, approve and establish the tracker. Never give a command with a
    placeholder key.
  - The retitle plugin is not available for the PR's state. Next, an authorized title edit by the PR's author or a
    repository maintainer, or a discard.
  - The PR is in the title conflict list. Next, the requester resolves the conflict or discards the PR.
  - The title is already linked, but the association is absent or cannot be observed. Next, someone who can read
    the tracker verifies the association, an approved trigger such as `/jira refresh` is posted (allowed while the
    gate is open), or the requester discards the PR.
  - The linkage is unknown. Next, provide access to read the PR.
  - The PR is in a contributor-handoff target. Next, the requester accepts it as a handoff item or discards it.
    Give no title repair or command for it.

## Repairing a selected PR's title (Phase 5)

Apply only the approved title-only repair to a selected pre-existing PR, and only after the tracker gate passes:

1. Re-read the PR title, its state (open, merged, or closed), and the tracker's links live. If the title differs
   from the current title presented in Phase 4, stop and ask.
2. Confirm that the approved mechanism is still available: the acting identity may edit the title, or the retitle
   plugin is enabled for the repository, supports the PR's current state, and trusts the acting identity, and
   policy allows the comment. If it is not available, do not switch to another mechanism without approval. Hand off
   instead (see below).
3. Apply exactly the approved title, with `<TRACKER-KEY>` replaced by the verified key. Never strip or change
   another key, and never change the technical subject. A `/retitle` comment contains only the command line. A
   title change is a link write, because CI's Jira integration can write to the tracker in response. Route it
   through the single tracker writer, one at a time (see the
   [`ocp-branching-tracker`](../ocp-branching-tracker/SKILL.md) companion).
4. Re-read the live PR title. The title repair succeeded only when the live title equals the approved title. A
   posted `/retitle` comment, a bot reply, or an existing tracker link does not prove that the title changed. If
   the title did not change, for example because the plugin refused the request, report the repair as failed and
   hand off.
5. After a successful title change, wait a short, bounded time and, where you can read the tracker, recheck the
   association: present, absent, or not observable. Do not add a manual link when the association is absent. Report
   an absent association as a tracker discrepancy (see the `ocp-branching-tracker` companion), and report a not
   observable one as not verified, with the access needed. Neither undoes the title success. Any further trigger,
   such as a `/jira refresh` comment, is a separate write that needs its own approval.

If the title edit or the comment is denied, unsupported for the PR's state, or otherwise unavailable, keep every
existing tracker link, and record a handoff of the exact approved title to the PR's author or a repository
maintainer. Asking them in a PR comment is a write that needs approval. Report the PR's linkage as **incomplete**
or **not linked**, as Linkage states defines. Do not work around the denial: do not use other accounts or tokens, push
to the author's branch, open a replacement PR, or add a manual tracker link instead. Do not treat CI history, labels,
or bot comments as evidence that the title changed or that the association exists.
