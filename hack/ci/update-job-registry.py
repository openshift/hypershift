#!/usr/bin/env python3
"""Discover HyperShift periodic CI jobs from openshift/release and regenerate
.chai-bot/ci-status-jobs.yaml.

Categorization rules live here — this script is the single source of truth for
how jobs map to report categories. A nightly GitHub Action runs it and opens a
PR when the registry changes.

Usage:
    python3 hack/ci/update-job-registry.py [--versions N] [--output PATH]

Output defaults to stdout. Use --output to write directly to a file.

The script does a sparse checkout of openshift/release (tree:0 filter) to fetch
only the periodic job config files for openshift/hypershift.
"""

from __future__ import annotations

import argparse
import glob
import os
import re
import subprocess
import sys
import tempfile
from collections import defaultdict
from datetime import datetime, timezone
from typing import Callable, TypedDict

try:
    import yaml
except ImportError:
    sys.exit("PyYAML is required: pip install pyyaml")

RELEASE_REPO = "https://github.com/openshift/release.git"
JOBS_DIR = "ci-operator/jobs/openshift/hypershift"
DEFAULT_OUTPUT = None
DEFAULT_NUM_VERSIONS = 4

# ---------------------------------------------------------------------------
# Categorization rules — first match wins
# ---------------------------------------------------------------------------

PlatformRule = tuple[str, str, Callable[[str], bool]]

FRAMEWORK_V1 = "v1"
FRAMEWORK_V2 = "v2"
FRAMEWORK_SORT_ORDER = {FRAMEWORK_V1: 0, FRAMEWORK_V2: 1}

# Each entry: (platform_key, display_name, matcher)
# matcher receives the job suffix after "release-{VERSION}-periodics-".
PLATFORM_RULES: list[PlatformRule] = [
    ("aro",       "ARO HCP (AKS)",     lambda s: "aks" in s or s.startswith("e2e-aro-")),
    ("kubevirt",  "KubeVirt",          lambda s: "kubevirt" in s),
    ("azure",     "Azure Self-Managed", lambda s: "azure" in s),
    ("mce",       "MCE Agent",          lambda s: s.startswith("mce-")),
    ("gke",       "GKE",                lambda s: "gke" in s),
    ("hcm",       "HCM & Other",        lambda s: s.startswith("hcm-")),
    ("openstack", "OpenStack",          lambda s: "openstack" in s),
    ("ibm",       "IBM / PowerVS",      lambda s: any(k in s for k in ("ibmcloud", "powervs"))),
    ("rosa",      "ROSA",               lambda s: "rosa" in s),
    ("aws",       "AWS",                lambda s: "aws" in s),
]

# Platforms with enough jobs per version to warrant splitting into separate
# per-version categories. Others are combined across versions.
VERSION_SPLIT_PLATFORMS: set[str] = {"aws", "aro", "kubevirt", "azure"}

# Slack handles to mention in ChaiBot failure threads when a platform's pass
# rate drops below 50% or shows a 📉 degrading trend. Sparse — only platforms
# with a designated triage handle need an entry here.
SLACK_HANDLES: dict[str, str] = {
    "openstack": "@team-hcp-openstack",
    "kubevirt":  "@team-hcp-kubevirt",
    "gke":       "@gcp-hcp-e2e-watcher",
    "mce":       "@hypershift-agent-engineering",
}

# Descriptions per platform key — {version} is substituted for split platforms.
DESCRIPTIONS: dict[str, str] = {
    "aws":       "AWS hosted control planes — OCP {version}",
    "aro":       "ARO HCP on AKS — OCP {version}",
    "kubevirt":  "KubeVirt hosted control planes — OCP {version}",
    "azure":     "Azure self-managed hosted control planes — OCP {version}",
    "openstack": "OpenStack hosted control planes",
    "ibm":       "IBM Cloud and PowerVS platforms",
    "mce":       "Agent-based bare metal installs via MCE",
    "gke":       "GKE hosted control planes",
    "hcm":       "Hosted Cluster Manager tests",
    "rosa":      "ROSA Seaplane hosted control planes",
}


class _CategoryBase(TypedDict):
    name: str
    description: str
    platform: str
    ocp_versions: list[str]
    test_framework: str
    jobs: list[str]


class Category(_CategoryBase, total=False):
    # Present only for platforms listed in SLACK_HANDLES.
    slack_handle: str


def sparse_checkout(dest: str) -> str:
    """Sparse-checkout only the hypershift periodic job configs from
    openshift/release. Uses tree:0 filter so only the trees and blobs along
    the target path are fetched."""
    subprocess.run(
        ["git", "clone", "--depth=1", "--filter=tree:0", "--no-checkout", "--sparse",
         RELEASE_REPO, dest],
        check=True, text=True, timeout=120,
    )
    subprocess.run(
        ["git", "sparse-checkout", "set", JOBS_DIR],
        cwd=dest, check=True, text=True, timeout=30,
    )
    subprocess.run(
        ["git", "checkout"],
        cwd=dest, check=True, text=True, timeout=30,
    )
    result = subprocess.run(
        ["git", "rev-parse", "--short", "HEAD"],
        cwd=dest, check=True, capture_output=True, text=True, timeout=10,
    )
    return result.stdout.strip()


def discover_periodic_files(tmpdir: str) -> list[str]:
    """Return sorted list of release periodic config file paths."""
    pattern = os.path.join(tmpdir, JOBS_DIR, "*-release-*-periodics.yaml")
    return sorted(glob.glob(pattern))


def parse_version(filepath: str) -> str | None:
    """Extract version string from a periodic config filename."""
    m = re.search(r"release-([\d.]+)-periodics", os.path.basename(filepath))
    return m.group(1) if m else None


def version_sort_key(v: str) -> tuple[int, ...]:
    """Sort version strings numerically (e.g., 4.22 < 4.23 < 5.0)."""
    return tuple(int(x) for x in v.split("."))


def extract_job_names(filepath: str) -> list[str]:
    """Parse job names from a periodic config file."""
    with open(filepath) as f:
        data = yaml.safe_load(f)
    return [
        p["name"]
        for p in data.get("periodics", [])
        if "name" in p
        and re.search(r"release-[\d.]+-periodics-", p["name"])
    ]


def categorize_job(job_name: str) -> tuple[str, str, str] | None:
    """Return (platform_key, OCP version, test framework) for a job name."""
    m = re.match(
        r"periodic-ci-openshift-hypershift-release-([\d.]+)-periodics-(.*)",
        job_name,
    )
    if not m:
        return None
    version, suffix = m.group(1), m.group(2)
    framework = (
        FRAMEWORK_V2
        if re.search(r"(?:^|-)e2e-v2(?:-|$)", suffix)
        else FRAMEWORK_V1
    )
    for key, _display, matcher in PLATFORM_RULES:
        if matcher(suffix):
            return key, version, framework
    return None


def build_categories(all_jobs: list[str], selected_versions: set[str]) -> list[Category]:
    """Group jobs into categories, returning ordered list of category dicts."""
    grouped: dict[str, dict[str, dict[str, list[str]]]] = defaultdict(
        lambda: defaultdict(lambda: defaultdict(list))
    )

    for job in sorted(all_jobs):
        result = categorize_job(job)
        if result is None:
            print(f"::error::Uncategorized job: {job}")
            continue
        key, version, framework = result
        if version not in selected_versions:
            continue
        grouped[key][version][framework].append(job)

    categories: list[Category] = []

    for key, display_name, _ in PLATFORM_RULES:
        if key not in grouped:
            continue
        versions = sorted(grouped[key].keys(), key=version_sort_key, reverse=True)
        desc_template = DESCRIPTIONS.get(key, "")

        slack_handle = SLACK_HANDLES.get(key)

        if key in VERSION_SPLIT_PLATFORMS:
            for v in versions:
                for framework in (FRAMEWORK_V1, FRAMEWORK_V2):
                    jobs = grouped[key][v].get(framework, [])
                    if not jobs:
                        continue
                    category = Category(
                        name=f"{display_name} ({v}) ({framework})",
                        description=f"{desc_template.format(version=v)} — {framework}",
                        platform=display_name,
                        ocp_versions=[v],
                        test_framework=framework,
                        jobs=sorted(jobs),
                    )
                    if slack_handle:
                        category["slack_handle"] = slack_handle
                    categories.append(category)
        else:
            for framework in (FRAMEWORK_V1, FRAMEWORK_V2):
                all_platform_jobs: list[str] = []
                version_strs: list[str] = []
                for v in versions:
                    jobs = grouped[key][v].get(framework, [])
                    if not jobs:
                        continue
                    # Jobs are already sorted by name within each release.
                    all_platform_jobs.extend(jobs)
                    version_strs.append(v)
                if not all_platform_jobs:
                    continue
                desc = desc_template
                if "{version}" in desc:
                    desc = desc.format(version=" + ".join(version_strs))
                elif version_strs:
                    desc += f" — OCP {' + '.join(version_strs)}"
                desc += f" — {framework}"
                category = Category(
                    name=f"{display_name} ({framework})",
                    description=desc,
                    platform=display_name,
                    ocp_versions=version_strs,
                    test_framework=framework,
                    jobs=all_platform_jobs,
                )
                if slack_handle:
                    category["slack_handle"] = slack_handle
                categories.append(category)

    # Apply stable sorts from the name tie-break to the primary platform and framework keys.
    categories.sort(key=lambda c: c["name"])
    categories.sort(
        key=lambda c: version_sort_key(c["ocp_versions"][0]),
        reverse=True,
    )
    categories.sort(key=lambda c: (
        c["platform"].casefold(),
        FRAMEWORK_SORT_ORDER[c["test_framework"]],
    ))

    return categories


def render_yaml(categories: list[Category]) -> str:
    """Render categories as the registry YAML string."""
    now = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
    lines: list[str] = [
        "# HyperShift CI Periodic Job Registry",
        "#",
        "# Auto-generated by hack/ci/update-job-registry.py from openshift/release.",
        "# Do not edit manually — changes will be overwritten by the nightly update.",
        f"# Last generated: {now}",
        "#",
        "# To change categorization rules, edit hack/ci/update-job-registry.py.",
        "# To add/remove jobs, update the periodic configs in openshift/release.",
        "",
        "categories:",
    ]
    for i, cat in enumerate(categories):
        if i > 0:
            lines.append("")
        lines.append(f'  - name: "{cat["name"]}"')
        lines.append(f'    description: "{cat["description"]}"')
        lines.append(f'    platform: "{cat["platform"]}"')
        lines.append("    ocp_versions:")
        for version in cat["ocp_versions"]:
            lines.append(f'      - "{version}"')
        lines.append(f'    test_framework: "{cat["test_framework"]}"')
        if cat.get("slack_handle"):
            lines.append(f'    slack_handle: "{cat["slack_handle"]}"')
        lines.append("    jobs:")
        for job in cat["jobs"]:
            lines.append(f"      - {job}")
    lines.append("")
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--versions", type=int, default=DEFAULT_NUM_VERSIONS,
        help=f"Number of most recent release versions to include (default: {DEFAULT_NUM_VERSIONS})",
    )
    parser.add_argument(
        "--output", default=DEFAULT_OUTPUT,
        help="Output file path (default: stdout)",
    )
    args = parser.parse_args()

    with tempfile.TemporaryDirectory() as tmpdir:
        clone_dir = os.path.join(tmpdir, "release")
        print("Sparse-checkout of openshift/release (tree:0 filter)...", file=sys.stderr)
        release_sha = sparse_checkout(clone_dir)

        periodic_files = discover_periodic_files(clone_dir)
        if not periodic_files:
            sys.exit("ERROR: no periodic job config files found")

        all_versions: list[str] = []
        for f in periodic_files:
            v = parse_version(f)
            if v:
                all_versions.append(v)
        all_versions = sorted(set(all_versions), key=version_sort_key, reverse=True)

        selected: set[str] = set(all_versions[:args.versions])
        print(f"Versions available: {', '.join(all_versions)}", file=sys.stderr)
        print(f"Selected (latest {args.versions}): {', '.join(sorted(selected, key=version_sort_key, reverse=True))}", file=sys.stderr)

        all_jobs: list[str] = []
        for f in periodic_files:
            v = parse_version(f)
            if v not in selected:
                continue
            jobs = extract_job_names(f)
            print(f"  {os.path.basename(f)}: {len(jobs)} jobs", file=sys.stderr)
            all_jobs.extend(jobs)

    print(f"Total jobs discovered: {len(all_jobs)}", file=sys.stderr)

    categories = build_categories(all_jobs, selected)
    output = render_yaml(categories)

    total_categorized = sum(len(c["jobs"]) for c in categories)
    print(f"Categorized {total_categorized} jobs into {len(categories)} categories", file=sys.stderr)

    uncategorized = len(all_jobs) - total_categorized
    if uncategorized > 0:
        sys.exit(f"::error::{uncategorized} uncategorized jobs — update PLATFORM_RULES")

    if args.output:
        with open(args.output, "w") as f:
            f.write(output)
        print(f"Wrote {args.output}", file=sys.stderr)
    else:
        sys.stdout.write(output)
    print(f"release_sha={release_sha}", file=sys.stderr)


if __name__ == "__main__":
    main()
