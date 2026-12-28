<!--
Please follow our contributing guidelines located at https://github.com/openshift/hypershift/blob/main/.github/CONTRIBUTING.md.

In general, please:
- open the PR in draft mode
- keep commits as small and focused on specific changes as much as possible
- use conventional commits
- run proportionate repository-required checks targeting the changes and fix failures before moving any PR out of draft mode; mandatory change-specific safety, formatting, linting, generation, and test checks and required CI still apply
- review the full diff, confirm a clean working tree after committing, and report actual commands/results or review evidence, explicitly identifying skipped or unavailable checks (see [Pre-PR Gate](https://github.com/openshift/hypershift/blob/main/DEVELOPMENT.md#pre-pr-gate))
- prefix your PR with a Jira ticket number
- fill out the PR description template below

Feel free to delete this comment text block before submitting the PR.
-->

## What this PR does / why we need it:

## Which issue(s) this PR fixes:
<!--
(optional, use `fixes #<issue_number>(, fixes #<issue_number>, ...)` format, where issue_number might be a GitHub issue, or a Jira story
-->
Fixes 

## Rollout impact:
<!--
Required when the change can replace or reboot nodes. List every NodePool rollout
this change causes and what triggers it: a user spec change, a hypershift-operator
upgrade, a z-stream or minor release upgrade, a feature gate change, or an annotation
or default change. For each trigger that causes no rollout, write "none" and how you
know (a unit test or the code path). An operator upgrade or z-stream upgrade must not
roll out a NodePool whose spec did not change. Write "None: no node-facing change"
otherwise.
-->

## Special notes for your reviewer:

## Checklist:
- [ ] Subject and description added to both, commit and PR.
- [ ] Relevant issues have been referenced.
- [ ] This change includes docs. 
- [ ] This change includes unit tests.
