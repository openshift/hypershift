#!/usr/bin/env python3
"""Exercise the bot title handler with GitHub API responses."""

import json
import os
import subprocess
import unittest
from pathlib import Path
from unittest.mock import patch
from urllib.parse import quote

import yaml


WORKFLOW = Path(__file__).resolve().parents[2] / ".github/workflows/dependabot-pr-title-reusable.yaml"
SCRIPT = yaml.safe_load(WORKFLOW.read_text())["jobs"]["prefix-title"]["steps"][0]["run"]
TRIGGER = Path(__file__).resolve().parents[2] / ".github/workflows/dependabot-pr-title-trigger.yaml"
BRANCH = "dependabot/github_actions/astral-sh/setup-uv-10.4.2"
ENDPOINT = f"repos/openshift/hypershift/pulls?state=open&head=openshift:{quote(BRANCH, safe='')}"


class TestDependabotPRTitle(unittest.TestCase):
    def exec_handler(
        self,
        title,
        login="dependabot[bot]",
        user_id=49699333,
        pulls=None,
        number=123,
    ):
        if pulls is None:
            pulls = [
                {
                    "number": number,
                    "title": title,
                    "user": {"login": login, "id": user_id},
                }
            ]
        env = {"GH_REPO": "openshift/hypershift", "PR_BRANCH": BRANCH}
        namespace = {}
        with (
            patch.dict(os.environ, env),
            patch.object(subprocess, "check_output", return_value=json.dumps(pulls)) as lookup,
            patch.object(subprocess, "run") as update,
        ):
            try:
                exec(compile(SCRIPT, str(WORKFLOW), "exec"), namespace)
            except SystemExit as exit_result:
                self.assertEqual(exit_result.code, 0)
            lookup.assert_called_once_with(["gh", "api", ENDPOINT])
        return update, namespace

    def run_handler(self, title, login="dependabot[bot]", user_id=49699333, pulls=None, number=123):
        return self.exec_handler(title, login, user_id, pulls, number)[0]

    def test_trigger_allowlist_matches_the_handler(self):
        condition = yaml.safe_load(TRIGGER.read_text())["jobs"]["trigger"]["if"]
        _, namespace = self.exec_handler(None, pulls=[])
        allowed_bots = namespace["allowed_bots"]
        self.assertTrue(allowed_bots)
        for login, user_id in allowed_bots:
            self.assertIn(f"user.login == '{login}'", condition)
            self.assertIn(f"user.id == {user_id}", condition)
        self.assertEqual(condition.count("user.login =="), len(allowed_bots))

    def test_prefixes_title_without_changing_other_pr_fields(self):
        for login, user_id, title in (
            ("dependabot[bot]", 49699333, "build(deps): bump the k8s-dependencies group"),
            ("dependabot[bot]", 49699333, "ci(deps): bump actions/checkout from 6 to 7"),
            ("dependabot[bot]", 49699333, "ci(deps): bump actions-runner"),
            ("dependabot[bot]", 49699333, 'build(deps): bump "quoted" $(touch /tmp/unexpected) `command` $HOME'),
            (
                "red-hat-konflux[bot]",
                126015336,
                "chore(deps): update module go.opentelemetry.io/otel to v1.47.0 [security]",
            ),
            (
                "red-hat-konflux[bot]",
                126015336,
                "fix(deps): update module golang.org/x/crypto to v0.59.0 [security]",
            ),
        ):
            with self.subTest(login=login, title=title):
                update = self.run_handler(title, login, user_id)
                update.assert_called_once_with(
                    ["gh", "api", "--method", "PATCH", "repos/openshift/hypershift/pulls/123", "--input", "-"],
                    input=json.dumps({"title": f"NO-JIRA: {title}"}),
                    text=True,
                    check=True,
                )

    def test_repeated_events_do_not_update_an_already_prefixed_title(self):
        for title in (
            "NO-JIRA: build(deps): bump dependencies",
            "NO-JIRA:build(deps): bump dependencies",
            "NO-JIRA:",
        ):
            with self.subTest(title=title):
                self.run_handler(title).assert_not_called()

    def test_restores_prefix_after_dependabot_resets_the_title(self):
        title = "build(deps): bump dependencies"
        self.run_handler(title).assert_called_once()
        self.run_handler(f"NO-JIRA: {title}").assert_not_called()
        self.run_handler(title).assert_called_once()

    def test_other_authors_cannot_change_titles(self):
        for login, user_id in (
            ("human", 123),
            ("renovate[bot]", 29139614),
            ("dependabot[bot]", 123),
            ("human", 49699333),
            ("red-hat-konflux[bot]", 49699333),
            ("dependabot[bot]", 126015336),
        ):
            with self.subTest(login=login, user_id=user_id):
                self.run_handler("build(deps): bump dependencies", login, user_id).assert_not_called()

    def test_konflux_titles_with_a_jira_reference_are_left_alone(self):
        for title in (
            "CNTRLPLANE-5081: Red Hat Konflux update control-plane-operator-5-0",
            "OCPBUGS-153195: bump goproxy",
        ):
            with self.subTest(title=title):
                self.run_handler(title, "red-hat-konflux[bot]", 126015336).assert_not_called()

    def test_missing_pull_request_is_ignored(self):
        self.run_handler("build(deps): bump dependencies", pulls=[]).assert_not_called()

    def test_prefixes_the_dependabot_pull_request_when_the_branch_has_several(self):
        pulls = [
            {"number": 900, "title": "manual backport", "user": {"login": "human", "id": 123}},
            {"number": 123, "title": "build(deps): bump dependencies", "user": {"login": "dependabot[bot]", "id": 49699333}},
        ]
        update = self.run_handler(None, pulls=pulls)
        update.assert_called_once_with(
            ["gh", "api", "--method", "PATCH", "repos/openshift/hypershift/pulls/123", "--input", "-"],
            input=json.dumps({"title": "NO-JIRA: build(deps): bump dependencies"}),
            text=True,
            check=True,
        )

    def test_branch_without_a_dependabot_pull_request_is_ignored(self):
        pulls = [{"number": 900, "title": "manual backport", "user": {"login": "human", "id": 123}}]
        self.run_handler(None, pulls=pulls).assert_not_called()


if __name__ == "__main__":
    unittest.main()
