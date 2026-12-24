#!/usr/bin/env python3
"""Tests for the HyperShift CI job registry generator."""

from __future__ import annotations

import importlib.util
import random
import unittest
from pathlib import Path


MODULE_PATH = Path(__file__).with_name("update-job-registry.py")
SPEC = importlib.util.spec_from_file_location("update_job_registry", MODULE_PATH)
if SPEC is None or SPEC.loader is None:
    raise RuntimeError(f"Unable to load {MODULE_PATH}")
REGISTRY = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(REGISTRY)


def periodic_job(version: str, suffix: str) -> str:
    return f"periodic-ci-openshift-hypershift-release-{version}-periodics-{suffix}"


class TestCategorizeJob(unittest.TestCase):
    def test_classifies_jobs_by_test_framework(self) -> None:
        cases = [
            (
                periodic_job("5.1", "e2e-v2-aws"),
                ("aws", "5.1", REGISTRY.FRAMEWORK_V2),
            ),
            (
                periodic_job("5.1", "e2e-aws-upgrade"),
                ("aws", "5.1", REGISTRY.FRAMEWORK_V1),
            ),
            (
                periodic_job("5.1", "azure-perf-azure-self-managed-performance"),
                ("azure", "5.1", REGISTRY.FRAMEWORK_V1),
            ),
        ]

        for job_name, expected in cases:
            with self.subTest(job_name=job_name):
                self.assertEqual(REGISTRY.categorize_job(job_name), expected)

    def test_returns_none_for_unrecognized_job(self) -> None:
        self.assertIsNone(REGISTRY.categorize_job("not-a-hypershift-periodic"))


class TestBuildCategories(unittest.TestCase):
    def test_orders_sections_by_platform_framework_and_numeric_release(self) -> None:
        jobs = [
            periodic_job("4.23", "e2e-aks"),
            periodic_job("5.9", "e2e-aws-upgrade"),
            periodic_job("5.10", "e2e-aws-upgrade"),
            periodic_job("5.9", "e2e-v2-aws"),
            periodic_job("5.10", "e2e-v2-aws"),
            periodic_job("5.10", "e2e-v2-gke"),
            periodic_job("5.10", "e2e-powervs-ovn"),
        ]

        categories = REGISTRY.build_categories(
            jobs + [periodic_job("4.22", "e2e-powervs-ovn")],
            {"5.10", "5.9", "4.23"},
        )

        self.assertEqual(
            [category["name"] for category in categories],
            [
                "ARO HCP (AKS) (4.23) (v1)",
                "AWS (5.10) (v1)",
                "AWS (5.9) (v1)",
                "AWS (5.10) (v2)",
                "AWS (5.9) (v2)",
                "GKE (v2)",
                "IBM / PowerVS (v1)",
            ],
        )

        by_name = {category["name"]: category for category in categories}
        self.assertEqual(by_name["AWS (5.10) (v1)"]["jobs"], [periodic_job("5.10", "e2e-aws-upgrade")])
        self.assertEqual(by_name["AWS (5.10) (v2)"]["jobs"], [periodic_job("5.10", "e2e-v2-aws")])

        categorized_jobs = [job for category in categories for job in category["jobs"]]
        self.assertCountEqual(categorized_jobs, jobs)

    def test_combined_section_orders_jobs_by_numeric_release_then_name(self) -> None:
        older = periodic_job("5.9", "e2e-v2-gke")
        newest_zonal = periodic_job("5.10", "e2e-v2-gke-zonal")
        newest_regional = periodic_job("5.10", "e2e-v2-gke-regional")
        oldest = periodic_job("4.23", "e2e-v2-gke")

        [category] = REGISTRY.build_categories(
            [older, newest_zonal, newest_regional, oldest], {"5.10", "5.9", "4.23"}
        )

        self.assertEqual(
            category,
            {
                "name": "GKE (v2)",
                "description": "GKE hosted control planes — OCP 5.10 + 5.9 + 4.23 — v2",
                "platform": "GKE",
                "ocp_versions": ["5.10", "5.9", "4.23"],
                "test_framework": "v2",
                "slack_handle": "@gcp-hcp-e2e-watcher",
                "jobs": [newest_regional, newest_zonal, older, oldest],
            },
        )

    def test_shuffled_input_produces_identical_categories(self) -> None:
        jobs = [
            periodic_job("5.9", "e2e-aws-upgrade"),
            periodic_job("5.10", "e2e-v2-aws"),
            periodic_job("5.9", "e2e-v2-gke"),
            periodic_job("5.10", "e2e-v2-gke-regional"),
            periodic_job("5.10", "e2e-v2-gke-zonal"),
        ]
        shuffled_jobs = jobs.copy()
        random.Random(42).shuffle(shuffled_jobs)

        versions = {"5.10", "5.9"}
        self.assertEqual(
            REGISTRY.build_categories(shuffled_jobs, versions),
            REGISTRY.build_categories(jobs, versions),
        )


class TestRenderYaml(unittest.TestCase):
    def test_preserves_category_metadata_in_yaml(self) -> None:
        category = {
            "name": "AWS (5.1) (v2)",
            "description": "AWS hosted control planes — OCP 5.1 — v2",
            "platform": "AWS",
            "ocp_versions": ["5.1"],
            "test_framework": "v2",
            "jobs": [periodic_job("5.1", "e2e-v2-aws")],
        }

        rendered = REGISTRY.render_yaml([category])
        loaded = REGISTRY.yaml.safe_load(rendered)

        self.assertEqual(loaded["categories"], [category])


if __name__ == "__main__":
    unittest.main()
