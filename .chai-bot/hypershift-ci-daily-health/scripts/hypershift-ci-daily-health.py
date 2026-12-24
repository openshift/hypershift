#!/usr/bin/env python3
"""Build the deterministic portions of the HyperShift CI daily health report.

The CLI is the deterministic tool chaibot drives; it never writes Slack or Jira:

* ``collect`` reads Sippy (health) and the dashboard job registry (inventory), plus the
  release controller only for the live payload phase, classifies every job on two axes, and
  writes a bounded, schema-versioned data document plus an optional HTML trend report.
* ``report`` re-renders the HTML trend report from a previously written data document.

Axis A is the permafailing state (presubmit streaks from Prow; binary periodic
permafail from the Sippy-derived sparkline) that drives blockers and the recommended
incident set; Axis B is the job-health SLO (rate vs the threshold) plus the
week-over-week trend. Only presubmit candidates need LLM judgment; chaibot composes
the Slack messages and reconciles all Jira.

All tunable thresholds live in config.toml next to this script.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import datetime as dt
import hashlib
import html
import http.client
import json
import math
import os
import re
import string
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from collections import defaultdict
from collections.abc import Iterable
from pathlib import Path
from typing import Any

try:
    import tomllib  # Python >= 3.11
except ModuleNotFoundError:  # Python < 3.11 (e.g. the OpenShift CI build-root image is 3.9)
    tomllib = None  # type: ignore[assignment]


def _toml_strip_comment(line: str) -> str:
    """Drop a trailing ``#`` comment, honoring double-quoted strings."""
    out: list[str] = []
    in_string = False
    for ch in line:
        if ch == '"':
            in_string = not in_string
        elif ch == "#" and not in_string:
            break
        out.append(ch)
    return "".join(out)


def _toml_split_array(inner: str) -> list[str]:
    """Split a single-line array body on top-level commas, honoring quoted strings."""
    items: list[str] = []
    buf: list[str] = []
    in_string = False
    for ch in inner:
        if ch == '"':
            in_string = not in_string
            buf.append(ch)
        elif ch == "," and not in_string:
            items.append("".join(buf))
            buf = []
        else:
            buf.append(ch)
    tail = "".join(buf).strip()
    if tail:
        items.append(tail)
    return items


def _parse_toml_value(s: str, lineno: int) -> Any:
    if not s:
        raise ValueError(f"line {lineno}: missing value")
    if s[0] == '"':
        if len(s) < 2 or s[-1] != '"':
            raise ValueError(f"line {lineno}: unterminated string")
        return s[1:-1]
    if s[0] == "[":
        if s[-1] != "]":
            raise ValueError(f"line {lineno}: unterminated array")
        body = s[1:-1].strip()
        if not body:
            return []
        return [_parse_toml_value(item.strip(), lineno) for item in _toml_split_array(body)]
    if s == "true":
        return True
    if s == "false":
        return False
    try:
        return int(s)
    except ValueError:
        pass
    try:
        return float(s)
    except ValueError:
        raise ValueError(f"line {lineno}: cannot parse value {s!r}") from None


def _parse_toml(text: str) -> dict[str, Any]:
    """Minimal TOML reader for config.toml, used when the stdlib ``tomllib`` is absent (Python < 3.11,
    as on the OpenShift CI build-root image). Handles exactly the subset this config uses — full-line
    and inline ``#`` comments, ``[table]`` and ``[a.b]`` sub-tables, and ``key = value`` where the value
    is a double-quoted string, int, float, bool, or a single-line array of those. Raises ``ValueError``
    on anything else, so an unsupported construct fails loudly rather than being silently mis-parsed."""
    root: dict[str, Any] = {}
    current: dict[str, Any] = root
    for lineno, raw in enumerate(text.splitlines(), 1):
        line = _toml_strip_comment(raw).strip()
        if not line:
            continue
        if line[0] == "[" and line[-1] == "]":
            current = root
            for part in line[1:-1].split("."):
                name = part.strip()
                if not name:
                    raise ValueError(f"line {lineno}: empty table name")
                node = current.setdefault(name, {})
                if not isinstance(node, dict):
                    raise ValueError(f"line {lineno}: {name!r} is not a table")
                current = node
            continue
        key, sep, value = line.partition("=")
        if not sep:
            raise ValueError(f"line {lineno}: expected 'key = value'")
        current[key.strip()] = _parse_toml_value(value.strip(), lineno)
    return root


def _load_config() -> dict[str, Any]:
    """Load and validate the single-source-of-truth config beside this script.

    Every tunable (sources, scope, classification knobs, trend, job-health SLO,
    incident/Jira criteria, limits) is defined in config.toml so a change is a one-file
    PR. Uses the stdlib tomllib on Python >= 3.11 and a tiny built-in reader on older Pythons (the CI
    build-root image is 3.9), so the tool stays dependency-free everywhere. Only the knobs the
    deterministic script itself reads are validated here; the [incident] knobs, the fix-or-retire
    horizon, and [jira] are chaibot's (read from config.toml by the prompt), so the Jira-blind script
    neither reads nor validates them.
    """
    path = Path(__file__).resolve().with_name("config.toml")
    try:
        text = path.read_text(encoding="utf-8")
    except OSError as exc:  # pragma: no cover - startup
        raise RuntimeError(f"unable to load config {path}: {exc}") from exc
    try:
        cfg = tomllib.loads(text) if tomllib is not None else _parse_toml(text)
    except ValueError as exc:  # tomllib.TOMLDecodeError is a ValueError, as is the fallback's error
        raise RuntimeError(f"unable to load config {path}: {exc}") from exc
    _validate_config(cfg, path)
    return cfg


_INT: tuple[type, ...] = (int,)
_NUM: tuple[type, ...] = (int, float)
_STR: tuple[type, ...] = (str,)

# Section -> {key: accepted types}. Only what the script reads (see _load_config).
_CONFIG_SCHEMA: dict[str, dict[str, tuple[type, ...]]] = {
    "sources": {
        "dashboard_base": _STR,
        "release_controller_base": _STR,
        "multi_release_controller_base": _STR,
        "amd64_release_status_base": _STR,
        "sippy_base": _STR,
        "sippy_runs_url": _STR,
        "prow_host": _STR,
        "public_results_bucket": _STR,
    },
    "scope": {"supported_predecessors": _INT},
    "presubmit": {
        "permafail_duration_hours": _NUM,
        "min_failing_prs": _INT,
        "stale_business_days": _INT,
        "green_recency_hours": _NUM,
        "overwhelm_rate": _NUM,
        "report_interval_business_days": _INT,
        "throughput_window_business_days": _INT,
    },
    "periodic": {
        "permafail_duration_hours": _NUM,
        "permafail_volume": _INT,
    },
    "trend": {"min_window_runs": _INT, "change_threshold_points": _NUM},
    "job_health": {"slo_pass_rate_percent": _NUM, "payload_below_category_percent": _NUM},
    "limits": {
        "max_http_bytes": _INT,
        "max_history_pages": _INT,
        "max_throughput_pages": _INT,
        "max_candidates": _INT,
        "max_sample_runs": _INT,
        "max_source_failures": _INT,
        "max_workers": _INT,
        "max_collection_requests": _INT,
        "collection_deadline_seconds": _NUM,
        "max_source_jobs": _INT,
        "max_source_string": _INT,
        "max_candidate_document_bytes": _INT,
        "max_prow_duration_ns": _INT,
        "max_metric_count": _INT,
    },
}
_CONFIG_TOP: dict[str, tuple[type, ...]] = {"schema_version": _INT, "repository": _STR}


def _validate_config(cfg: dict[str, Any], path: Path) -> None:
    """Fail fast with a clear message naming the offending key (never a raw traceback)."""

    def check(value: Any, where: str, types: tuple[type, ...]) -> None:
        # bool is an int subclass; reject it for every scalar knob.
        if isinstance(value, bool) or not isinstance(value, types):
            wanted = " or ".join(t.__name__ for t in types)
            raise RuntimeError(f"config {path}: {where} must be {wanted}")

    for key, types in _CONFIG_TOP.items():
        if key not in cfg:
            raise RuntimeError(f"config {path}: {key} is missing")
        check(cfg[key], key, types)
    for section, keys in _CONFIG_SCHEMA.items():
        block = cfg.get(section)
        if not isinstance(block, dict):
            raise RuntimeError(f"config {path}: [{section}] is missing or not a table")
        for key, types in keys.items():
            if key not in block:
                raise RuntimeError(f"config {path}: [{section}].{key} is missing")
            check(block[key], f"[{section}].{key}", types)


_CONFIG = _load_config()
_SOURCES = _CONFIG["sources"]
_LIMITS = _CONFIG["limits"]
_PRESUBMIT = _CONFIG["presubmit"]
_PERIODIC = _CONFIG["periodic"]
_TREND = _CONFIG["trend"]
_JOB_HEALTH = _CONFIG["job_health"]

SCHEMA_VERSION = _CONFIG["schema_version"]
REPOSITORY = _CONFIG["repository"]

DASHBOARD_BASE = _SOURCES["dashboard_base"]
RELEASE_CONTROLLER_BASE = _SOURCES["release_controller_base"]
MULTI_RELEASE_CONTROLLER_BASE = _SOURCES["multi_release_controller_base"]
AMD64_RELEASE_STATUS_BASE = _SOURCES["amd64_release_status_base"]
SIPPY_BASE = _SOURCES["sippy_base"]
SIPPY_RUNS_URL = _SOURCES["sippy_runs_url"]
PROW_HOST = _SOURCES["prow_host"]
PUBLIC_RESULTS_BUCKET = _SOURCES["public_results_bucket"]

MAX_HTTP_BYTES = _LIMITS["max_http_bytes"]
MAX_HISTORY_PAGES = _LIMITS["max_history_pages"]
MAX_THROUGHPUT_PAGES = _LIMITS["max_throughput_pages"]
MAX_CANDIDATES = _LIMITS["max_candidates"]
MAX_SAMPLE_RUNS = _LIMITS["max_sample_runs"]
MAX_SOURCE_FAILURES = _LIMITS["max_source_failures"]
MAX_WORKERS = _LIMITS["max_workers"]
MAX_COLLECTION_REQUESTS = _LIMITS["max_collection_requests"]
COLLECTION_DEADLINE_SECONDS = _LIMITS["collection_deadline_seconds"]
MAX_SOURCE_JOBS = _LIMITS["max_source_jobs"]
MAX_SOURCE_STRING = _LIMITS["max_source_string"]
MAX_CANDIDATE_DOCUMENT_BYTES = _LIMITS["max_candidate_document_bytes"]
MAX_PROW_DURATION_NS = _LIMITS["max_prow_duration_ns"]
MAX_METRIC_COUNT = _LIMITS["max_metric_count"]
# Transient-failure retry for live HTTP (Sippy/Prow/release controller).
HTTP_RETRY_ATTEMPTS = int(_LIMITS.get("http_retry_attempts", 4))
HTTP_RETRY_BACKOFF_SECONDS = float(_LIMITS.get("http_retry_backoff_seconds", 1.0))

# Supported release window. The companion computes the window deterministically by releaseRank
# around N (the dev release): N plus this many predecessors (N-4 => 4). N is derived from the
# registry's main-branch presubmits unless pinned. Jira label/component and the incident knobs
# are chaibot's (read from config.toml by the prompt), so the Jira-blind script does not load them.
_SCOPE = _CONFIG["scope"]
SUPPORTED_PREDECESSORS = _SCOPE["supported_predecessors"]
DEVELOPMENT_RELEASE_OVERRIDE = (_SCOPE.get("development_release") or "").strip()
EXCLUDED_RELEASES = frozenset(_SCOPE.get("excluded_releases") or ())

# Sippy health-window knobs (mirror the dashboard's WindowConfigs["1w"]).
_HEALTH = _CONFIG.get("health") or {}
SIPPY_CURRENT_DAYS = int(_HEALTH.get("current_days", 7))
SPARK_SLOT_HOURS = int(_HEALTH.get("spark_slot_hours", 6))
SPARK_SLOTS = int(_HEALTH.get("spark_slots", 28))
SIPPY_ANALYSIS_WINDOW_DAYS = int(_HEALTH.get("analysis_window_days", 15))

# Presubmit merge-queue classification knobs (Axis A — v2 elimination funnel).
PERMAFAIL_DURATION_HOURS = _PRESUBMIT["permafail_duration_hours"]  # D: sustained-permafail red span
MIN_FAILING_PRS = _PRESUBMIT["min_failing_prs"]  # T: distinct failing PRs to auto-confirm
STALE_BUSINESS_DAYS = _PRESUBMIT["stale_business_days"]  # last run older than this (bdays) -> under-observed
GREEN_RECENCY_HOURS = _PRESUBMIT["green_recency_hours"]  # a SUCCESS within this -> eliminated
OVERWHELM_RATE = _PRESUBMIT["overwhelm_rate"]  # high-throughput failing share -> candidate
REPORT_INTERVAL_BUSINESS_DAYS = _PRESUBMIT["report_interval_business_days"]
THROUGHPUT_WINDOW_BUSINESS_DAYS = _PRESUBMIT["throughput_window_business_days"]
# Derived, not hand-set: a branch is "high" throughput when a real break would reach the T-distinct-PR
# bar before the next run -> it must produce >= T PRs per report interval.
HIGH_THROUGHPUT_PRS_PER_BDAY = MIN_FAILING_PRS / REPORT_INTERVAL_BUSINESS_DAYS
# No-op probe detection: a run whose PR matches this marker is attribution-clean (see [presubmit.probe]).
_PRESUBMIT_PROBE = _PRESUBMIT.get("probe") or {}
PROBE_TITLE_MARKER = str(_PRESUBMIT_PROBE.get("title_marker") or "")
PROBE_AUTHORS = frozenset(str(a) for a in (_PRESUBMIT_PROBE.get("authors") or ()))

# Periodic permafail knobs (Design B, Axis A) — binary; permafailing = failures since the
# last pass >= volume AND streak span >= duration. No candidate stage, no veto knob.
PERIODIC_PERMAFAIL_DURATION_HOURS = _PERIODIC["permafail_duration_hours"]
PERIODIC_PERMAFAIL_VOLUME = _PERIODIC["permafail_volume"]

# Week-over-week trend knobs.
TREND_MIN_WINDOW_RUNS = _TREND["min_window_runs"]
TREND_CHANGE_THRESHOLD_POINTS = _TREND["change_threshold_points"]

# Job-health SLO (Axis B). fix_or_retire_horizon_days and the [incident]/[jira] knobs are
# chaibot's (read from config.toml by the prompt); the Jira-blind script does not load them.
SLO_PASS_RATE_PERCENT = _JOB_HEALTH["slo_pass_rate_percent"]
# Phase-3's single tracked category threshold: payload-blocking periodics below this pass rate.
PAYLOAD_BELOW_CATEGORY_PERCENT = _JOB_HEALTH["payload_below_category_percent"]

ALLOWED_HOSTS = {
    urllib.parse.urlparse(DASHBOARD_BASE).hostname,
    urllib.parse.urlparse(RELEASE_CONTROLLER_BASE).hostname,
    urllib.parse.urlparse(MULTI_RELEASE_CONTROLLER_BASE).hostname,
    urllib.parse.urlparse(SIPPY_RUNS_URL).hostname,
    PROW_HOST,
    urllib.parse.urlparse(AMD64_RELEASE_STATUS_BASE).hostname,
    *_SOURCES.get("extra_allowed_hosts", []),
}

RESULT_STATES = {
    "S": "SUCCESS",
    "SUCCESS": "SUCCESS",
    "F": "FAILURE",
    "FAILURE": "FAILURE",
    "N": "ERROR",
    "ERROR": "ERROR",
    "A": "ABORTED",
    "ABORTED": "ABORTED",
}

JOB_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$")
PAYLOAD_TAG_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$")
CANDIDATE_ID_RE = re.compile(r"^hci-[0-9a-f]{16}$")
COLLECTION_ID_RE = re.compile(r"^hci-doc-[0-9a-f]{16}$")
RELEASE_RE = re.compile(r"^[0-9]+\.[0-9]+$")
PERIODIC_REGISTRY_PATH = Path(__file__).resolve().parents[2] / "ci-status-jobs.yaml"
RELEASE_PERIODIC_RE = re.compile(
    r"periodic-ci-openshift-hypershift-release-([0-9]+\.[0-9]+)-periodics-([A-Za-z0-9._-]+)"
)
MATRIX_GROUPS = (
    ("ARO HCP (AKS)", "v1"),
    ("Azure Self-Managed", "v1"),
    ("Azure Self-Managed", "v2"),
    ("AWS", "v2"),
    ("KubeVirt", "v1"),
)
RELEASE_DETAIL_GROUPS = (("AWS", "v1"), ("MCE Agent", "v1"), ("MCE Agent", "v2"))
COMPARISON_REGISTRY_SECTION = re.compile(
    r'  - name: "[^\n]*"\n'
    r'    description: "[^\n]*"\n'
    r'    platform: "([^"\n]+)"\n'
    r'    ocp_versions:\n((?:      - "[0-9]+\.[0-9]+"\n)+)'
    r'    test_framework: "(v[12])"\n'
    r'(?:    slack_handle: "[^\n]*"\n)?'
    r'    jobs:\n([\s\S]+)'
)
BRANCH_RE = re.compile(r"^(?:main|release-[0-9]+\.[0-9]+)$")
GIT_SHA_RE = re.compile(r"^[0-9a-f]{40}$")
RFC3339_UTC_RE = re.compile(
    r"^(?P<date>[0-9]{4}-[0-9]{2}-[0-9]{2})T"
    r"(?P<time>[0-9]{2}:[0-9]{2}:[0-9]{2})"
    r"(?P<fraction>\.[0-9]{1,9})?Z$"
)
ALL_BUILDS_RE = re.compile(r"var\s+allBuilds\s*=\s*(\[.*?\]);\s*</script>", re.DOTALL)
OLDER_LINK_RE = re.compile(r'href="([^"]+\?buildId=\d+)">&lt;- Older Runs')


class ReportError(RuntimeError):
    """A fail-closed data or validation error."""


class NoDataError(ReportError):
    """An expected, explicit absence of public history."""


def _parse_url(url: str) -> urllib.parse.ParseResult:
    try:
        parsed = urllib.parse.urlparse(url)
        # Accessing hostname performs additional validation and can raise.
        _ = parsed.hostname
    except (TypeError, ValueError) as exc:
        raise ReportError("refusing malformed URL") from exc
    return parsed


def _bounded_string(value: Any, label: str, limit: int = MAX_SOURCE_STRING) -> str:
    if not isinstance(value, str) or not value or len(value) > limit:
        raise ReportError(
            f"{label} must be a non-empty string of at most {limit} characters"
        )
    if any(character in value for character in ("\r", "\n", "\x00")):
        raise ReportError(f"{label} contains a control character")
    return value


def _grammar_string(value: Any, label: str, pattern: re.Pattern[str]) -> str:
    text = _bounded_string(value, label, 255)
    if not pattern.fullmatch(text):
        raise ReportError(f"{label} has an invalid format")
    return text


def _bounded_freeform(value: Any, label: str, limit: int) -> str:
    """Bounded multi-line free-form text (newlines/tabs allowed; escaped on render)."""
    if not isinstance(value, str):
        raise ReportError(f"{label} must be a string")
    if len(value) > limit:
        raise ReportError(f"{label} exceeds {limit} characters")
    if "\x00" in value or any(ord(ch) < 32 and ch not in "\n\t" for ch in value):
        raise ReportError(f"{label} contains a control character")
    return value.replace("\r\n", "\n").replace("\r", "\n")


def validate_source_revision(value: Any) -> str:
    """Require the canonical commit identity bound into both report stages."""
    return _grammar_string(value, "source_revision", GIT_SHA_RE)


def checked_out_source_revision() -> str:
    """Return the commit containing the companion script, without accepting aliases."""
    repository = Path(__file__).resolve().parents[3]
    try:
        completed = subprocess.run(
            ["git", "rev-parse", "--verify", "HEAD^{commit}"],
            cwd=repository,
            check=False,
            capture_output=True,
            text=True,
            timeout=5,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise ReportError("unable to resolve checked-out source revision") from exc
    if completed.returncode != 0:
        raise ReportError("unable to resolve checked-out source revision")
    return validate_source_revision(completed.stdout.strip())


def _is_missing_prow_history(status: int, body: bytes) -> bool:
    if status not in {404, 500}:
        return False
    text = body.decode("utf-8", errors="replace").lower()
    return "latest-build.txt" in text and (
        "object doesn't exist" in text or "no such object" in text
    )


def _is_retryable_status(status: int) -> bool:
    """Transient HTTP statuses worth retrying (mirrors the dashboard's Sippy client)."""
    return status in {408, 429} or status >= 500


class ValidatingRedirectHandler(urllib.request.HTTPRedirectHandler):
    """Validate every redirect target before urllib follows it."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        validate_public_url(newurl)
        return super().redirect_request(req, fp, code, msg, headers, newurl)


class HTTPTransport:
    """Small bounded HTTP client restricted to the report's public hosts."""

    def __init__(self, timeout: float = 20.0, max_bytes: int = MAX_HTTP_BYTES):
        self.timeout = timeout
        self.max_bytes = max_bytes
        self.deadline: float | None = None
        self.requests_remaining = MAX_COLLECTION_REQUESTS
        self._limit_lock = threading.Lock()
        self.opener = urllib.request.build_opener(ValidatingRedirectHandler())

    def configure_collection_limits(
        self, deadline_seconds: float, max_requests: int
    ) -> None:
        self.deadline = time.monotonic() + deadline_seconds
        self.requests_remaining = max_requests

    def _reserve_request(self) -> None:
        with self._limit_lock:
            if self.requests_remaining <= 0:
                raise ReportError("public request budget exhausted")
            self.requests_remaining -= 1

    def _deadline_passed(self) -> bool:
        return self.deadline is not None and time.monotonic() >= self.deadline

    def _attempt_timeout(self) -> float:
        remaining = (
            self.deadline - time.monotonic()
            if self.deadline is not None
            else self.timeout
        )
        if remaining <= 0:
            raise ReportError("collection deadline exhausted")
        return min(self.timeout, remaining)

    def get_text(self, url: str) -> str:
        validate_public_url(url)
        request = urllib.request.Request(
            url,
            headers={"User-Agent": "hypershift-ci-daily-health/1"},
        )
        # One logical GET costs one budget unit; transient-failure retries (408/429/5xx, network
        # errors) share it and are bounded by the collection deadline. An explicit Prow no-data
        # response is never retried.
        self._reserve_request()
        delay = HTTP_RETRY_BACKOFF_SECONDS
        attempts = max(1, HTTP_RETRY_ATTEMPTS)
        for attempt in range(attempts):
            last_attempt = attempt + 1 >= attempts
            try:
                with self.opener.open(
                    request, timeout=self._attempt_timeout()
                ) as response:
                    validate_public_url(response.geturl())
                    data = response.read(self.max_bytes + 1)
            except urllib.error.HTTPError as exc:
                try:
                    body = exc.read(self.max_bytes + 1)
                except (http.client.HTTPException, OSError, TimeoutError):
                    body = b""
                if _is_missing_prow_history(exc.code, body):
                    raise NoDataError("Prow history has never run") from exc
                if (
                    not last_attempt
                    and _is_retryable_status(exc.code)
                    and not self._deadline_passed()
                ):
                    time.sleep(delay)
                    delay *= 2
                    continue
                raise ReportError(
                    f"GET failed for {safe_url_label(url)}: {exc}"
                ) from exc
            except (
                urllib.error.URLError,
                http.client.HTTPException,
                OSError,
                TimeoutError,
            ) as exc:
                if not last_attempt and not self._deadline_passed():
                    time.sleep(delay)
                    delay *= 2
                    continue
                raise ReportError(
                    f"GET failed for {safe_url_label(url)}: {exc}"
                ) from exc
            if len(data) > self.max_bytes:
                raise ReportError(f"response too large from {safe_url_label(url)}")
            try:
                return data.decode("utf-8")
            except UnicodeDecodeError as exc:
                raise ReportError(
                    f"non-UTF-8 response from {safe_url_label(url)}"
                ) from exc
        raise ReportError(f"GET failed for {safe_url_label(url)}: retries exhausted")

    def get_json(self, url: str) -> Any:
        try:
            return json.loads(self.get_text(url))
        except json.JSONDecodeError as exc:
            raise ReportError(f"invalid JSON from {safe_url_label(url)}") from exc


class FixtureTransport:
    """Offline transport backed by a regex-to-file manifest."""

    def __init__(self, directory: Path):
        self.directory = directory
        try:
            manifest = json.loads((directory / "manifest.json").read_text())
        except (OSError, json.JSONDecodeError) as exc:
            raise ReportError(f"invalid fixture manifest in {directory}") from exc
        self.entries = []
        self.deadline: float | None = None
        self.requests_remaining = MAX_COLLECTION_REQUESTS
        self._limit_lock = threading.Lock()
        for item in manifest.get("responses", []):
            if not isinstance(item, dict):
                raise ReportError("fixture manifest responses must be objects")
            self.entries.append((re.compile(item["pattern"]), item))

    def configure_collection_limits(
        self, deadline_seconds: float, max_requests: int
    ) -> None:
        self.deadline = time.monotonic() + deadline_seconds
        self.requests_remaining = max_requests

    def _before_request(self) -> None:
        with self._limit_lock:
            if self.requests_remaining <= 0:
                raise ReportError("public request budget exhausted")
            self.requests_remaining -= 1
        if self.deadline is not None and time.monotonic() >= self.deadline:
            raise ReportError("collection deadline exhausted")

    def get_text(self, url: str) -> str:
        validate_public_url(url)
        self._before_request()
        for pattern, item in self.entries:
            if pattern.search(url):
                status = int(item.get("status", 200))
                if status < 200 or status >= 300:
                    body = b""
                    if item.get("file"):
                        try:
                            body = (self.directory / item["file"]).read_bytes()
                        except OSError as exc:
                            raise ReportError(
                                f"missing fixture {item['file']}"
                            ) from exc
                    if _is_missing_prow_history(status, body):
                        raise NoDataError("Prow history has never run")
                    raise ReportError(
                        f"GET failed for {safe_url_label(url)}: HTTP {status}"
                    )
                try:
                    return (self.directory / item["file"]).read_text()
                except OSError as exc:
                    raise ReportError(f"missing fixture {item['file']}") from exc
        raise ReportError(f"no offline fixture for {safe_url_label(url)}")

    def get_json(self, url: str) -> Any:
        try:
            return json.loads(self.get_text(url))
        except json.JSONDecodeError as exc:
            raise ReportError(
                f"invalid fixture JSON for {safe_url_label(url)}"
            ) from exc


def validate_public_url(url: str) -> None:
    if not isinstance(url, str) or len(url) > MAX_SOURCE_STRING:
        raise ReportError("URL must be a bounded string")
    if any(character in url for character in ("\r", "\n", "\x00", "`", "<", ">", "|")):
        raise ReportError("refusing URL with Slack/control delimiters")
    parsed = _parse_url(url)
    if parsed.scheme != "https" or parsed.hostname not in ALLOWED_HOSTS:
        raise ReportError(
            f"refusing non-public or unknown host: {parsed.hostname or '<missing>'}"
        )
    if parsed.username or parsed.password or parsed.fragment:
        raise ReportError("refusing URL with credentials or fragment")
    try:
        port = parsed.port
    except ValueError as exc:
        raise ReportError("refusing URL with invalid port") from exc
    if port not in {None, 443}:
        raise ReportError("refusing URL with non-HTTPS port")
    path = parsed.path or "/"
    decoded_path = urllib.parse.unquote(path)
    segments = [part for part in decoded_path.split("/") if part]
    if any(part in {".", ".."} for part in segments) or "\\" in decoded_path:
        raise ReportError("refusing noncanonical public-source path")
    allowed_path = False
    if parsed.hostname == urllib.parse.urlparse(DASHBOARD_BASE).hostname:
        allowed_path = path in {
            "/api/job-registry",
            "/api/schemas/Registry.json",
            "/_dashboard/health/windows/1w",
            "/_dashboard/health/windows/2w",
            "/_dashboard/health/windows/1m",
        }
    elif parsed.hostname in {
        urllib.parse.urlparse(RELEASE_CONTROLLER_BASE).hostname,
        urllib.parse.urlparse(MULTI_RELEASE_CONTROLLER_BASE).hostname,
    }:
        allowed_path = (
            path == "/"
            or path == "/api/v1/releasestreams/all"
            or path.startswith(("/api/v1/releasestream/", "/releasestream/"))
        )
    elif parsed.hostname == urllib.parse.urlparse(SIPPY_RUNS_URL).hostname:
        allowed_path = (
            path
            in {
                "/api/jobs/runs",
                "/api/jobs",
                "/api/jobs/analysis",
                "/api/tests/recent_failures",
            }
            or path.startswith("/sippy-ng/")
        )
    elif parsed.hostname == PROW_HOST:
        allowed_path = path.startswith(
            "/job-history/gs/test-platform-results/"
        ) or bool(
            re.match(
                r"^/view/gs/(?:test-platform-results|test-platform-results-public)/",
                path,
            )
        )
    elif parsed.hostname == "openshift-release.apps.ci.l2s4.p1.openshiftapps.com":
        allowed_path = path.startswith("/releasestream/")
    if parsed.hostname == "storage.googleapis.com":
        if not segments or segments[0] != PUBLIC_RESULTS_BUCKET:
            raise ReportError("refusing non-public Prow results bucket")
        allowed_path = True
    if not allowed_path:
        raise ReportError(f"refusing unexpected public-source path: {path}")


def validate_release_status_url(url: str, status_base: str, stream: str) -> None:
    """Bind a release-status link to one controller and exact stream."""
    validate_public_url(url)
    expected = f"{status_base}/releasestream/{urllib.parse.quote(stream, safe='')}"
    if url != expected:
        raise ReportError("release-status URL does not match its controller stream")


def safe_url_label(url: str) -> str:
    try:
        parsed = _parse_url(url)
    except ReportError:
        return "<malformed URL>"
    return f"{parsed.hostname}{parsed.path}"


def parse_rfc3339(value: str) -> dt.datetime:
    if not isinstance(value, str) or not RFC3339_UTC_RE.fullmatch(value):
        raise ReportError("timestamp must be canonical RFC3339 UTC")
    match = RFC3339_UTC_RE.fullmatch(value)
    assert match is not None
    fraction = match.group("fraction") or ""
    if fraction:
        fraction = "." + fraction[1:].ljust(6, "0")[:6]
    normalized = f"{match.group('date')}T{match.group('time')}{fraction}+00:00"
    try:
        result = dt.datetime.fromisoformat(normalized)
    except ValueError as exc:
        raise ReportError(f"invalid RFC3339 timestamp: {value}") from exc
    return result.astimezone(dt.timezone.utc)


def format_rfc3339(value: dt.datetime) -> str:
    return (
        value.astimezone(dt.timezone.utc)
        .replace(microsecond=0)
        .isoformat()
        .replace("+00:00", "Z")
    )


def parse_sparkline_slot(value: Any) -> dt.datetime:
    """Parse a dashboard sparkline slot label ('YYYY-MM-DD HH:MM', UTC).

    The dashboard formats slot timestamps this way (not RFC3339); they label the
    per-slot buckets aligned to each job's sparkline.
    """
    if not isinstance(value, str):
        raise ReportError("sparkline slot must be a string")
    match = re.fullmatch(r"(\d{4})-(\d{2})-(\d{2}) (\d{2}):(\d{2})", value)
    if not match:
        raise ReportError("sparkline slot must be 'YYYY-MM-DD HH:MM'")
    year, month, day, hour, minute = (int(part) for part in match.groups())
    try:
        return dt.datetime(year, month, day, hour, minute, tzinfo=dt.timezone.utc)
    except ValueError as exc:
        raise ReportError(f"invalid sparkline slot: {value}") from exc


def release_key(value: str) -> tuple[int, int]:
    match = re.fullmatch(r"(\d+)\.(\d+)", value or "")
    if not match:
        raise ReportError(f"invalid release major/minor: {value!r}")
    return int(match.group(1)), int(match.group(2))


def _periodic_history_link(job_id: str, url: Any) -> str:
    """Use the public Prow job-history URL only when it names this exact job."""
    if not isinstance(url, str):
        return ""
    link = url.rstrip("/")
    for bucket in ("test-platform-results", PUBLIC_RESULTS_BUCKET):
        if link == f"https://{PROW_HOST}/job-history/gs/{bucket}/logs/{job_id}":
            return link
    return ""


def load_periodic_comparison(path: Path, history_urls: dict[str, Any]) -> dict[str, Any]:
    """Read the generator's fixed YAML layout without adding a runtime dependency."""
    with path.open(encoding="utf-8") as stream:
        text = stream.read(MAX_CANDIDATE_DOCUMENT_BYTES + 1)
    _, separator, body = text.partition("\ncategories:\n")
    if not separator or len(text) > MAX_CANDIDATE_DOCUMENT_BYTES:
        raise ReportError("unexpected generated periodic registry header or size")

    jobs: list[dict[str, str]] = []
    releases: set[str] = set()
    seen: set[str] = set()
    for block in re.split(r"\n\n(?=  - name: )", body.rstrip("\n")):
        section = COMPARISON_REGISTRY_SECTION.fullmatch(block)
        if not section:
            raise ReportError("unexpected generated periodic registry section")
        platform, version_lines, framework, job_lines = section.groups()
        versions = set(re.findall(r'"([0-9]+\.[0-9]+)"', version_lines))
        releases.update(versions)
        for line in job_lines.splitlines():
            job_id = line.removeprefix("      - ")
            job = RELEASE_PERIODIC_RE.fullmatch(job_id)
            if line == job_id or not job or job[1] not in versions or job_id in seen:
                raise ReportError("invalid or duplicate generated periodic registry job")
            seen.add(job_id)
            if (platform, framework) in MATRIX_GROUPS + RELEASE_DETAIL_GROUPS:
                jobs.append(
                    {
                        "job_id": job_id,
                        "platform": platform,
                        "framework": framework,
                        "history_url": _periodic_history_link(job_id, history_urls.get(job_id)),
                    }
                )
    jobs.sort(key=lambda job: job["job_id"])
    comparison = {"releases": list(releases), "jobs": jobs}
    _validate_periodic_comparison(comparison)
    comparison["releases"].sort(key=release_key, reverse=True)
    return comparison


def atomic_write(path: Path, content: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, temporary = tempfile.mkstemp(prefix=f".{path.name}.", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write(content)
        os.replace(temporary, path)
    except Exception:
        try:
            os.unlink(temporary)
        except OSError:
            pass
        raise


def load_json(path: Path, label: str) -> Any:
    """Read and parse a bounded JSON file, raising ReportError on any problem."""
    try:
        raw = path.read_bytes()
    except OSError as exc:
        raise ReportError(f"unable to read {label} {path}: {exc}") from exc
    if len(raw) > MAX_CANDIDATE_DOCUMENT_BYTES:
        raise ReportError(
            f"{label} {path} exceeds the {MAX_CANDIDATE_DOCUMENT_BYTES}-byte bound"
        )
    try:
        return json.loads(raw)
    except (ValueError, UnicodeDecodeError) as exc:
        raise ReportError(f"{label} {path} is not valid JSON: {exc}") from exc


def _validate_metric(value: Any, label: str, minimum: float, maximum: float) -> None:
    if (
        isinstance(value, bool)
        or not isinstance(value, (int, float))
        or not math.isfinite(value)
        or not minimum <= value <= maximum
    ):
        raise ReportError(
            f"{label} must be finite and between {minimum:g} and {maximum:g}"
        )


def _validate_health_row(row: Any, label: str, nested: bool) -> None:
    """Validate one health-report/v2 row (presubmit or nested periodic)."""
    if not isinstance(row, dict):
        raise ReportError(f"{label} is not an object")
    for identity in ("id", "prow"):
        if row.get(identity) is not None and not isinstance(row[identity], str):
            raise ReportError(f"{label} {identity} must be a string")
    for percent in ("rate", "prev", "trend"):
        value = row.get(percent)
        if value is not None:
            low, high = (-100, 100) if percent == "trend" else (0, 100)
            _validate_metric(value, f"{label} {percent}", low, high)
    for metric in ("runs", "fails", "test_fails", "infra_fails", "prev_runs", "spark_runs"):
        value = row.get(metric)
        if value is not None and (
            isinstance(value, bool)
            or not isinstance(value, int)
            or not 0 <= value <= MAX_METRIC_COUNT
        ):
            raise ReportError(f"{label} {metric} is out of range")
    sparkline = row.get("sparkline")
    if sparkline is not None:
        if not isinstance(sparkline, list) or len(sparkline) > MAX_SOURCE_JOBS:
            raise ReportError(f"{label} sparkline is not a bounded list")
        for slot in sparkline:
            if slot is None:
                continue
            if (
                not isinstance(slot, list)
                or len(slot) != 4
                or any(
                    isinstance(v, bool)
                    or not isinstance(v, int)
                    or not 0 <= v <= MAX_METRIC_COUNT
                    for v in slot
                )
            ):
                raise ReportError(f"{label} sparkline slot has an unexpected shape")
    if nested:
        periodics = row.get("periodics")
        if periodics is not None:
            if not isinstance(periodics, list) or len(periodics) > MAX_SOURCE_JOBS:
                raise ReportError(f"{label} periodics is not a bounded list")
            for index, periodic in enumerate(periodics):
                _validate_health_row(periodic, f"{label} periodics[{index}]", nested=False)


def validate_health(health: Any) -> dict[str, Any]:
    """Validate the live health-report/v2 envelope and its four data sections."""
    if not isinstance(health, dict) or not isinstance(health.get("data"), dict):
        raise ReportError("dashboard health data is not an object")
    releases = health.get("releases")
    if releases is not None and (
        not isinstance(releases, list) or len(releases) > MAX_SOURCE_JOBS
    ):
        raise ReportError("dashboard health releases is not a bounded list")
    data = health["data"]
    slots = data.get("sparkline_slots") or []
    if not isinstance(slots, list) or len(slots) > MAX_SOURCE_JOBS:
        raise ReportError("dashboard health sparkline_slots is not a bounded list")
    for slot in slots:
        if not isinstance(slot, str) or len(slot) > 64:
            raise ReportError("dashboard health sparkline_slots must contain strings")
    for section, nested in (
        ("jobs", True),
        ("payload_blocking_jobs", False),
        ("component_readiness_jobs", False),
    ):
        rows = data.get(section) or []
        if not isinstance(rows, list) or len(rows) > MAX_SOURCE_JOBS:
            raise ReportError(f"dashboard health {section} is not a bounded list")
        for index, row in enumerate(rows):
            _validate_health_row(
                row, f"dashboard health {section} row {index}", nested=nested
            )
    alerts = data.get("alerts") or []
    if not isinstance(alerts, list) or len(alerts) > MAX_SOURCE_JOBS:
        raise ReportError("dashboard health alerts is not a bounded list")
    return health


def health_sparkline_slots(health: dict[str, Any]) -> list[str]:
    slots = (health.get("data") or {}).get("sparkline_slots") or []
    return [slot for slot in slots if isinstance(slot, str)]


def normalize_state(value: Any) -> str:
    return RESULT_STATES.get(str(value or "").upper(), str(value or "UNKNOWN").upper())


# Note: the old Sippy 24h/7d calculate_trend and the select_presubmit_trigger
# heuristic were replaced by classify_wow_trend and classify_presubmit_funnel
# (Design A/B), defined below.


# --- Deterministic classification (Design A/B + job-health SLO) --------------
# These pure helpers turn ordered run history and dashboard week-over-week rates
# into deterministic verdicts. The LLM only resolves the presubmit CANDIDATE
# bucket; every other verdict here is code, not language. All thresholds come
# from config.toml (see the module constants loaded at import).


def wilson_interval(successes: int, total: int, z: float = 1.96) -> tuple[float, float]:
    """Two-sided Wilson score interval for a binomial proportion (fraction 0..1)."""
    if total <= 0:
        return (0.0, 1.0)
    successes = min(max(int(successes), 0), int(total))
    proportion = successes / total
    denominator = 1.0 + z * z / total
    center = (proportion + z * z / (2 * total)) / denominator
    margin = (
        z * math.sqrt(proportion * (1 - proportion) / total + z * z / (4 * total * total))
    ) / denominator
    return (max(0.0, center - margin), min(1.0, center + margin))


def bdays_between(start: dt.datetime, end: dt.datetime) -> int:
    """Whole business days (Mon-Fri) crossed from `start` to `end`; 0 when end <= start.

    Presubmits barely run on weekends, so recency is counted in business days — a Friday break is
    not dismissed as stale by Monday.
    """
    if end <= start:
        return 0
    cur, stop, count = start.date(), end.date(), 0
    while cur < stop:
        cur += dt.timedelta(days=1)
        if cur.weekday() < 5:
            count += 1
    return count


def minus_bdays(moment: dt.datetime, n: int) -> dt.datetime:
    """Move `moment` back `n` business days (skipping weekends)."""
    cur = moment
    while n > 0:
        cur -= dt.timedelta(days=1)
        if cur.weekday() < 5:
            n -= 1
    return cur


def hours_between(start: dt.datetime, end: dt.datetime) -> float:
    return (end - start).total_seconds() / 3600.0


def pr_identity(run: dict[str, Any]) -> str:
    """Distinct-PR key: the PR number when parsed, else the head SHA. Using the number makes reruns
    and extra commits on one PR count once (the head SHA alone inflates the distinct-PR count)."""
    return str(run.get("pr_number") or run.get("head_sha") or "?")


def _pull_number(pull: dict[str, Any]) -> str:
    """The PR number from a Prow Refs pull, as a string ('' when absent or not an int)."""
    number = pull.get("number")
    return str(number) if isinstance(number, int) and not isinstance(number, bool) else ""


def is_probe_pull(author: str, title: str) -> bool:
    """A run belongs to a no-op health-probe PR when its PR title carries the configured marker or its
    author is on the probe allow-list (see [presubmit.probe])."""
    if PROBE_TITLE_MARKER and PROBE_TITLE_MARKER in (title or ""):
        return True
    return bool(PROBE_AUTHORS) and (author or "") in PROBE_AUTHORS


def _probe_classification(
    probe_runs: Iterable[dict[str, Any]], as_of: dt.datetime
) -> dict[str, Any] | None:
    """Classify an otherwise under-observed job from its no-op probe runs. A probe PR carries no real
    code, so a failure on it is attribution-clean (the branch/job is broken) and a single red is
    enough — the distinct-PR gates are bypassed. Returns None when there is no FRESH probe signal, so
    the caller keeps the job under-observed."""
    testable = sorted(
        (r for r in probe_runs if str(r.get("state") or "") in {"SUCCESS", "FAILURE"}),
        key=lambda r: parse_rfc3339(r["completed"]),
        reverse=True,
    )
    if not testable:
        return None
    last = testable[0]
    if bdays_between(parse_rfc3339(last["completed"]), as_of) > STALE_BUSINESS_DAYS:
        return None  # stale probe -> no fresh signal
    pr = pr_identity(last)
    pass_times = [
        parse_rfc3339(r["completed"]) for r in testable if str(r.get("state")) == "SUCCESS"
    ]
    fail_times = [
        parse_rfc3339(r["completed"]) for r in testable if str(r.get("state")) == "FAILURE"
    ]
    last_pass = max(pass_times) if pass_times else None
    if str(last.get("state")) == "SUCCESS" or (
        last_pass is not None and hours_between(last_pass, as_of) <= GREEN_RECENCY_HOURS
    ):
        return {"classification": "eliminated", "gate": "probe",
                "reason": "probe recent pass", "probe_pr": pr, "probe_state": "SUCCESS",
                "span_hours": 0.0}
    streak_start = last_pass or (min(fail_times) if fail_times else as_of)
    span_hours = hours_between(streak_start, as_of)
    sustained = span_hours >= PERMAFAIL_DURATION_HOURS or len(fail_times) >= 2
    return {
        "classification": "permafailing" if sustained else "candidate",
        "gate": "probe",
        "reason": f"probe red ({'sustained' if sustained else 'single'})",
        "probe_pr": pr,
        "probe_state": "FAILURE",
        "span_hours": span_hours,
    }


def classify_presubmit_funnel(
    runs: Iterable[dict[str, Any]],
    as_of: dt.datetime,
    *,
    volume: str,
    probe_runs: Iterable[dict[str, Any]] = (),
) -> dict[str, Any]:
    """Merge-queue class (Axis A) as an elimination funnel over a job's ORGANIC runs. Outcomes:
    eliminated / under-observed / candidate / permafailing. `volume` is the branch throughput verdict
    ('high'/'low'); `probe_runs` are the job's no-op probe runs (handled only on the G0 path).

      G0 no fresh testable run (last older than STALE_BUSINESS_DAYS, or none) -> under-observed
         (unless a fresh probe run classifies it -- see _probe_classification)
      G1 last run SUCCESS, or a SUCCESS within GREEN_RECENCY_HOURS            -> eliminated
      G2 f <= 1 distinct failing PRs                                          -> eliminated
      G3 f >= MIN_FAILING_PRS and red span since last pass >= D               -> permafailing
      G4 low throughput -> candidate; high + overwhelming share -> candidate; high + sparse -> eliminated
    f = distinct failing PRs (by PR number when known, else head SHA).
    """
    probe_list = list(probe_runs)
    state_of = lambda run: str(run.get("state") or "")  # noqa: E731
    ordered = sorted(runs, key=lambda run: parse_rfc3339(run["completed"]), reverse=True)
    testable = [run for run in ordered if state_of(run) in {"SUCCESS", "FAILURE"}]
    infra_aborts = sum(1 for run in ordered if state_of(run) in {"ERROR", "ABORTED"})

    def result(classification, gate, reason, *, f=0, distinct_prs=0, last_pass=None,
               span_hours=0.0, probe=None):
        return {
            "classification": classification,
            "gate": gate,
            "reason": reason,
            "f": f,
            "distinct_prs": distinct_prs,
            "last_pass": last_pass,
            "span_hours": round(span_hours, 2),
            "testable": len(testable),
            "infra_aborts": infra_aborts,
            "probe": {
                "classified_from_probe": bool(probe),
                "pr": (probe or {}).get("probe_pr"),
                "state": (probe or {}).get("probe_state"),
            },
        }

    def under_observed(reason):
        probe = _probe_classification(probe_list, as_of)
        if probe is not None:
            return result(probe["classification"], probe["gate"], probe["reason"],
                          span_hours=probe.get("span_hours", 0.0), probe=probe)
        return result("under-observed", "G0", reason)

    # GATE 0 — freshness (no fresh organic signal -> under-observed, unless a probe speaks)
    if not testable:
        return under_observed("no testable runs")
    last = testable[0]
    last_age = bdays_between(parse_rfc3339(last["completed"]), as_of)
    if last_age > STALE_BUSINESS_DAYS:
        return under_observed(f"last run {last_age}bd old")

    # A green run resets the "is the branch broken now?" question, so f (distinct failing PRs) and the
    # red span are both measured over the SAME interval since the last pass. Counting failures from
    # before the last green would inflate a fresh permafail: a recovered branch plus one new bad PR
    # would otherwise read as sustained. distinct_prs stays the whole-window distinct-PR count, so
    # Gate 4's share is "failing PRs out of the branch's recent activity".
    pass_times = [
        parse_rfc3339(run["completed"]) for run in testable if state_of(run) == "SUCCESS"
    ]
    last_pass = max(pass_times) if pass_times else None
    last_pass_iso = format_rfc3339(last_pass) if last_pass else None
    distinct_prs = len({pr_identity(run) for run in testable})
    failing: set[str] = set()
    fail_times: list[dt.datetime] = []
    for run in testable:
        completed = parse_rfc3339(run["completed"])
        if last_pass is not None and completed <= last_pass:
            continue  # pre-pass history: water under the bridge, not part of a current streak
        if state_of(run) == "FAILURE":
            failing.add(pr_identity(run))
            fail_times.append(completed)
    f = len(failing)

    # GATE 1 — recent pass
    if state_of(last) == "SUCCESS" or (
        last_pass is not None and hours_between(last_pass, as_of) <= GREEN_RECENCY_HOURS
    ):
        return result("eliminated", "G1", "recent pass", f=f, distinct_prs=distinct_prs,
                      last_pass=last_pass_iso)

    # GATE 2 — one bad PR
    if f <= 1:
        return result("eliminated", "G2", f"one bad PR (f={f})", f=f,
                      distinct_prs=distinct_prs, last_pass=last_pass_iso)

    # GATE 3 — sustained permafail (span measured since the last pass)
    streak_start = last_pass or (min(fail_times) if fail_times else as_of)
    span_hours = hours_between(streak_start, as_of)
    if f >= MIN_FAILING_PRS and span_hours >= PERMAFAIL_DURATION_HOURS:
        return result("permafailing", "G3", f"sustained f={f} span={span_hours:.0f}h",
                      f=f, distinct_prs=distinct_prs, last_pass=last_pass_iso,
                      span_hours=span_hours)

    # GATE 4 — throughput
    if volume != "high":
        return result("candidate", "G4", f"low-throughput (f={f})", f=f,
                      distinct_prs=distinct_prs, last_pass=last_pass_iso, span_hours=span_hours)
    fail_rate = f / distinct_prs if distinct_prs else 0.0
    if f >= MIN_FAILING_PRS and fail_rate >= OVERWHELM_RATE:
        return result("candidate", "G4", f"overwhelming f={f}/{distinct_prs}={fail_rate:.0%}",
                      f=f, distinct_prs=distinct_prs, last_pass=last_pass_iso, span_hours=span_hours)
    return result("eliminated", "G4", f"high-throughput sparse f={f}/{distinct_prs}={fail_rate:.0%}",
                  f=f, distinct_prs=distinct_prs, last_pass=last_pass_iso, span_hours=span_hours)


def classify_periodic_sparkline(
    sparkline: Any, slots: list[str], as_of: dt.datetime
) -> dict[str, Any]:
    """Binary periodic permafail (Design B, Axis A) from the ordered run list.

    Each slot is [runs, passes, test_fails, infra_fails]; infra_fails are neutral
    (a /retest tax), so slot-testable = passes + test_fails. Walk the sparkline aligned
    to its slot timestamps; r = failures since the last pass (a slot with any pass ends
    the failing streak), span = as_of - the oldest failing slot. Decoupled from payload
    status; this is not the SLO/health axis.
      r >= V_periodic AND span >= D_periodic hours -> permafailing
      otherwise (with testable history)            -> not_permafailing
    Fail-safe: a missing/empty sparkline, a sparkline whose length does not match its
    slot timestamps, unparsable slots, or no testable history -> unknown (never green).
    """
    unknown = {
        "classification": "unknown",
        "streak_runs": 0,
        "span_hours": 0.0,
        "testable": 0,
        "passes": 0,
    }
    if not isinstance(sparkline, list) or not sparkline:
        return unknown
    if not isinstance(slots, list) or len(sparkline) != len(slots):
        return unknown  # cannot trust an unaligned sparkline; fail to Unknown
    dated: list[tuple[dt.datetime, int, int]] = []
    total_passes = 0
    total_testable = 0
    for slot, stamp in zip(sparkline, slots):
        if slot is None:
            continue  # gap bucket: no data for this slot
        if not isinstance(slot, list) or len(slot) != 4:
            return unknown
        _runs, passes, test_fails, _infra = slot
        testable = passes + test_fails
        total_passes += passes
        total_testable += testable
        try:
            when = parse_sparkline_slot(stamp)
        except ReportError:
            return unknown
        dated.append((when, passes, testable))
    if not dated or total_testable == 0:
        return unknown
    dated.sort(key=lambda entry: entry[0], reverse=True)
    streak_runs = 0
    oldest_red: dt.datetime | None = None
    for _when, passes, testable in dated:
        if testable == 0:
            continue  # infra-only / empty slot is neutral
        if passes == 0:
            streak_runs += testable
            oldest_red = _when
        else:
            break  # any pass ends the failing streak
    span_hours = (as_of - oldest_red).total_seconds() / 3600.0 if oldest_red else 0.0
    permafailing = (
        streak_runs >= PERIODIC_PERMAFAIL_VOLUME
        and span_hours >= PERIODIC_PERMAFAIL_DURATION_HOURS
    )
    return {
        "classification": "permafailing" if permafailing else "not_permafailing",
        "streak_runs": streak_runs,
        "span_hours": round(span_hours, 2),
        "testable": total_testable,
        "passes": total_passes,
    }


def classify_wow_trend(
    rate: float | None,
    prev: float | None,
    runs: Any,
    prev_runs: Any,
) -> dict[str, Any]:
    """Confidence-aware week-over-week trend from dashboard rate vs prev (percent).

    Improving/degrading only when the two weekly Wilson intervals are disjoint AND
    the change exceeds the threshold; otherwise stable. Sparse windows -> insufficient.
    """
    change = None if rate is None or prev is None else rate - prev
    result = {
        "classification": "insufficient",
        "change_points": None if change is None else round(change, 2),
        "rate": rate,
        "prev": prev,
        "runs": runs if isinstance(runs, (int, float)) else None,
        "prev_runs": prev_runs if isinstance(prev_runs, (int, float)) else None,
    }
    if (
        rate is None
        or prev is None
        or not isinstance(runs, (int, float))
        or not isinstance(prev_runs, (int, float))
        or runs < TREND_MIN_WINDOW_RUNS
        or prev_runs < TREND_MIN_WINDOW_RUNS
    ):
        return result
    now_lo, now_hi = wilson_interval(round(rate / 100.0 * runs), int(runs))
    prev_lo, prev_hi = wilson_interval(round(prev / 100.0 * prev_runs), int(prev_runs))
    disjoint = now_lo > prev_hi or prev_lo > now_hi
    if disjoint and change >= TREND_CHANGE_THRESHOLD_POINTS:
        result["classification"] = "improving"
    elif disjoint and change <= -TREND_CHANGE_THRESHOLD_POINTS:
        result["classification"] = "degrading"
    else:
        result["classification"] = "stable"
    return result


def job_below_slo(rate: Any) -> bool:
    """True when a job's dashboard pass rate is below the job-health SLO."""
    return (
        isinstance(rate, (int, float))
        and not isinstance(rate, bool)
        and rate < SLO_PASS_RATE_PERCENT
    )


def candidate_id(*parts: str) -> str:
    digest = hashlib.sha256("\x00".join(parts).encode()).hexdigest()[:16]
    return f"hci-{digest}"


def collection_id(document: dict[str, Any]) -> str:
    bound = {key: value for key, value in document.items() if key != "collection_id"}
    digest = hashlib.sha256(
        json.dumps(bound, sort_keys=True, separators=(",", ":")).encode()
    ).hexdigest()[:16]
    return f"hci-doc-{digest}"


def abbreviated_job(job: str, limit: int = 48) -> str:
    for prefix in (
        "periodic-ci-openshift-hypershift-",
        "pull-ci-openshift-hypershift-",
    ):
        if job.startswith(prefix):
            job = job[len(prefix) :]
            break
    return job if len(job) <= limit else f"…{job[-(limit - 1) :]}"


def bound_candidates(
    candidates: list[dict[str, Any]],
) -> tuple[list[dict[str, Any]], dict[str, Any] | None]:
    """Apply deterministic count/byte priority without concealing overflow."""
    selected = list(candidates[:MAX_CANDIDATES])
    # Reserve room for bounded scope failures/uncertainties and envelope fields.
    byte_limit = MAX_CANDIDATE_DOCUMENT_BYTES - 224 * 1024
    while (
        selected
        and len(
            json.dumps(
                {"presubmit_candidates": selected}, separators=(",", ":")
            ).encode("utf-8")
        )
        > byte_limit
    ):
        selected.pop()
    omitted = len(candidates) - len(selected)
    if not omitted:
        return selected, None
    return selected, {
        "total": len(candidates),
        "published": len(selected),
        "omitted": omitted,
        "count_limit": MAX_CANDIDATES,
        "byte_limit": MAX_CANDIDATE_DOCUMENT_BYTES,
        "priority": "configured branch order, then job ID",
    }


def bound_messages(messages: Iterable[str], label: str) -> list[str]:
    unique = sorted({str(message) for message in messages})
    bounded = []
    for message in unique[: MAX_SOURCE_FAILURES - 1]:
        if len(message) > 1000:
            message = (
                message[:960].rstrip() + " … message truncated by 1000-character bound"
            )
        bounded.append(message)
    omitted = len(unique) - len(bounded)
    if omitted:
        bounded.append(
            f"{omitted} additional {label} omitted by the explicit count bound"
        )
    return bounded


def _dashboard_has_data(row: dict[str, Any]) -> bool:
    """True when a dashboard row carries real Sippy-backed data, not a 0/no-data stub.

    Presubmit rows use a non-pointer rate (0 when there is no data), so 0 is ambiguous
    with a genuine 0%; disambiguate on Sippy ingestion / runs / trend. Periodic rows use
    a nullable rate, so None already means no data.
    """
    if row.get("sippy_ingestion_enabled") is True:
        return True
    runs = row.get("runs")
    if isinstance(runs, int) and not isinstance(runs, bool) and runs > 0:
        return True
    return row.get("trend") is not None


def payload_category_state(periodic: dict[str, Any]) -> str:
    """The deterministic lifecycle state of ONE payload-blocking periodic, so Phase 4 can tell a real
    recovery from a lost signal, a slip into the 50-79 band, or a promotion to a blocker, instead of
    reading "absent from the below-category set" as "recovered":
      permafailing   -> promoted to a Phase-1 release blocker (tracked there; not a recovery)
      unknown        -> no assessable rate (lost signal); keep tracking, never close
      recovered      -> a real rate at or above the SLO (affirmative recovery; the only state that closes)
      below_category -> below the category threshold (the Phase-3 working set)
      above_category -> below the SLO but at or above the category threshold (still unhealthy, kept)
    """
    if (periodic.get("permafail") or {}).get("class") == "permafailing":
        return "permafailing"
    slo = periodic.get("slo") or {}
    rate = slo.get("rate")
    below_slo = slo.get("below_slo")
    if not isinstance(rate, (int, float)) or isinstance(rate, bool) or below_slo is None:
        return "unknown"
    if not below_slo:
        return "recovered"
    return "below_category" if rate < PAYLOAD_BELOW_CATEGORY_PERCENT else "above_category"


# ---------------------------------------------------------------------------
# Sippy health-window builder: query Sippy directly and compute the same 1w
# `health-report/v2` envelope the dashboard precomputes for its /windows/1w
# endpoint. These pure helpers mirror the dashboard's Go (reportplan/evaluate).
# ---------------------------------------------------------------------------
def release_rank(release: str) -> int:
    """Rank mirroring the dashboard's releaseRank (4.x -> x; 5.x -> 23 + x)."""
    if not isinstance(release, str) or not RELEASE_RE.fullmatch(release):
        return -1
    major, minor = (int(part) for part in release.split("."))
    if major == 4:
        return minor
    if major >= 5:
        return 23 + (major - 5) * 100 + minor
    return -1


def release_from_rank(rank: int) -> str | None:
    """Inverse of release_rank over the supported domain (4.14.. ; 23+ -> 5.x)."""
    if rank < 0:
        return None
    if rank <= 22:
        return f"4.{rank}"
    offset = rank - 23
    return f"{5 + offset // 100}.{offset % 100}"


def sippy_display_name(name: str) -> str:
    """Short job name, mirroring the dashboard's displayName (evaluate.go)."""
    if not isinstance(name, str):
        return ""
    main_prefix = "pull-ci-openshift-hypershift-main-"
    if name.startswith(main_prefix):
        return name[len(main_prefix):]
    release_prefix = "pull-ci-openshift-hypershift-release-"
    if name.startswith(release_prefix):
        rest = name[len(release_prefix):]
        if "-" in rest:
            return rest.split("-", 1)[1]
    marker = "-periodics-"
    index = name.find(marker)
    if index != -1:
        return name[index + len(marker):]
    return name


def sippy_filter(value: str, operator: str, link_operator: str) -> str:
    """Compact Sippy grid-filter JSON (matches the dashboard's exactMatch/fieldFilter)."""
    return json.dumps(
        {
            "items": [
                {"columnField": "name", "operatorValue": operator, "value": value}
            ],
            "linkOperator": link_operator,
        },
        separators=(",", ":"),
    )


def sippy_analysis_window(as_of: dt.datetime) -> tuple[str, str, str]:
    """(start, boundary, end) date strings for /api/jobs/analysis, narrowed to the 1w need.

    The dashboard fetches 60 days (two 30-day halves) to serve 1w/2w/1m; we only emit 1w, so we
    fetch current + previous `SIPPY_CURRENT_DAYS` plus a day of margin. summarize/sparkline re-slice
    the exact windows from the returned by_period, so a wider query would be identical, just slower.
    """
    today = as_of.astimezone(dt.timezone.utc).replace(
        hour=0, minute=0, second=0, microsecond=0
    )
    end = today + dt.timedelta(days=1)
    start = end - dt.timedelta(days=SIPPY_ANALYSIS_WINDOW_DAYS)
    boundary = end - dt.timedelta(days=SIPPY_CURRENT_DAYS)
    return (
        start.strftime("%Y-%m-%d"),
        boundary.strftime("%Y-%m-%d"),
        end.strftime("%Y-%m-%d"),
    )


def _slot_floor(moment: dt.datetime) -> dt.datetime:
    base = (moment.hour // SPARK_SLOT_HOURS) * SPARK_SLOT_HOURS
    return moment.replace(hour=base, minute=0, second=0, microsecond=0)


def _slot_label(moment: dt.datetime) -> str:
    return f"{moment.year:04d}-{moment.month:02d}-{moment.day:02d} {moment.hour:02d}:00"


def spark_slot_keys(as_of: dt.datetime) -> list[str]:
    """SPARK_SLOTS slot labels (6h buckets), ascending, ending at as_of (slotKeys in Go)."""
    now = as_of.astimezone(dt.timezone.utc).replace(minute=0, second=0, microsecond=0)
    base = _slot_floor(now)
    return [
        _slot_label(base - dt.timedelta(hours=SPARK_SLOT_HOURS * i))
        for i in range(SPARK_SLOTS - 1, -1, -1)
    ]


def _parse_sippy_period(value: Any) -> dt.datetime | None:
    if not isinstance(value, str):
        return None
    match = re.fullmatch(r"(\d{4})-(\d{2})-(\d{2}) (\d{2}):(\d{2})", value)
    if not match:
        return None
    try:
        return dt.datetime(
            *(int(group) for group in match.groups()), tzinfo=dt.timezone.utc
        )
    except ValueError:
        return None


def _result_int(value: Any) -> int:
    return value if isinstance(value, int) and not isinstance(value, bool) and value >= 0 else 0


def summarize_analysis(
    by_period: dict[str, Any] | None, as_of: dt.datetime
) -> dict[str, Any] | None:
    """Current vs previous SIPPY_CURRENT_DAYS pass rate (summarizeAnalysis in Go).

    None when the job has no runs in the current window — an absent analysis (the request failed)
    OR a present-but-empty/idle one — so a dormant job reads Unknown, never a false 0% below-SLO.
    Pass counts are clamped to total runs so a malformed Sippy row can't produce rate > 100 (which
    would fail validation and discard the whole report).
    """
    if by_period is None:
        return None
    now = as_of.astimezone(dt.timezone.utc)
    span = dt.timedelta(days=SIPPY_CURRENT_DAYS)
    current_start = now - span
    previous_start = current_start - span
    cur_runs = cur_pass = prev_runs = prev_pass = 0
    for period, result in by_period.items():
        moment = _parse_sippy_period(period)
        if moment is None or moment > now or moment < previous_start:
            continue
        if not isinstance(result, dict):
            continue
        counts = result.get("result_count")
        if not isinstance(counts, dict):
            counts = {}
        total = _result_int(result.get("total_runs"))
        passes = _result_int(counts.get("S"))
        if moment < current_start:
            prev_runs += total
            prev_pass += passes
        else:
            cur_runs += total
            cur_pass += passes
    if cur_runs == 0:
        return None
    cur_pass = min(cur_pass, cur_runs)
    prev_pass = min(prev_pass, prev_runs)
    rate = 100.0 * cur_pass / cur_runs
    prev = 100.0 * prev_pass / prev_runs if prev_runs > 0 else 0.0
    return {
        "rate": rate,
        "prev": prev,
        "runs": cur_runs,
        "prev_runs": prev_runs,
        "trend": rate - prev,
    }


def analysis_sparkline(
    by_period: dict[str, Any] | None, slot_keys: list[str], as_of: dt.datetime
) -> list[list[int] | None] | None:
    """Per-slot [runs, passes, test_fails, infra_fails] aligned to slot_keys (analysisSparkline).

    None when the analysis is absent; a present-but-empty analysis yields an all-null slot list.
    """
    if by_period is None:
        return None
    now = as_of.astimezone(dt.timezone.utc)
    cutoff = now - dt.timedelta(hours=SPARK_SLOTS * SPARK_SLOT_HOURS)
    buckets: dict[str, list[int]] = {}
    for period, result in by_period.items():
        moment = _parse_sippy_period(period)
        if moment is None or moment < cutoff or not isinstance(result, dict):
            continue
        key = _slot_label(_slot_floor(moment))
        slot = buckets.setdefault(key, [0, 0, 0, 0])
        counts = result.get("result_count")
        if not isinstance(counts, dict):
            counts = {}
        slot[0] += _result_int(result.get("total_runs"))
        slot[1] += _result_int(counts.get("S"))
        slot[2] += _result_int(counts.get("F"))
        slot[3] += _result_int(counts.get("n")) + _result_int(counts.get("N"))
    return [buckets.get(key) for key in slot_keys]


def build_sippy_alerts(
    rows: list[Any], presubmit_prow_names: set[str]
) -> list[dict[str, Any]]:
    """Per-test flake alerts touching a selected presubmit (buildAlerts in Go)."""
    alerts: list[dict[str, Any]] = []
    for row in rows or []:
        if not isinstance(row, dict):
            continue
        test_name = row.get("test_name")
        if not isinstance(test_name, str) or not test_name:
            continue
        matching: list[str] = []
        seen: set[str] = set()
        match_count = 0
        outputs = row.get("outputs")
        for output in outputs if isinstance(outputs, list) else []:
            if not isinstance(output, dict):
                continue
            prow = output.get("prow_job_name")
            if not isinstance(prow, str) or prow not in presubmit_prow_names:
                continue
            match_count += 1
            # Mirror the dashboard's buildAlerts: strip only the main- prefix, so release-branch
            # presubmits keep their full (distinct) name rather than collapsing to one.
            short = prow.removeprefix("pull-ci-openshift-hypershift-main-")
            if short and short not in seen:
                seen.add(short)
                matching.append(short)
        if match_count == 0:
            continue
        alerts.append(
            {"test_name": test_name, "failure_count": match_count, "jobs": matching}
        )
    return alerts


PAYLOAD_PHASES = frozenset({"Ready", "Accepted", "Rejected", "Pending"})
STREAM_NAME_RE = re.compile(r"[0-9A-Za-z._-]{1,64}")


class Collector:
    def __init__(
        self,
        transport: HTTPTransport | FixtureTransport,
        as_of: dt.datetime,
        source_revision: str | None = None,
        deadline_seconds: float = COLLECTION_DEADLINE_SECONDS,
        max_requests: int = MAX_COLLECTION_REQUESTS,
    ):
        self.transport = transport
        self.as_of = as_of
        self.source_revision = validate_source_revision(
            source_revision or checked_out_source_revision()
        )
        self.source_failures: list[str] = []
        self.coverage_uncertainties: list[str] = []
        self.html_report: str = ""
        self.periodic_history_urls: dict[str, Any] = {}
        if deadline_seconds <= 0 or max_requests <= 0:
            raise ReportError("collection deadline and request budget must be positive")
        self.transport.configure_collection_limits(deadline_seconds, max_requests)

    def collect(self) -> dict[str, Any]:
        """Deterministic collection from Sippy (two axes; no Jira, no Slack).

        The companion computes the 1w health window itself, querying Sippy directly and
        reproducing the `health-report/v2` envelope the CI Health dashboard precomputes for its
        /windows/1w endpoint (the dashboard is used only for the /api/job-registry inventory).
        Scope, the payload-blocking and component-readiness periodics, per-test flake alerts,
        pass rate and week-over-week trend all come from that envelope; presubmit run order
        comes from Prow; live payload phase from the release controller. Returns the data
        document chaibot consumes.
        """
        try:
            health = self._build_health(self.as_of)
            health = validate_health(health)
        except ReportError as exc:
            return self._unknown_report(str(exc))
        except Exception as exc:
            # Untrusted Sippy/registry evidence: any malformed-but-parseable shape must fail
            # closed to an Unknown report, never crash the daily run. The type name is a safe
            # identifier; the (untrusted) message is omitted.
            return self._unknown_report(
                f"health window build failed ({type(exc).__name__})"
            )
        try:
            releases_all, releases = self._scope(health)
        except ReportError as exc:
            return self._unknown_report(str(exc))

        data = health.get("data") or {}
        slots = health_sparkline_slots(health)
        dev_release = releases_all[-1] if releases_all else None
        # The dev release (N) is developed on main; predecessors have release-* branches.
        branches = [
            "main",
            *[f"release-{release}" for release in releases if release != dev_release],
        ]
        release_set = set(releases)

        payload_rows = data.get("payload_blocking_jobs") or []
        status_map = self._fetch_payload_status(payload_rows, release_set)
        periodics = self._collect_periodics(data, release_set, slots, status_map)

        grouped = self._dashboard_presubmits(data, branches)
        evidence = self._presubmit_evidence(grouped)
        presubmits: dict[str, list[dict[str, Any]]] = {}
        under_observed: dict[str, list[dict[str, Any]]] = {}
        presubmit_throughput: dict[str, dict[str, Any]] = {}
        all_candidates: list[dict[str, Any]] = []
        for branch in branches:
            branch_jobs = grouped.get(branch, [])
            # Branch throughput (Gate 4's high/low split) is measured via the branch's most-active
            # required job over a fixed window, independent of the per-job classification window.
            representative = max(
                branch_jobs,
                key=lambda job: len(evidence.get(job["id"], {}).get("runs") or []),
                default=None,
            )
            has_runs = representative is not None and (
                evidence.get(representative["id"], {}).get("runs") or []
            )
            throughput = self._branch_throughput(
                representative if has_runs else None,
                (representative.get("name") or abbreviated_job(representative["id"]))
                if representative
                else "",
            )
            presubmit_throughput[branch] = throughput
            volume = throughput["volume"]
            rows: list[dict[str, Any]] = []
            unobserved: list[dict[str, Any]] = []
            for job in branch_jobs:
                ev = evidence[job["id"]]
                runs = ev.get("runs") or []
                organic = [run for run in runs if not run.get("is_probe")]
                probe = [run for run in runs if run.get("is_probe")]
                cls = classify_presubmit_funnel(
                    organic, self.as_of, volume=volume, probe_runs=probe
                )
                rows.append(
                    {
                        "job_id": job["id"],
                        "name": job.get("name") or abbreviated_job(job["id"]),
                        "target_release": job.get("target_release"),
                        "permafail": {
                            "class": cls["classification"],
                            "gate": cls["gate"],
                            "f": cls["f"],
                            "distinct_prs": cls["distinct_prs"],
                            "span_hours": cls["span_hours"],
                            "last_pass": cls["last_pass"],
                            "probe": cls["probe"],
                        },
                        "slo": self._slo_axis(job, _dashboard_has_data(job)),
                    }
                )
                if cls["classification"] == "candidate":
                    all_candidates.append(self._candidate(job, branch, cls, ev))
                elif cls["classification"] == "under-observed":
                    unobserved.append(
                        {
                            "job_id": job["id"],
                            "name": job.get("name") or abbreviated_job(job["id"]),
                            "reason": cls["reason"],
                        }
                    )
            presubmits[branch] = rows
            under_observed[branch] = unobserved

        candidates, candidate_overflow = bound_candidates(all_candidates)
        if candidate_overflow:
            self.source_failures.append(
                "candidate coverage overflow: published "
                f"{candidate_overflow['published']} of {candidate_overflow['total']} "
                "by configured-branch, job-ID priority"
            )

        release_blockers = [
            {
                "release": p["release"],
                "job_id": p["job_id"],
                "name": p["name"],
                "gate": p["gate"],
                # Enriched from the same periodic so Phase 1 renders each blocker and Phase 4 reads
                # its SLI with no cross-section join. Defensive .get -> a shape surprise degrades to
                # a null here, never a KeyError (this comprehension is outside collect's try/except).
                "streak_runs": (p.get("permafail") or {}).get("streak_runs"),
                "span_hours": (p.get("permafail") or {}).get("span_hours"),
                "rate": (p.get("slo") or {}).get("rate"),
                "below_slo": (p.get("slo") or {}).get("below_slo"),
                "trend": ((p.get("slo") or {}).get("trend") or {}).get("classification"),
                "prev": ((p.get("slo") or {}).get("trend") or {}).get("prev"),
                "blocking_state": (p.get("payload") or {}).get("blocking_state"),
                "blocked_payloads": (p.get("payload") or {}).get("blocked_payloads") or [],
                "last_accepted": (p.get("payload") or {}).get("last_accepted") or [],
            }
            for p in periodics
            if p["permafail"]["class"] == "permafailing"
        ]
        merge_queue_blockers = [
            {"branch": branch, "job_id": row["job_id"], "name": row["name"]}
            for branch in branches
            for row in presubmits[branch]
            if row["permafail"]["class"] == "permafailing"
        ]
        # Jobs already flagged as permafailing blockers (release or merge-queue) are tracked
        # there, not under periodics-health; mark them so chaibot excludes them deterministically.
        flagged_blocker_ids = {b["job_id"] for b in release_blockers} | {
            b["job_id"] for b in merge_queue_blockers
        }
        job_health: list[dict[str, Any]] = []
        for branch in branches:
            for row in presubmits[branch]:
                if row["slo"].get("below_slo"):
                    job_health.append(
                        {
                            "job_id": row["job_id"],
                            "name": row["name"],
                            "kind": "presubmit",
                            "branch_or_release": branch,
                            "rate": row["slo"].get("rate"),
                            "prev": (row["slo"].get("trend") or {}).get("prev"),
                            "trend": (row["slo"].get("trend") or {}).get("classification"),
                            "flagged_blocker": row["job_id"] in flagged_blocker_ids,
                        }
                    )
        for p in periodics:
            if p["slo"].get("below_slo"):
                job_health.append(
                    {
                        "job_id": p["job_id"],
                        "name": p["name"],
                        "kind": "periodic",
                        "branch_or_release": p["release"],
                        "rate": p["slo"].get("rate"),
                        "prev": (p["slo"].get("trend") or {}).get("prev"),
                        "trend": (p["slo"].get("trend") or {}).get("classification"),
                        "flagged_blocker": p["job_id"] in flagged_blocker_ids,
                        "history_url": p.get("history_url"),
                    }
                )
        # Phase-3's single tracked category: payload-blocking periodics below the category
        # threshold, excluding those already surfaced as permafailing release blockers.
        payload_blocking_below_category = [
            {
                "job_id": p["job_id"],
                "name": p["name"],
                "release": p["release"],
                "gate": p.get("gate"),
                "rate": (p.get("slo") or {}).get("rate"),
                "prev": ((p.get("slo") or {}).get("trend") or {}).get("prev"),
                "trend": ((p.get("slo") or {}).get("trend") or {}).get("classification"),
                "history_url": p.get("history_url"),
            }
            for p in periodics
            if p.get("gate") in {"release-payload", "both"}
            and (p.get("permafail") or {}).get("class") != "permafailing"
            and (p.get("slo") or {}).get("below_slo")
            and isinstance((p.get("slo") or {}).get("rate"), (int, float))
            and (p.get("slo") or {}).get("rate") < PAYLOAD_BELOW_CATEGORY_PERCENT
        ]
        # Every payload-blocking periodic's deterministic lifecycle state (see payload_category_state),
        # so Phase 4 closes a tracked sub-task only on affirmative recovery, never on mere absence from
        # the below-category set above (which also drops the unknown, moved-band, and promoted cases).
        payload_blocking_status = {
            p["job_id"]: payload_category_state(p)
            for p in periodics
            if p.get("gate") in {"release-payload", "both"}
        }
        flaky_tests = self._flaky_tests(data)

        self.source_failures = bound_messages(
            self.source_failures, "source failure(s)"
        )
        self.coverage_uncertainties = bound_messages(
            self.coverage_uncertainties, "coverage uncertainty item(s)"
        )
        document = {
            "schema_version": SCHEMA_VERSION,
            "source_revision": self.source_revision,
            "generated_at": format_rfc3339(self.as_of),
            "scope": {
                "state": (
                    "unknown"
                    if self.source_failures or self.coverage_uncertainties
                    else "complete"
                ),
                "releases": releases,
                "dev_release": releases_all[-1] if releases_all else None,
                "branches": branches,
                "source_failures": self.source_failures,
                "coverage_uncertainties": self.coverage_uncertainties,
                "candidate_overflow": candidate_overflow,
            },
            "presubmits": presubmits,
            "presubmit_candidates": {
                branch: [c for c in candidates if c["branch"] == branch]
                for branch in branches
            },
            "presubmit_throughput": presubmit_throughput,
            "under_observed": under_observed,
            "periodics": periodics,
            "incident_set": {
                "release_blockers": release_blockers,
                "merge_queue_blockers": merge_queue_blockers,
            },
            "flaky_tests": flaky_tests,
            "job_health_below_slo": job_health,
            "payload_blocking_below_category": payload_blocking_below_category,
            "payload_blocking_status": payload_blocking_status,
        }
        document["at_a_glance"] = compute_at_a_glance(document)
        # Comparison data is optional. Its inventory and limits must not affect triage.
        try:
            comparison = load_periodic_comparison(
                PERIODIC_REGISTRY_PATH, self.periodic_history_urls
            )
        except (OSError, UnicodeError, ReportError):
            comparison = None
        document["periodic_comparison"] = comparison
        if (
            len(json.dumps(document, separators=(",", ":")).encode("utf-8"))
            >= MAX_CANDIDATE_DOCUMENT_BYTES - 128  # Leave room for collection_id.
        ):
            del document["periodic_comparison"]
        document["collection_id"] = collection_id(document)
        self.html_report = render_html_report(document, None)
        try:
            validate_candidates_document(document)
        except ReportError as exc:
            return self._unknown_report(str(exc))
        return document

    def _unknown_report(self, failure: str) -> dict[str, Any]:
        """Fail-closed document: scope Unknown, no green verdicts, still valid + charted."""
        failure = bound_messages([failure], "source failure(s)")[0]
        document = {
            "schema_version": SCHEMA_VERSION,
            "source_revision": self.source_revision,
            "generated_at": format_rfc3339(self.as_of),
            "scope": {
                "state": "unknown",
                "releases": [],
                "dev_release": None,
                "branches": [],
                "source_failures": [failure],
                "coverage_uncertainties": [],
                "candidate_overflow": None,
            },
            "presubmits": {},
            "presubmit_candidates": {},
            "presubmit_throughput": {},
            "under_observed": {},
            "periodics": [],
            "incident_set": {"release_blockers": [], "merge_queue_blockers": []},
            "flaky_tests": [],
            "job_health_below_slo": [],
            "payload_blocking_below_category": [],
            "payload_blocking_status": {},
        }
        document["at_a_glance"] = compute_at_a_glance(document)
        document["collection_id"] = collection_id(document)
        self.html_report = render_html_report(document, None)
        return document

    # -- Sippy health-window builder (replaces the dashboard /windows/1w fetch) ----------------
    def _build_health(self, as_of: dt.datetime) -> dict[str, Any]:
        """Build the health-report/v2 envelope from the registry + Sippy, matching /windows/1w.

        Registry (dashboard /api/job-registry) -> plan (parity selection, in-scope releases) ->
        Sippy observation (/api/jobs/analysis, /api/jobs, /api/tests/recent_failures) -> evaluate
        (bin to rate/prev/trend + sparkline). A registry failure is fatal (-> Unknown report);
        a per-job Sippy failure degrades that row to Unknown with a coverage note.
        """
        jobs = self._fetch_job_registry()
        self.periodic_history_urls = {
            job["id"]: job.get("prow_job_history_url")
            for job in jobs
            if job.get("type") == "periodic"
        }
        plan = self._select_plan(jobs)
        index = {
            job["id"]: job
            for job in jobs
            if isinstance(job.get("id"), str)
        }
        cr_members = self._fetch_cr_membership(plan["releases"])
        targets = set(plan["analysis_targets"])
        cr_jobs: list[tuple[str, str]] = []
        seen_cr: set[tuple[str, str]] = set()
        for release in plan["releases"]:
            for prow in sorted(cr_members.get(release, ())):
                key = (release, prow)
                if key in seen_cr:
                    continue
                seen_cr.add(key)
                cr_jobs.append(key)
                targets.add(key)
        analyses = self._fetch_sippy_analyses(targets)
        recent = self._fetch_recent_failures()
        slot_keys = spark_slot_keys(as_of)
        presubmit_prow_names = {p["name"] for p in plan["presubmits"]}

        def metrics(
            release: str, prow: str
        ) -> tuple[Any, Any, Any, Any, Any, Any]:
            by_period = analyses.get((release, prow))
            summary = summarize_analysis(by_period, as_of)
            sparkline = analysis_sparkline(by_period, slot_keys, as_of)
            if summary is None:
                return None, None, None, None, None, sparkline
            return (
                summary["rate"],
                summary["prev"],
                summary["trend"],
                summary["runs"],
                summary["prev_runs"],
                sparkline,
            )

        job_rows: list[dict[str, Any]] = []
        for presubmit in plan["presubmits"]:
            ingest = bool(presubmit["sippy_ingestion_enabled"])
            if not ingest:
                # Not an analysis target: reproduce the dashboard's d==nil stub exactly so
                # _dashboard_has_data stays False for release-branch presubmits.
                rate, prev, trend, runs, prev_runs, spark = 0.0, 0.0, None, 0, 0, None
            else:
                rate, prev, trend, runs, prev_runs, spark = metrics(
                    "Presubmits", presubmit["name"]
                )
            job_rows.append(
                {
                    "id": presubmit["name"],
                    "prow": presubmit["name"],
                    "name": sippy_display_name(presubmit["name"]),
                    "target_branch": presubmit["target_branch"],
                    "target_release": presubmit["target_release"],
                    "rate": rate,
                    "prev": prev,
                    "trend": trend,
                    "runs": runs,
                    "prev_runs": prev_runs,
                    "sparkline": spark,
                    "sippy_ingestion_enabled": ingest,
                    "prow_job_history_url": presubmit["prow_job_history_url"],
                }
            )

        payload_rows: list[dict[str, Any]] = []
        for pj in plan["payload_jobs"]:
            rate, prev, trend, runs, prev_runs, spark = metrics(pj["release"], pj["name"])
            payload_rows.append(
                {
                    "id": pj["name"],
                    "prow": pj["name"],
                    "name": sippy_display_name(pj["name"]),
                    "release": pj["release"],
                    "rate": rate,
                    "prev": prev,
                    "trend": trend,
                    "runs": runs,
                    "prev_runs": prev_runs,
                    "sparkline": spark,
                    "prow_job_history_url": pj["prow_job_history_url"],
                    "participations": pj["participations"],
                }
            )

        cr_rows: list[dict[str, Any]] = []
        for release, prow in cr_jobs:
            rate, prev, trend, runs, prev_runs, spark = metrics(release, prow)
            job = index.get(prow) or {}
            cr_rows.append(
                {
                    "id": prow,
                    "prow": prow,
                    "name": sippy_display_name(prow),
                    "release": release,
                    "rate": rate,
                    "prev": prev,
                    "trend": trend,
                    "runs": runs,
                    "prev_runs": prev_runs,
                    "sparkline": spark,
                    "prow_job_history_url": job.get("prow_job_history_url") or "",
                }
            )

        return {
            "releases": plan["releases"],
            "data": {
                "sparkline_slots": slot_keys,
                "jobs": job_rows,
                "payload_blocking_jobs": payload_rows,
                "component_readiness_jobs": cr_rows,
                "alerts": build_sippy_alerts(recent, presubmit_prow_names),
            },
        }

    def _fetch_job_registry(self) -> list[dict[str, Any]]:
        """The full job inventory from the dashboard's /api/job-registry (a hard dependency)."""
        data = self.transport.get_json(f"{DASHBOARD_BASE}/api/job-registry")
        if not isinstance(data, dict) or not isinstance(data.get("jobs"), list):
            raise ReportError("job registry is not a {jobs: [...]} object")
        jobs = data["jobs"]
        if len(jobs) > MAX_SOURCE_JOBS:
            raise ReportError("job registry exceeds the configured job bound")
        # Drop (not fail the whole report on) a job with a missing/malformed id; everything
        # downstream keys on this id, and an unbounded/odd id would otherwise poison validation.
        return [
            job
            for job in jobs
            if isinstance(job, dict)
            and isinstance(job.get("id"), str)
            and JOB_ID_RE.fullmatch(job["id"])
        ]

    def _select_plan(self, jobs: list[dict[str, Any]]) -> dict[str, Any]:
        """Parity selection (required presubmits + blocking payload periodics), in-scope only.

        Mirrors the dashboard's reportplan but restricted up front to the supported release
        window so the Sippy fan-out only covers jobs the companion will actually use.
        """
        # Derive N from the required, e2e main-branch presubmits only, so an experimental or
        # non-required job targeting a future release cannot shift the whole scope window.
        main_targets = [
            job["presubmit"]["target_release"]
            for job in jobs
            if job.get("type") == "presubmit"
            and isinstance(job.get("presubmit"), dict)
            and job["presubmit"].get("required")
            and job.get("e2e_framework") not in (None, "", "none")
            and job["presubmit"].get("target_branch") == "main"
            and isinstance(job["presubmit"].get("target_release"), str)
            and RELEASE_RE.fullmatch(job["presubmit"]["target_release"])
            and job["presubmit"]["target_release"] not in EXCLUDED_RELEASES
        ]
        if DEVELOPMENT_RELEASE_OVERRIDE and RELEASE_RE.fullmatch(
            DEVELOPMENT_RELEASE_OVERRIDE
        ):
            dev = DEVELOPMENT_RELEASE_OVERRIDE
        elif main_targets:
            dev = max(main_targets, key=release_rank)
        else:
            raise ReportError(
                "cannot derive the dev release: no main-branch presubmit target in the registry"
            )
        dev_rank = release_rank(dev)
        if dev_rank < 0:
            raise ReportError(f"invalid dev release {dev!r}")
        window = [
            release
            for rank in range(dev_rank - SUPPORTED_PREDECESSORS, dev_rank + 1)
            if (release := release_from_rank(rank))
            and release not in EXCLUDED_RELEASES
            and RELEASE_RE.fullmatch(release)
        ]
        window_set = set(window)
        releases = sorted(window, key=release_rank)

        presubmits: list[dict[str, Any]] = []
        payload_jobs: list[dict[str, Any]] = []
        analysis_targets: set[tuple[str, str]] = set()
        for job in jobs:
            name = job.get("id")
            if job.get("type") == "presubmit":
                presubmit = job.get("presubmit")
                if not isinstance(presubmit, dict) or not presubmit.get("required"):
                    continue
                # Every REQUIRED presubmit gates the merge queue, so track it regardless of framework
                # (e2e or not -- verify/images/unit/lint included). N above stays e2e-anchored so a
                # non-e2e job cannot shift the scope window.
                target_release = presubmit.get("target_release")
                if not isinstance(target_release, str) or target_release not in window_set:
                    continue
                versions = job.get("versions")
                if isinstance(versions, list) and any(
                    v in EXCLUDED_RELEASES for v in versions
                ):
                    continue
                branch = presubmit.get("target_branch") or ""
                if target_release == dev and branch != "main":
                    continue
                if release_rank(target_release) > dev_rank:
                    continue
                sippy_ingestion = presubmit.get("sippy_ingestion")
                ingest = (
                    bool(sippy_ingestion.get("enabled"))
                    if isinstance(sippy_ingestion, dict)
                    else False
                )
                presubmits.append(
                    {
                        "name": name,
                        "target_branch": branch,
                        "target_release": target_release,
                        "sippy_ingestion_enabled": ingest,
                        "prow_job_history_url": job.get("prow_job_history_url") or "",
                    }
                )
                if ingest:
                    analysis_targets.add(("Presubmits", name))
            elif job.get("type") == "periodic":
                by_release: dict[str, list[dict[str, Any]]] = {}
                release_controller = job.get("release_controller")
                for participation in (
                    release_controller if isinstance(release_controller, list) else []
                ):
                    if not isinstance(participation, dict):
                        continue
                    stream = participation.get("stream")
                    verification = participation.get("verification")
                    if not isinstance(stream, dict) or not isinstance(verification, dict):
                        continue
                    if verification.get("role") != "blocking" or stream.get("end_of_life"):
                        continue
                    stream_release = stream.get("release")
                    if (
                        not isinstance(stream_release, str)
                        or stream_release not in window_set
                    ):
                        continue
                    by_release.setdefault(stream_release, []).append(
                        {
                            "stream_name": stream.get("name"),
                            "stream_kind": stream.get("kind"),
                            "architecture": stream.get("architecture"),
                            "verification_name": verification.get("name"),
                            "stream_sippy_url": stream.get("sippy_url"),
                            "release_status_url": stream.get("release_status_url"),
                        }
                    )
                for stream_release, participations in by_release.items():
                    # Sort (as the dashboard does) so the payload-context primary phase / links are
                    # deterministic when a job blocks several streams (e.g. ci + nightly) of a release.
                    participations.sort(
                        key=lambda p: (
                            p.get("stream_name") or "",
                            p.get("verification_name") or "",
                        )
                    )
                    payload_jobs.append(
                        {
                            "name": name,
                            "release": stream_release,
                            "participations": participations,
                            "prow_job_history_url": job.get("prow_job_history_url") or "",
                        }
                    )
                    analysis_targets.add((stream_release, name))

        presubmits.sort(key=lambda row: row["name"])
        payload_jobs.sort(key=lambda row: (row["release"], row["name"]))
        return {
            "dev_release": dev,
            "releases": releases,
            "presubmits": presubmits,
            "payload_jobs": payload_jobs,
            "analysis_targets": analysis_targets,
        }

    def _fetch_cr_membership(self, releases: list[str]) -> dict[str, set[str]]:
        """Per in-scope release, the standard-tier component-readiness periodics from Sippy."""
        members: dict[str, set[str]] = {}

        def fetch(release: str) -> tuple[str, Any]:
            url = f"{SIPPY_BASE}/api/jobs?" + urllib.parse.urlencode(
                {
                    "release": release,
                    "filter": sippy_filter(
                        "periodic-ci-openshift-hypershift-", "starts with", "and"
                    ),
                }
            )
            return release, self.transport.get_json(url)

        with concurrent.futures.ThreadPoolExecutor(max_workers=MAX_WORKERS) as executor:
            futures = [executor.submit(fetch, release) for release in releases]
            for future in futures:
                try:
                    release, data = future.result()
                except ReportError as exc:
                    self.coverage_uncertainties.append(
                        f"Sippy component-readiness membership: {exc}"
                    )
                    continue
                names: set[str] = set()
                if isinstance(data, list):
                    for item in data:
                        if not isinstance(item, dict):
                            continue
                        item_name = item.get("name")
                        variants = item.get("variants") or []
                        if (
                            isinstance(item_name, str)
                            and isinstance(variants, list)
                            and "JobTier:standard" in variants
                        ):
                            names.add(item_name)
                members[release] = names
        return members

    def _sippy_analysis_url(self, release: str, prow: str) -> str:
        start, boundary, end = sippy_analysis_window(self.as_of)
        return f"{SIPPY_BASE}/api/jobs/analysis?" + urllib.parse.urlencode(
            {
                "release": release,
                "filter": sippy_filter(prow, "equals", "or"),
                "period": "hour",
                "start": start,
                "boundary": boundary,
                "end": end,
            }
        )

    def _fetch_sippy_analyses(
        self, targets: set[tuple[str, str]]
    ) -> dict[tuple[str, str], dict[str, Any] | None]:
        """Per (release, job) by_period from /api/jobs/analysis. None marks an absent/failed fetch
        (-> Unknown); a present-but-empty analysis is kept as {} (-> a real 0% rate)."""
        results: dict[tuple[str, str], dict[str, Any] | None] = {}

        def fetch(target: tuple[str, str]) -> tuple[tuple[str, str], Any]:
            release, prow = target
            return target, self.transport.get_json(self._sippy_analysis_url(release, prow))

        with concurrent.futures.ThreadPoolExecutor(max_workers=MAX_WORKERS) as executor:
            futures = {executor.submit(fetch, target): target for target in targets}
            for future in futures:
                target = futures[future]
                try:
                    _, data = future.result()
                except ReportError as exc:
                    self.coverage_uncertainties.append(
                        f"Sippy analysis {target[1]} ({target[0]}): {exc}"
                    )
                    results[target] = None
                    continue
                by_period = data.get("by_period") if isinstance(data, dict) else None
                results[target] = by_period if isinstance(by_period, dict) else {}
        return results

    def _fetch_recent_failures(self) -> list[Any]:
        """Recent per-test failures (for the flake alerts) from /api/tests/recent_failures."""
        url = f"{SIPPY_BASE}/api/tests/recent_failures?" + urllib.parse.urlencode(
            {
                "release": "Presubmits",
                "period": "4h",
                "previousPeriod": "24h",
                "perPage": "50",
                "includeOutputs": "true",
            }
        )
        try:
            data = self.transport.get_json(url)
        except ReportError as exc:
            self.coverage_uncertainties.append(f"Sippy recent failures: {exc}")
            return []
        rows = data.get("rows") if isinstance(data, dict) else None
        return rows if isinstance(rows, list) else []

    def _scope(self, health: dict[str, Any]) -> tuple[list[str], list[str]]:
        """Supported releases from the dashboard envelope's own ascending release list.

        In-scope = the last supported_predecessors+1 (N plus that many predecessors),
        returned newest-first. No hardcoded list; the dashboard owns the N-x ordering.
        """
        releases_all = health.get("releases")
        if not isinstance(releases_all, list) or not releases_all:
            raise ReportError("dashboard envelope has no releases")
        clean: list[str] = []
        for release in releases_all:
            if not isinstance(release, str) or not RELEASE_RE.fullmatch(release):
                raise ReportError("dashboard releases contains an invalid entry")
            clean.append(release)
        scope = clean[-(SUPPORTED_PREDECESSORS + 1):]
        releases = sorted(scope, key=release_key, reverse=True)
        return clean, releases

    def _slo_axis(self, row: dict[str, Any], has_data: bool) -> dict[str, Any]:
        """Axis B: pass rate vs the SLO plus the confidence-aware WoW trend.

        rate is the dashboard passes/total (infra counted). No data -> Unknown (rate
        None, below_slo None), never a green 0%.
        """
        if not has_data:
            return {
                "rate": None,
                "below_slo": None,
                "trend": classify_wow_trend(None, None, None, None),
            }
        rate = row.get("rate")
        return {
            "rate": rate,
            "below_slo": (
                job_below_slo(rate) if isinstance(rate, (int, float)) else None
            ),
            "trend": classify_wow_trend(
                row.get("rate"),
                row.get("prev"),
                row.get("runs"),
                row.get("prev_runs"),
            ),
        }

    def _fetch_payload_status(
        self, payload_rows: list[Any], release_set: set[str]
    ) -> dict[tuple[str, str], dict[str, Any]]:
        """Per gated stream: newest tag + phase, last accepted tag, and the newest tag's
        per-job blocking verification states (context only).

        The dashboard carries no live payload status, so this makes two release-controller
        reads per unique (controller, stream): the tags list (GET .../tags, newest-first)
        and the newest tag's release info (GET .../release/{tag}, whose results.blockingJobs
        map gives each gate's state keyed by verification name). A per-stream failure yields
        an Unknown entry and never fails the report — payload status is context, not an
        Axis-A/B input, so a gap does not flip scope state.
        """
        targets: set[tuple[str, str]] = set()
        for row in payload_rows:
            if not isinstance(row, dict) or str(row.get("release") or "") not in release_set:
                continue
            for part in row.get("participations") or []:
                if not isinstance(part, dict):
                    continue
                stream = str(part.get("stream_name") or "")
                arch = str(part.get("architecture") or "")
                if not STREAM_NAME_RE.fullmatch(stream) or arch not in {"amd64", "multi"}:
                    continue
                base = (
                    MULTI_RELEASE_CONTROLLER_BASE
                    if arch == "multi"
                    else RELEASE_CONTROLLER_BASE
                )
                targets.add((base, stream))

        def fetch(base: str, stream: str) -> dict[str, Any]:
            payload = self.transport.get_json(
                f"{base}/api/v1/releasestream/{stream}/tags"
            )
            if not isinstance(payload, dict):
                raise ReportError("release tags payload is not an object")
            tags = payload.get("tags")
            if not isinstance(tags, list) or not tags or not isinstance(tags[0], dict):
                raise ReportError("release tags payload carries no tags")
            phase = str(tags[0].get("phase") or "")
            if phase not in PAYLOAD_PHASES:
                raise ReportError(f"unexpected payload phase {phase!r}")
            tag = _bounded_string(tags[0].get("name"), "tag", 255)
            last_accepted = None
            for entry in tags:
                if isinstance(entry, dict) and entry.get("phase") == "Accepted":
                    last_accepted = _bounded_string(entry.get("name"), "tag", 255)
                    break
            return {
                "phase": phase,
                "tag": tag,
                "last_accepted_tag": last_accepted,
                "blocking_states": self._fetch_blocking_states(base, stream, tag),
            }

        status: dict[tuple[str, str], dict[str, Any]] = {}
        with concurrent.futures.ThreadPoolExecutor(max_workers=MAX_WORKERS) as executor:
            futures = {
                executor.submit(fetch, base, stream): (base, stream)
                for base, stream in targets
            }
            for future, key in futures.items():
                try:
                    status[key] = future.result()
                except ReportError:
                    status[key] = {
                        "phase": "unknown",
                        "tag": None,
                        "last_accepted_tag": None,
                        "blocking_states": {},
                    }
        return status

    def _fetch_blocking_states(
        self, base: str, stream: str, tag: str
    ) -> dict[str, str]:
        """A tag's blockingJobs verification states, keyed by verification name.

        Read from the release-controller per-tag endpoint; a failure (or missing results)
        yields an empty map, which the caller treats as Unknown — never as not-blocking.
        """
        try:
            info = self.transport.get_json(
                f"{base}/api/v1/releasestream/{stream}/release/"
                f"{urllib.parse.quote(tag, safe='')}"
            )
        except ReportError:
            return {}
        results = info.get("results") if isinstance(info, dict) else None
        blocking = results.get("blockingJobs") if isinstance(results, dict) else None
        states: dict[str, str] = {}
        if isinstance(blocking, dict):
            for name, status in blocking.items():
                state = status.get("state") if isinstance(status, dict) else None
                if isinstance(name, str) and isinstance(state, str):
                    states[_bounded_string(name, "verification", 255)] = _bounded_string(
                        state, "state", 64
                    )
        return states

    def _payload_context(
        self,
        payload_row: dict[str, Any] | None,
        status_map: dict[tuple[str, str], dict[str, Any]],
    ) -> dict[str, Any]:
        """Payload context + blocking analysis for a periodic (context only).

        Two orthogonal questions, computed per participation from the pre-fetched per-stream
        status:
          Q1 (`blocking_state` / `blocked_payloads`) — is J *currently* holding up a live
             payload, and which? A gated stream's newest tag counts as blocked by J when
             J's blocking verification on it is not `Succeeded`; if that tag is nonetheless
             `Accepted`, it was shipped by a manual override (`overridden=True`).
          Q2 (`last_accepted`) — the newest `Accepted` tag per gated stream (independent of Q1).
        `phase`/`tag`/`release_status_url` are kept for the HTML/context (first participation
        with a known phase). A component-readiness-only periodic (no participations) is `no`.
        """
        empty = {
            "phase": "unknown",
            "tag": None,
            "release_status_url": "",
            "blocking_state": "no",
            "blocked_payloads": [],
            "last_accepted": [],
            "streams": [],
        }
        if not isinstance(payload_row, dict):
            return empty
        fallback_url = ""
        primary: dict[str, Any] | None = None
        blocked: list[dict[str, Any]] = []
        last_accepted: list[dict[str, Any]] = []
        streams: list[dict[str, Any]] = []
        any_unknown = False
        for part in payload_row.get("participations") or []:
            if not isinstance(part, dict):
                continue
            url = str(part.get("release_status_url") or "")
            valid_url = ""
            if url:
                try:
                    validate_public_url(url)
                    valid_url = url
                except ReportError:
                    valid_url = ""
            if valid_url and not fallback_url:
                fallback_url = valid_url
            stream = str(part.get("stream_name") or "")
            arch = str(part.get("architecture") or "")
            verification = str(part.get("verification_name") or "")
            if not STREAM_NAME_RE.fullmatch(stream) or arch not in {"amd64", "multi"}:
                # A blocking participation we cannot verify (no release controller for this arch,
                # or a malformed stream) is Unknown, never silently "not blocking".
                any_unknown = True
                continue
            base = (
                MULTI_RELEASE_CONTROLLER_BASE
                if arch == "multi"
                else RELEASE_CONTROLLER_BASE
            )
            link_base = valid_url or fallback_url
            streams.append({"name": stream, "url": link_base})
            status = status_map.get((base, stream))
            if not isinstance(status, dict):
                any_unknown = True
                continue
            phase = status.get("phase")
            tag = status.get("tag")
            if primary is None and phase and phase != "unknown":
                primary = {"phase": phase, "tag": tag, "release_status_url": link_base}
            accepted = status.get("last_accepted_tag")
            if accepted:
                last_accepted.append(
                    {
                        "stream": stream,
                        "tag": accepted,
                        "url": self._release_tag_url(link_base, accepted),
                    }
                )
            state = (status.get("blocking_states") or {}).get(verification)
            if not tag or state is None:
                any_unknown = True
                continue
            if state == "Succeeded":
                continue  # J passed this stream's newest payload -> not blocking it
            if state in ("Failed", "Pending"):
                blocked.append(
                    {
                        "stream": stream,
                        "tag": tag,
                        "overridden": phase == "Accepted",
                        "url": self._release_tag_url(link_base, tag),
                    }
                )
            else:
                any_unknown = True  # unexpected verification state
        if blocked:
            blocking_state = "yes"
        elif any_unknown:
            blocking_state = "unknown"
        else:
            blocking_state = "no"
        return {
            "phase": (primary or {}).get("phase", "unknown"),
            "tag": (primary or {}).get("tag"),
            "release_status_url": (primary or {}).get("release_status_url", fallback_url),
            "blocking_state": blocking_state,
            "blocked_payloads": blocked,
            "last_accepted": last_accepted,
            "streams": streams,
        }

    def _release_tag_url(self, stream_url: str, tag: str) -> str:
        """Per-tag release-controller page URL from a stream URL + tag name."""
        if not stream_url or not tag:
            return stream_url or ""
        return f"{stream_url.rstrip('/')}/release/{urllib.parse.quote(tag, safe='')}"

    def _collect_periodics(
        self,
        data: dict[str, Any],
        release_set: set[str],
        slots: list[str],
        status_map: dict[tuple[str, str], dict[str, Any]],
    ) -> list[dict[str, Any]]:
        """Blocking periodics = payload_blocking_jobs union component_readiness_jobs.

        The authoritative payload-blocker list; the nested periodics[] under presubmits
        are only a human-mapped subset and are deliberately not used here.
        """
        payload = {
            str(r.get("id")): r
            for r in (data.get("payload_blocking_jobs") or [])
            if isinstance(r, dict) and r.get("id")
        }
        comp = {
            str(r.get("id")): r
            for r in (data.get("component_readiness_jobs") or [])
            if isinstance(r, dict) and r.get("id")
        }
        ordered_ids: list[str] = []
        seen: set[str] = set()
        for job_id in list(payload) + list(comp):
            if job_id not in seen:
                seen.add(job_id)
                ordered_ids.append(job_id)
        result: list[dict[str, Any]] = []
        for job_id in ordered_ids:
            row = payload.get(job_id) or comp[job_id]
            release = str(row.get("release") or "")
            if release not in release_set:
                continue
            if job_id in payload and job_id in comp:
                gate = "both"
            elif job_id in payload:
                gate = "release-payload"
            else:
                gate = "component-readiness"
            cls = classify_periodic_sparkline(row.get("sparkline"), slots, self.as_of)
            if cls["classification"] == "unknown":
                self.coverage_uncertainties.append(
                    f"Dashboard {job_id}: periodic run history unavailable; "
                    "permafail class Unknown"
                )
            result.append(
                {
                    "job_id": job_id,
                    "name": row.get("name") or abbreviated_job(job_id),
                    "release": release,
                    "gate": gate,
                    "permafail": {
                        "class": cls["classification"],
                        "streak_runs": cls["streak_runs"],
                        "span_hours": cls["span_hours"],
                    },
                    "slo": self._slo_axis(row, _dashboard_has_data(row)),
                    "payload": self._payload_context(payload.get(job_id), status_map),
                    "series": sparkline_series(row.get("sparkline"), slots),
                    "history_url": str(row.get("prow_job_history_url") or ""),
                }
            )
        result.sort(
            key=lambda item: (
                tuple(-part for part in release_key(item["release"])),
                item["name"],
                item["job_id"],
            )
        )
        return result

    def _dashboard_presubmits(
        self,
        data: dict[str, Any],
        branches: list[str],
    ) -> dict[str, list[dict[str, Any]]]:
        """Group the dashboard presubmit rows by branch (already required, any framework, upstream)."""
        grouped: dict[str, list[dict[str, Any]]] = {branch: [] for branch in branches}
        for row in data.get("jobs") or []:
            if not isinstance(row, dict) or not row.get("id"):
                continue
            branch = row.get("target_branch")
            if branch in grouped:
                grouped[str(branch)].append(row)
        for rows in grouped.values():
            rows.sort(key=lambda row: str(row.get("id") or ""))
        return grouped

    def _presubmit_evidence(
        self,
        grouped: dict[str, list[dict[str, Any]]],
    ) -> dict[str, dict[str, Any]]:
        """Fetch ordered Prow run history for every presubmit (Axis A). Classification happens later in
        collect(), where the branch throughput needed by the funnel's Gate 4 is known."""
        evidence: dict[str, dict[str, Any]] = {}
        all_jobs = [job for rows in grouped.values() for job in rows]
        with concurrent.futures.ThreadPoolExecutor(max_workers=MAX_WORKERS) as executor:
            futures = {
                executor.submit(self._presubmit_history, job): job for job in all_jobs
            }
            for future, job in futures.items():
                try:
                    result = future.result()
                    for item in result["uncertainties"]:
                        self.coverage_uncertainties.append(f"Prow {job['id']}: {item}")
                    evidence[job["id"]] = result
                except ReportError as exc:
                    self.source_failures.append(f"Prow {job['id']}: {exc}")
                    evidence[job["id"]] = {
                        "runs": [],
                        "uncertainties": ["ordered presubmit history unavailable"],
                    }
        return evidence

    def _branch_throughput(
        self, representative: dict[str, Any] | None, representative_name: str
    ) -> dict[str, Any]:
        """Per-branch PR velocity over a fixed THROUGHPUT_WINDOW_BUSINESS_DAYS window, via the branch's
        most-active required job: distinct PR numbers / window -> high/low vs the derived HI cutoff.
        Probe PRs are excluded (synthetic). Stops early once the count clears HI (a firehose branch
        resolves in a page or two). A fetch gap degrades to 'low', never a crash."""
        window_start = minus_bdays(self.as_of, THROUGHPUT_WINDOW_BUSINESS_DAYS)
        clears_high = HIGH_THROUGHPUT_PRS_PER_BDAY * THROUGHPUT_WINDOW_BUSINESS_DAYS
        prs: set[str] = set()
        capped = False
        url = str((representative or {}).get("prow_job_history_url") or "")
        if url:
            page_url = url
            for _ in range(MAX_THROUGHPUT_PAGES):
                try:
                    text = self.transport.get_text(page_url)
                    page_rows, older, _ = parse_prow_history(text, page_url)
                except (NoDataError, ReportError):
                    break
                reached_old = False
                for row in page_rows:
                    started = row.get("_started")
                    if isinstance(started, dt.datetime) and started < window_start:
                        reached_old = True
                        continue
                    pulls = (row.get("Refs") or {}).get("pulls") or []
                    pull = pulls[0] if pulls else {}
                    if is_probe_pull(
                        str(pull.get("author") or ""), str(pull.get("title") or "")
                    ):
                        continue
                    key = _pull_number(pull) or str(pull.get("sha") or "")
                    if key:
                        prs.add(key)
                if len(prs) >= clears_high or reached_old or not older:
                    break
                page_url = older
            else:
                capped = True
        per_bd = (
            len(prs) / THROUGHPUT_WINDOW_BUSINESS_DAYS
            if THROUGHPUT_WINDOW_BUSINESS_DAYS
            else 0.0
        )
        return {
            "representative_job": representative_name,
            "distinct_prs": len(prs),
            "window_business_days": THROUGHPUT_WINDOW_BUSINESS_DAYS,
            "prs_per_business_day": round(per_bd, 2),
            "volume": "high" if per_bd >= HIGH_THROUGHPUT_PRS_PER_BDAY else "low",
            "capped": capped,
        }

    def _candidate(
        self,
        job: dict[str, Any],
        branch: str,
        cls: dict[str, Any],
        evidence: dict[str, Any],
    ) -> dict[str, Any]:
        """Bounded presubmit candidate for LLM triage (only the ambiguous middle, Gate 4)."""
        rate = job.get("rate") if _dashboard_has_data(job) else None
        runs = (evidence.get("runs") or [])[:MAX_SAMPLE_RUNS]
        # Deterministic counts for Phase 2 so the LLM judges only the signature, never arithmetic:
        # f = distinct failing PRs (the real-break bar); red_runs = FAILUREs among the sampled runs;
        # red_days_met = the red span has lasted >= D (the "red >= 2 days" incident-eligibility precondition).
        red_runs = sum(1 for r in runs if isinstance(r, dict) and r.get("state") == "FAILURE")
        span_hours = cls["span_hours"]
        red_days_met = (
            isinstance(span_hours, (int, float))
            and not isinstance(span_hours, bool)
            and span_hours >= PERMAFAIL_DURATION_HOURS
        )
        return {
            "candidate_id": candidate_id("presubmit", job["id"], branch),
            "kind": "presubmit",
            "job_id": job["id"],
            "name": job.get("name") or abbreviated_job(job["id"]),
            "release": job.get("target_release"),
            "branch": branch,
            "gate": cls["gate"],
            "classification": cls["classification"],
            "f": cls["f"],
            "distinct_prs": cls["distinct_prs"],
            "span_hours": span_hours,
            "last_pass": cls["last_pass"],
            "red_runs": red_runs,
            "red_days_met": red_days_met,
            "below_slo": job_below_slo(rate) if isinstance(rate, (int, float)) else False,
            "dashboard_rate": rate,
            "runs": runs,
            "coverage_uncertainties": evidence.get("uncertainties") or [],
        }

    def _flaky_tests(self, data: dict[str, Any]) -> list[dict[str, Any]]:
        """Per-test flake signal straight from the dashboard alerts section."""
        result: list[dict[str, Any]] = []
        for alert in data.get("alerts") or []:
            if not isinstance(alert, dict):
                continue
            name = alert.get("test_name")
            count = alert.get("failure_count")
            jobs = alert.get("jobs")
            if not isinstance(name, str) or not name:
                continue
            if isinstance(count, bool) or not isinstance(count, int) or count < 0:
                continue
            if not isinstance(jobs, list):
                jobs = []
            result.append(
                {
                    "test_name": name[:MAX_SOURCE_STRING],
                    "failure_count": count,
                    "jobs": [str(j)[:255] for j in jobs[:50] if isinstance(j, str)],
                }
            )
            if len(result) >= MAX_SOURCE_JOBS:
                break
        return result

    def _presubmit_history(self, job: dict[str, Any]) -> dict[str, Any]:
        url = str(job.get("prow_job_history_url") or "")
        if not url:
            raise ReportError("registry has no Prow history URL")
        rows: list[dict[str, Any]] = []
        page_url = url
        # Cover the wider of two horizons: the recent-pass + sustained-span span (so a >= D permafail
        # span is observable), and the staleness horizon (STALE_BUSINESS_DAYS can exceed that span
        # across a weekend, and G0 must see that the last run is older than it).
        window_start = min(
            self.as_of - dt.timedelta(hours=PERMAFAIL_DURATION_HOURS + GREEN_RECENCY_HOURS),
            minus_bdays(self.as_of, STALE_BUSINESS_DAYS + 1),
        )
        uncertainty: list[str] = []
        for _ in range(MAX_HISTORY_PAGES):
            try:
                text = self.transport.get_text(page_url)
            except NoDataError:
                if not rows:
                    return {"runs": [], "uncertainties": ["Prow history has no runs yet"]}
                uncertainty.append("older Prow history page has no data")
                break
            page_rows, older, page_uncertainties = parse_prow_history(text, page_url)
            uncertainty.extend(page_uncertainties)
            rows.extend(page_rows)
            starts = [
                row["_started"]
                for row in page_rows
                if isinstance(row.get("_started"), dt.datetime)
            ]
            if not older or (starts and min(starts) < window_start):
                break
            page_url = older
        else:
            uncertainty.append("Prow history pagination cap reached")

        relevant = []
        for row in rows:
            state = normalize_state(row.get("Result"))
            if state not in {"SUCCESS", "FAILURE", "ERROR", "ABORTED"}:
                continue
            completion = row.get("_completion")
            if (
                not isinstance(completion, dt.datetime)
                or not window_start <= completion < self.as_of
            ):
                continue
            refs = row.get("Refs") or {}
            pulls = refs.get("pulls") or []
            pull = pulls[0] if pulls else {}
            sha = str(pull.get("sha") or "")
            if not GIT_SHA_RE.fullmatch(sha):
                uncertainty.append(
                    f"run {row.get('ID') or '<unknown>'} lacks a canonical head SHA"
                )
                sha = ""
            relevant.append(
                {
                    "id": str(row.get("ID") or ""),
                    "started": format_rfc3339(row["_started"]),
                    "completed": format_rfc3339(completion),
                    "state": state,
                    "head_sha": sha,
                    "pr_number": _pull_number(pull),
                    "is_probe": is_probe_pull(
                        str(pull.get("author") or ""), str(pull.get("title") or "")
                    ),
                    "url": canonical_public_prow_run_url(
                        urllib.parse.urljoin(
                            f"https://{PROW_HOST}",
                            str(row.get("SpyglassLink") or ""),
                        )
                    ),
                }
            )
        relevant.sort(key=lambda row: parse_rfc3339(row["completed"]), reverse=True)
        refined = []
        for run in relevant[:3]:
            prowjob = self.transport.get_json(public_prowjob_url(run["url"]))
            if not isinstance(prowjob, dict):
                raise ReportError(f"public prowjob for {run['id']} is not an object")
            status = prowjob.get("status")
            spec = prowjob.get("spec")
            if not isinstance(status, dict) or not isinstance(spec, dict):
                raise ReportError(f"invalid public prowjob shape for {run['id']}")
            refs = spec.get("refs")
            if not isinstance(refs, dict):
                raise ReportError(f"invalid public prowjob refs for {run['id']}")
            pulls = refs.get("pulls")
            if not isinstance(pulls, list) or any(
                not isinstance(pull, dict) for pull in pulls
            ):
                raise ReportError(f"invalid public prowjob refs for {run['id']}")
            try:
                started = parse_rfc3339(str(status.get("startTime")))
            except ReportError as exc:
                raise ReportError(
                    f"invalid public prowjob timing for {run['id']}"
                ) from exc
            state = normalize_state(status.get("state"))
            if state not in {"SUCCESS", "FAILURE", "ABORTED", "ERROR"}:
                raise ReportError(f"invalid public prowjob state for {run['id']}")
            completion_value = status.get("completionTime")
            if completion_value:
                try:
                    completed = parse_rfc3339(str(completion_value))
                except ReportError as exc:
                    raise ReportError(
                        f"invalid public prowjob timing for {run['id']}"
                    ) from exc
            elif state == "ABORTED":
                completed = parse_rfc3339(run["completed"])
                uncertainty.append(
                    f"aborted run {run['id']} lacks completionTime; used history-derived completion"
                )
            else:
                uncertainty.append(
                    f"run {run['id']} lacks completionTime and was omitted"
                )
                continue
            pull = pulls[0] if pulls else {}
            run = {
                **run,
                "started": format_rfc3339(started),
                "completed": format_rfc3339(completed),
                "state": state,
                "head_sha": str(pull.get("sha") or run["head_sha"]) if pulls else run["head_sha"],
            }
            if pulls:
                run["pr_number"] = _pull_number(pull) or run.get("pr_number", "")
                run["is_probe"] = is_probe_pull(
                    str(pull.get("author") or ""), str(pull.get("title") or "")
                )
            if not GIT_SHA_RE.fullmatch(run["head_sha"]):
                uncertainty.append(f"run {run['id']} lacks a canonical head SHA")
                run["head_sha"] = ""
            if window_start <= completed < self.as_of:
                refined.append(run)
        relevant = refined + relevant[3:]
        relevant.sort(key=lambda row: parse_rfc3339(row["completed"]), reverse=True)
        if not relevant:
            uncertainty.append(
                "Prow history has no completed runs in the evaluation window"
            )
        return {"runs": relevant, "uncertainties": sorted(set(uncertainty))}


def parse_prow_history(
    text: str, page_url: str
) -> tuple[list[dict[str, Any]], str | None, list[str]]:
    match = ALL_BUILDS_RE.search(text)
    if not match:
        raise ReportError("Prow history page lacks allBuilds data")
    try:
        raw_rows = json.loads(match.group(1))
    except json.JSONDecodeError as exc:
        raise ReportError("Prow allBuilds is invalid JSON") from exc
    if not isinstance(raw_rows, list):
        raise ReportError("Prow allBuilds is not a list")
    rows = []
    nonterminal = 0
    for index, row in enumerate(raw_rows[:20]):
        if not isinstance(row, dict):
            raise ReportError(f"Prow allBuilds row {index} is not an object")
        for field in ("ID", "Started", "Duration", "Result", "SpyglassLink", "Refs"):
            if field not in row:
                raise ReportError(f"Prow allBuilds row {index} lacks {field}")
        refs = row.get("Refs")
        if not isinstance(refs, dict):
            raise ReportError(f"Prow allBuilds row {index} Refs is not an object")
        pulls = refs.get("pulls")
        if not isinstance(pulls, list) or any(
            not isinstance(pull, dict) for pull in pulls
        ):
            raise ReportError(
                f"Prow allBuilds row {index} pulls is not a list of objects"
            )
        state = normalize_state(row.get("Result"))
        if state not in {"SUCCESS", "FAILURE", "ABORTED", "ERROR"}:
            nonterminal += 1
            continue
        try:
            started = parse_rfc3339(str(row.get("Started")))
            duration_ns = int(row.get("Duration") or 0)
        except (ReportError, TypeError, ValueError):
            raise ReportError(f"Prow allBuilds row {index} has invalid timing")
        if not 0 <= duration_ns <= MAX_PROW_DURATION_NS:
            raise ReportError(f"Prow allBuilds row {index} duration is out of range")
        run_url = urllib.parse.urljoin(
            f"https://{PROW_HOST}", str(row.get("SpyglassLink") or "")
        )
        run_url = canonical_public_prow_run_url(run_url)
        rows.append(
            {
                **row,
                "_started": started,
                "_completion": started + dt.timedelta(microseconds=duration_ns / 1000),
            }
        )
    older_match = OLDER_LINK_RE.search(text)
    older = (
        urllib.parse.urljoin(page_url, html.unescape(older_match.group(1)))
        if older_match
        else None
    )
    if older:
        validate_public_url(older)
    uncertainties = (
        [f"Prow history omitted {nonterminal} nonterminal run(s)"]
        if nonterminal
        else []
    )
    return rows, older, uncertainties


def public_prowjob_url(prow_url: str) -> str:
    validate_run_evidence_url(prow_url)
    parsed = _parse_url(prow_url)
    prefix = "/view/gs/"
    if not parsed.path.startswith(prefix):
        raise ReportError("unexpected Prow run path")
    remainder = parsed.path[len(prefix) :]
    bucket, separator, object_path = remainder.partition("/")
    if not separator or bucket != PUBLIC_RESULTS_BUCKET:
        raise ReportError("unexpected Prow results bucket")
    url = f"https://storage.googleapis.com/{PUBLIC_RESULTS_BUCKET}/{object_path}/prowjob.json"
    validate_public_url(url)
    return url


def validate_verification_url(url: str) -> None:
    """Release verification evidence must be a canonical public Prow run."""
    validate_run_evidence_url(url)


def canonical_public_prow_run_url(url: str) -> str:
    """Normalize Prow's legacy public alias before emitting run evidence."""
    validate_public_url(url)
    parsed = _parse_url(url)
    alias = "/view/gs/test-platform-results/"
    if parsed.hostname == PROW_HOST and parsed.path.startswith(alias):
        parsed = parsed._replace(
            path=(f"/view/gs/{PUBLIC_RESULTS_BUCKET}/{parsed.path.removeprefix(alias)}")
        )
        url = urllib.parse.urlunparse(parsed)
    validate_run_evidence_url(url)
    return url


def validate_run_evidence_url(url: str, expected_id: str | None = None) -> None:
    """Run evidence must identify one canonical public Prow execution."""
    validate_public_url(url)
    parsed = _parse_url(url)
    decoded_path = urllib.parse.unquote(parsed.path)
    if decoded_path != parsed.path or parsed.query:
        raise ReportError("run URL is not a canonical public Prow result")
    logs_path = re.fullmatch(
        rf"/view/gs/{PUBLIC_RESULTS_BUCKET}/logs/"
        r"[A-Za-z0-9][A-Za-z0-9._-]{0,254}/[1-9][0-9]*",
        parsed.path,
    )
    presubmit_path = re.fullmatch(
        rf"/view/gs/{PUBLIC_RESULTS_BUCKET}/pr-logs/pull/"
        r"[A-Za-z0-9][A-Za-z0-9._-]{0,254}/[1-9][0-9]*/"
        r"[A-Za-z0-9][A-Za-z0-9._-]{0,254}/[1-9][0-9]*",
        parsed.path,
    )
    if parsed.hostname != PROW_HOST or not (logs_path or presubmit_path):
        raise ReportError("run URL is not a canonical public Prow result")
    run_id = parsed.path.rsplit("/", 1)[-1]
    if expected_id is not None and (
        not re.fullmatch(r"[1-9][0-9]*", expected_id) or run_id != expected_id
    ):
        raise ReportError("run URL does not match its run ID")


def _validate_string_list(
    value: Any, label: str, max_items: int, max_length: int
) -> list[str]:
    if not isinstance(value, list) or len(value) > max_items:
        raise ReportError(f"{label} must be a list of at most {max_items} strings")
    for item in value:
        if not isinstance(item, str) or len(item) > max_length:
            raise ReportError(f"{label} contains an invalid string")
    return value


def _validate_candidate_run(run: Any, kind: str, label: str) -> None:
    if not isinstance(run, dict):
        raise ReportError(f"{label} must be an object")
    identifier = _bounded_string(run.get("id"), f"{label}.id", 255)
    if not re.fullmatch(r"[A-Za-z0-9._-]+", identifier):
        raise ReportError(f"{label}.id has an invalid format")
    if run.get("state") not in {"SUCCESS", "FAILURE", "ABORTED", "ERROR"}:
        raise ReportError(f"{label}.state is invalid")
    timestamp_fields = (
        ("timestamp",) if kind == "periodic" else ("started", "completed")
    )
    for field in timestamp_fields:
        parse_rfc3339(run.get(field))
    head_sha = run.get("head_sha") or ""
    if not isinstance(head_sha, str) or (
        head_sha and not GIT_SHA_RE.fullmatch(head_sha)
    ):
        raise ReportError(f"{label}.head_sha is invalid")
    url = run.get("url") or ""
    if not isinstance(url, str):
        raise ReportError(f"{label}.url must be a string")
    if url:
        validate_run_evidence_url(url, identifier)
    payload_tag = run.get("payload_tag") or ""
    if not isinstance(payload_tag, str):
        raise ReportError(f"{label}.payload_tag must be a string")
    if payload_tag:
        _grammar_string(payload_tag, f"{label}.payload_tag", PAYLOAD_TAG_RE)


def flatten_presubmit_candidates(document: dict[str, Any]) -> list[dict[str, Any]]:
    groups = document.get("presubmit_candidates")
    if not isinstance(groups, dict):
        raise ReportError("presubmit_candidates must be an object grouped by branch")
    candidates: list[dict[str, Any]] = []
    for branch, items in groups.items():
        _grammar_string(branch, "presubmit candidate branch", BRANCH_RE)
        if not isinstance(items, list):
            raise ReportError(f"presubmit_candidates.{branch} must be a list")
        candidates.extend(items)
    return candidates


def _validate_slo(slo: Any, label: str) -> None:
    """Validate an Axis-B block: rate (or null), below_slo (bool or null), trend."""
    if not isinstance(slo, dict):
        raise ReportError(f"{label} must be an object")
    rate = slo.get("rate")
    if rate is not None:
        _validate_metric(rate, f"{label}.rate", 0, 100)
    below = slo.get("below_slo")
    if below is not None and not isinstance(below, bool):
        raise ReportError(f"{label}.below_slo must be boolean or null")
    trend = slo.get("trend")
    if not isinstance(trend, dict) or trend.get("classification") not in {
        "improving",
        "degrading",
        "stable",
        "insufficient",
    }:
        raise ReportError(f"{label}.trend.classification is invalid")


def _validate_periodic_comparison(comparison: Any) -> None:
    if not isinstance(comparison, dict):
        raise ReportError("periodic comparison must be an object")
    releases = _validate_string_list(
        comparison.get("releases"), "periodic comparison releases", 20, 16
    )
    if len(set(releases)) != len(releases) or any(
        not RELEASE_RE.fullmatch(version) for version in releases
    ):
        raise ReportError("invalid or duplicate periodic comparison release")
    jobs = comparison.get("jobs")
    if not isinstance(jobs, list) or len(jobs) > MAX_SOURCE_JOBS:
        raise ReportError("periodic comparison jobs must be a bounded list")
    seen: set[str] = set()
    for row in jobs:
        if not isinstance(row, dict) or (row.get("platform"), row.get("framework")) not in (
            MATRIX_GROUPS + RELEASE_DETAIL_GROUPS
        ):
            raise ReportError("invalid periodic comparison platform or framework")
        job_id = _grammar_string(row.get("job_id"), "periodic comparison job", JOB_ID_RE)
        job = RELEASE_PERIODIC_RE.fullmatch(job_id)
        if not job or job[1] not in releases or job_id in seen:
            raise ReportError("invalid or duplicate periodic comparison job")
        seen.add(job_id)
        url = row.get("history_url", "")
        if url != _periodic_history_link(job_id, url):
            raise ReportError("invalid periodic comparison job-history link")


def validate_candidates_document(document: Any) -> dict[str, Any]:
    """Validate the deterministic data document collect() emits (chaibot consumes it).

    Enforces JSON-serializability, a byte bound, the envelope identity, the two-axis
    class enums, and grammar/bounds on ids/branches/releases. Structural, not semantic:
    it never asserts a health verdict.
    """
    try:
        document_bytes = len(json.dumps(document, separators=(",", ":")).encode("utf-8"))
    except (TypeError, ValueError) as exc:
        raise ReportError("data document is not valid JSON data") from exc
    if document_bytes > MAX_CANDIDATE_DOCUMENT_BYTES:
        raise ReportError(f"data document exceeds {MAX_CANDIDATE_DOCUMENT_BYTES} bytes")
    if not isinstance(document, dict) or document.get("schema_version") != SCHEMA_VERSION:
        raise ReportError(f"data schema_version must be {SCHEMA_VERSION}")
    validate_source_revision(document.get("source_revision"))
    parse_rfc3339(document.get("generated_at"))
    _grammar_string(document.get("collection_id"), "collection_id", COLLECTION_ID_RE)
    if document.get("periodic_comparison") is not None:
        _validate_periodic_comparison(document["periodic_comparison"])

    scope = document.get("scope")
    if not isinstance(scope, dict) or scope.get("state") not in {"complete", "unknown"}:
        raise ReportError("scope must be a complete or unknown object")
    releases = _validate_string_list(scope.get("releases", []), "scope.releases", 20, 16)
    for release in releases:
        _grammar_string(release, "scope release", RELEASE_RE)
    branches = _validate_string_list(scope.get("branches", []), "scope.branches", 21, 100)
    for branch in branches:
        _grammar_string(branch, "scope branch", BRANCH_RE)
    _validate_string_list(
        scope.get("source_failures", []), "scope.source_failures", MAX_SOURCE_FAILURES, 1000
    )
    _validate_string_list(
        scope.get("coverage_uncertainties", []),
        "scope.coverage_uncertainties",
        MAX_SOURCE_FAILURES,
        1000,
    )

    presubmits = document.get("presubmits")
    if not isinstance(presubmits, dict) or set(presubmits) != set(branches):
        raise ReportError("presubmits groups must exactly match scope branches")
    for branch, rows in presubmits.items():
        if not isinstance(rows, list) or len(rows) > MAX_SOURCE_JOBS:
            raise ReportError(f"presubmits.{branch} must be a bounded list")
        for index, row in enumerate(rows):
            label = f"presubmits.{branch}[{index}]"
            if not isinstance(row, dict):
                raise ReportError(f"{label} must be an object")
            _grammar_string(row.get("job_id"), f"{label}.job_id", JOB_ID_RE)
            permafail = row.get("permafail")
            if not isinstance(permafail, dict) or permafail.get("class") not in {
                "permafailing",
                "candidate",
                "eliminated",
                "under-observed",
            }:
                raise ReportError(f"{label}.permafail.class is invalid")
            _validate_slo(row.get("slo"), f"{label}.slo")

    throughput = document.get("presubmit_throughput")
    if not isinstance(throughput, dict) or set(throughput) != set(branches):
        raise ReportError("presubmit_throughput groups must exactly match scope branches")
    for branch, block in throughput.items():
        if not isinstance(block, dict) or block.get("volume") not in {"high", "low"}:
            raise ReportError(f"presubmit_throughput.{branch} is invalid")

    unobserved = document.get("under_observed")
    if not isinstance(unobserved, dict) or set(unobserved) != set(branches):
        raise ReportError("under_observed groups must exactly match scope branches")
    for branch, rows in unobserved.items():
        if not isinstance(rows, list) or len(rows) > MAX_SOURCE_JOBS:
            raise ReportError(f"under_observed.{branch} must be a bounded list")
        for u_index, row in enumerate(rows):
            if not isinstance(row, dict):
                raise ReportError(f"under_observed.{branch}[{u_index}] must be an object")
            _grammar_string(
                row.get("job_id"), f"under_observed.{branch}[{u_index}].job_id", JOB_ID_RE
            )

    candidates = flatten_presubmit_candidates(document)
    if set(document["presubmit_candidates"]) != set(branches):
        raise ReportError("presubmit candidate groups must exactly match scope branches")
    if len(candidates) > MAX_CANDIDATES:
        raise ReportError(f"presubmit candidates exceed {MAX_CANDIDATES}")
    for index, candidate in enumerate(candidates):
        label = f"presubmit candidate {index}"
        if not isinstance(candidate, dict):
            raise ReportError(f"{label} must be an object")
        _grammar_string(
            candidate.get("candidate_id"), f"{label}.candidate_id", CANDIDATE_ID_RE
        )
        _grammar_string(candidate.get("job_id"), f"{label}.job_id", JOB_ID_RE)
        _grammar_string(candidate.get("branch"), f"{label}.branch", BRANCH_RE)
        runs = candidate.get("runs")
        if not isinstance(runs, list) or len(runs) > MAX_SAMPLE_RUNS:
            raise ReportError(f"{label}.runs must be a bounded list")
        for run_index, run in enumerate(runs):
            _validate_candidate_run(run, "presubmit", f"{label}.runs[{run_index}]")
        _validate_string_list(
            candidate.get("coverage_uncertainties", []),
            f"{label}.coverage_uncertainties",
            20,
            500,
        )

    periodics = document.get("periodics")
    if not isinstance(periodics, list) or len(periodics) > MAX_SOURCE_JOBS:
        raise ReportError("periodics must be a bounded list")
    identities: list[str] = []
    for index, item in enumerate(periodics):
        label = f"periodics[{index}]"
        if not isinstance(item, dict):
            raise ReportError(f"{label} must be an object")
        identities.append(_grammar_string(item.get("job_id"), f"{label}.job_id", JOB_ID_RE))
        _grammar_string(item.get("release"), f"{label}.release", RELEASE_RE)
        if item.get("gate") not in {"release-payload", "component-readiness", "both"}:
            raise ReportError(f"{label}.gate is invalid")
        permafail = item.get("permafail")
        if not isinstance(permafail, dict) or permafail.get("class") not in {
            "permafailing",
            "not_permafailing",
            "unknown",
        }:
            raise ReportError(f"{label}.permafail.class is invalid")
        _validate_slo(item.get("slo"), f"{label}.slo")
        payload = item.get("payload")
        if not isinstance(payload, dict):
            raise ReportError(f"{label}.payload must be an object")
        status_url = payload.get("release_status_url") or ""
        if not isinstance(status_url, str):
            raise ReportError(f"{label}.payload.release_status_url must be a string")
        if status_url:
            validate_public_url(status_url)
    if len(identities) != len(set(identities)):
        raise ReportError("periodics job identities must be unique")

    incident = document.get("incident_set")
    if not isinstance(incident, dict):
        raise ReportError("incident_set must be an object")
    for key in ("release_blockers", "merge_queue_blockers"):
        entries = incident.get(key)
        if not isinstance(entries, list) or len(entries) > MAX_SOURCE_JOBS:
            raise ReportError(f"incident_set.{key} must be a bounded list")
        for entry in entries:
            if not isinstance(entry, dict):
                raise ReportError(f"incident_set.{key} entry must be an object")
            _grammar_string(entry.get("job_id"), f"incident_set.{key} job_id", JOB_ID_RE)

    flaky = document.get("flaky_tests")
    if not isinstance(flaky, list) or len(flaky) > MAX_SOURCE_JOBS:
        raise ReportError("flaky_tests must be a bounded list")
    for index, alert in enumerate(flaky):
        if not isinstance(alert, dict) or not isinstance(alert.get("test_name"), str):
            raise ReportError(f"flaky_tests[{index}] is invalid")

    job_health = document.get("job_health_below_slo")
    if not isinstance(job_health, list) or len(job_health) > 2 * MAX_SOURCE_JOBS:
        raise ReportError("job_health_below_slo must be a bounded list")
    for index, entry in enumerate(job_health):
        if not isinstance(entry, dict) or entry.get("kind") not in {
            "presubmit",
            "periodic",
        }:
            raise ReportError(f"job_health_below_slo[{index}] is invalid")
        _grammar_string(
            entry.get("job_id"), f"job_health_below_slo[{index}].job_id", JOB_ID_RE
        )

    category = document.get("payload_blocking_below_category")
    if not isinstance(category, list) or len(category) > 2 * MAX_SOURCE_JOBS:
        raise ReportError("payload_blocking_below_category must be a bounded list")
    for index, entry in enumerate(category):
        if not isinstance(entry, dict):
            raise ReportError(f"payload_blocking_below_category[{index}] is invalid")
        _grammar_string(
            entry.get("job_id"),
            f"payload_blocking_below_category[{index}].job_id",
            JOB_ID_RE,
        )

    status = document.get("payload_blocking_status")
    if not isinstance(status, dict) or len(status) > 2 * MAX_SOURCE_JOBS:
        raise ReportError("payload_blocking_status must be a bounded object")
    for job_id, state in status.items():
        _grammar_string(job_id, "payload_blocking_status job_id", JOB_ID_RE)
        if state not in {
            "permafailing",
            "unknown",
            "recovered",
            "below_category",
            "above_category",
        }:
            raise ReportError(f"payload_blocking_status[{job_id}] is an invalid state")

    # at_a_glance: the deterministic scoreboard the tool emits and Phase 1 reads verbatim. Fail
    # closed (never let a phase render blanks) if it is missing/malformed now that chaibot relies on it.
    glance = document.get("at_a_glance")
    if not isinstance(glance, dict):
        raise ReportError("at_a_glance must be an object")

    def _count(value: Any, where: str) -> None:
        if isinstance(value, bool) or not isinstance(value, int) or value < 0:
            raise ReportError(f"{where} must be a non-negative integer")

    for ckey in (
        "release_blockers",
        "merge_queue_blockers",
        "candidates",
        "jobs_below_slo",
        "flaky_tests",
    ):
        _count(glance.get(ckey), f"at_a_glance.{ckey}")
    trend = glance.get("trend")
    if not isinstance(trend, dict):
        raise ReportError("at_a_glance.trend must be an object")
    for tkey in ("improving", "degrading", "stable", "insufficient"):
        _count(trend.get(tkey), f"at_a_glance.trend.{tkey}")

    # Release blockers are enriched -- Phase 1 renders them directly and Phase 4 reads the SLI, so
    # validate the fields they depend on. Merge-queue blockers are NOT enriched -- not checked here.
    for index, entry in enumerate(incident.get("release_blockers") or []):
        if entry.get("blocking_state") not in {"yes", "no", "unknown"}:
            raise ReportError(f"release_blockers[{index}].blocking_state is invalid")
        rate = entry.get("rate")
        if rate is not None and (
            isinstance(rate, bool) or not isinstance(rate, (int, float)) or not 0 <= rate <= 100
        ):
            raise ReportError(f"release_blockers[{index}].rate is invalid")
    return document


def _load_asset(name: str) -> str:
    path = (
        Path(__file__).resolve().parents[1] / "assets" / name
    )
    try:
        return path.read_text(encoding="utf-8")
    except OSError as exc:  # pragma: no cover - packaging error
        raise RuntimeError(f"unable to load asset {path}: {exc}") from exc


def sparkline_series(sparkline: Any, slots: list[str]) -> list[dict[str, Any]]:
    """Per-slot pass rate for charting (infra_fails excluded from testable)."""
    series: list[dict[str, Any]] = []
    if not isinstance(sparkline, list):
        return series
    for index, slot in enumerate(sparkline):
        timestamp = slots[index] if index < len(slots) else None
        if not isinstance(slot, list) or len(slot) != 4:
            series.append({"t": timestamp, "rate": None})
            continue
        _runs, passes, test_fails, _infra = slot
        testable = passes + test_fails
        rate = round(100.0 * passes / testable, 1) if testable else None
        series.append({"t": timestamp, "rate": rate})
    return series


def build_chart_svg(
    name: str,
    series: list[dict[str, Any]],
    slo: float,
    width: int = 380,
    height: int = 120,
) -> str:
    """Inline SVG sparkline of pass rate over time, with an SLO reference line."""
    margin = 24
    plot_w = width - 2 * margin
    plot_h = height - 2 * margin

    def y_for(rate: float) -> float:
        return margin + plot_h * (1 - rate / 100.0)

    count = len(series)
    points: list[tuple[float, float]] = []
    for index, slot in enumerate(series):
        rate = slot.get("rate")
        if isinstance(rate, (int, float)):
            x = margin + (plot_w * index / (count - 1) if count > 1 else plot_w / 2)
            points.append((x, y_for(rate)))
    polyline = (
        '<polyline fill="none" stroke="#1a73e8" stroke-width="2" points="'
        + " ".join(f"{x:.1f},{y:.1f}" for x, y in points)
        + '" />'
        if len(points) > 1
        else ""
    )
    dots = "".join(
        f'<circle cx="{x:.1f}" cy="{y:.1f}" r="2.5" fill="#1a73e8" />' for x, y in points
    )
    slo_y = y_for(slo)
    title = html.escape(name)
    return (
        f'<svg width="{width}" height="{height}" viewBox="0 0 {width} {height}" '
        f'role="img" aria-label="pass rate for {title}">'
        f'<rect x="{margin}" y="{margin}" width="{plot_w}" height="{plot_h}" '
        f'fill="#fafafa" stroke="#e2e2e2" />'
        f'<line x1="{margin}" y1="{slo_y:.1f}" x2="{margin + plot_w}" y2="{slo_y:.1f}" '
        f'stroke="#b26a00" stroke-dasharray="4 3" stroke-width="1" />'
        f"{polyline}{dots}</svg>"
    )


def _ann_text(text: Any) -> str:
    """Escape chaibot's free-form annotation text, preserving line breaks."""
    return "<br>".join(html.escape(line) for line in str(text or "").splitlines())


def _status_pill(pf_class: Any, below_slo: Any, rate: Any) -> str:
    if pf_class == "permafailing":
        return '<span class="pill red">permafailing</span>'
    if pf_class == "candidate":
        return '<span class="pill amber">candidate</span>'
    if pf_class == "under-observed":
        return '<span class="pill slate">under-observed</span>'
    if below_slo:
        return '<span class="pill amber">below SLO</span>'
    if isinstance(rate, (int, float)) and not isinstance(rate, bool):
        return '<span class="pill green">meeting SLO</span>'
    return '<span class="pill slate">unknown</span>'


def _trend_label(trend: Any) -> str:
    classification = trend.get("classification") if isinstance(trend, dict) else None
    return {
        "improving": "improving ↑",
        "degrading": "degrading ↓",
        "stable": "stable →",
        "insufficient": "insufficient",
    }.get(classification, "—")


def _rate_bar(rate: Any) -> str:
    if not isinstance(rate, (int, float)) or isinstance(rate, bool):
        return '<span class="mut">no data</span>'
    pct = max(0.0, min(100.0, float(rate)))
    color = (
        "var(--green)"
        if rate >= SLO_PASS_RATE_PERCENT
        else "var(--amber)" if rate >= 50 else "var(--red)"
    )
    return (
        '<span class="flex"><span class="bar">'
        f'<span style="width:{pct:.0f}%;background:{color}"></span></span>{rate:.0f}%</span>'
    )


def _release_sort_key(release: str) -> tuple[int, int]:
    return (
        tuple(-part for part in release_key(release))
        if RELEASE_RE.fullmatch(release)
        else (0, 0)
    )


def _presubmit_has_signal(row: dict[str, Any]) -> bool:
    """A presubmit row worth a table line: a real Axis-A verdict, below-SLO, or a rate.

    The dashboard emits a row for every planned presubmit across all branches, but only the
    development branch has Sippy ingestion, so release-branch presubmits come back with no
    rate/trend and often no Prow runs in the window. Those empty stubs are collapsed into a
    per-branch count rather than tabled, so the actionable rows are not drowned out.
    """
    pf = row.get("permafail") or {}
    slo = row.get("slo") or {}
    if pf.get("class") in ("permafailing", "candidate", "under-observed"):
        return True
    if slo.get("below_slo"):
        return True
    rate = slo.get("rate")
    return isinstance(rate, (int, float)) and not isinstance(rate, bool)


def compute_at_a_glance(document: dict[str, Any]) -> dict[str, Any]:
    """Deterministic scoreboard counts, computed once from the CI data the tool already holds.

    `collect` emits this into `data.json` and `_render_overview` reads it back, so chaibot's Slack
    summary (Phase 1) and the HTML scoreboard (Phase 5) are drawn from one tally and cannot diverge.
    CI-data only -- never touches Jira. Uses defensive `.get` so a partial document still counts.
    """
    incident = document.get("incident_set") or {}
    periodics = document.get("periodics") or []
    presubmits = document.get("presubmits") or {}
    candidates = document.get("presubmit_candidates") or {}

    trend = {"improving": 0, "degrading": 0, "stable": 0, "insufficient": 0}

    def _tally(rows: Any) -> None:
        for row in rows or []:
            cls = ((row.get("slo") or {}).get("trend") or {}).get("classification")
            trend[cls if cls in trend else "insufficient"] += 1

    _tally(periodics)
    for branch_rows in (presubmits or {}).values():
        _tally(branch_rows)

    return {
        "release_blockers": len(incident.get("release_blockers") or []),
        "merge_queue_blockers": len(incident.get("merge_queue_blockers") or []),
        "candidates": sum(len(v or []) for v in (candidates or {}).values()),
        "jobs_below_slo": len(document.get("job_health_below_slo") or []),
        "flaky_tests": len(document.get("flaky_tests") or []),
        "trend": trend,
    }


def _render_overview(document: dict[str, Any]) -> str:
    """At-a-glance scoreboard: the aggregates kept out of Slack live here, in the HTML.

    Reads the deterministic counts from the document's emitted `at_a_glance` block (recomputing them
    as a fallback when absent), so the HTML scoreboard and chaibot's Slack summary never disagree.
    """
    scope = document.get("scope") or {}
    glance = document.get("at_a_glance") or compute_at_a_glance(document)
    trend_counts = glance.get("trend") or {}

    metrics = [
        ("Release blockers", glance.get("release_blockers", 0)),
        ("Merge-queue blockers", glance.get("merge_queue_blockers", 0)),
        ("Candidates (triage)", glance.get("candidates", 0)),
        ("Jobs below SLO", glance.get("jobs_below_slo", 0)),
        ("Flaky tests", glance.get("flaky_tests", 0)),
        ("Trend improving", trend_counts.get("improving", 0)),
        ("Trend degrading", trend_counts.get("degrading", 0)),
        ("Trend stable", trend_counts.get("stable", 0)),
    ]
    rows = "".join(
        f"<tr><td>{html.escape(label)}</td><td>{count}</td></tr>"
        for label, count in metrics
    )
    sippy = html.escape(SIPPY_BASE)
    registry = html.escape(f"{DASHBOARD_BASE}/api/job-registry")
    releases = html.escape(", ".join(scope.get("releases") or []))
    gaps = len(scope.get("source_failures") or []) + len(
        scope.get("coverage_uncertainties") or []
    )
    scope_label = (
        "complete"
        if scope.get("state") == "complete"
        else (f"partial — {gaps} job(s) unassessed" if gaps else "partial")
    )
    return (
        "<section><h2>At a glance</h2>"
        "<table><thead><tr><th>Metric</th><th>Count</th></tr></thead><tbody>"
        f"{rows}</tbody></table>"
        f'<p class="mut">Coverage: {html.escape(scope_label)} · '
        f"releases {releases} · source of truth: "
        f'<a href="{sippy}">Sippy</a> · '
        f'inventory: <a href="{registry}">CI Health registry</a></p></section>'
    )


def _comparison_rate(rate: Any) -> str:
    if rate is None:
        return '<span class="mut">Configured, no data</span>'
    return _rate_bar(rate)


def _comparison_history(job: dict[str, str], label: str) -> str:
    job_id = html.escape(job["job_id"])
    url = job.get("history_url")
    if not url:
        return ""
    return f'<a href="{html.escape(url)}" title="{job_id}" aria-label="History for {job_id}">{label}</a>'


def _render_periodic_matrix(
    group: tuple[str, str],
    releases: list[str],
    jobs: list[tuple[str, str, dict[str, str]]],
    rates: dict[tuple[str, str], Any],
) -> str:
    families: dict[str, dict[str, dict[str, str]]] = defaultdict(dict)
    for release, suffix, job in jobs:
        families[suffix][release] = job
    title = html.escape(f"{group[0]} ({group[1]})")
    headers = "".join(
        f'<th scope="col">OCP {html.escape(release)}</th>' for release in releases
    )
    rows = []
    for suffix, by_release in sorted(families.items()):
        cells = []
        for release in releases:
            job = by_release.get(release)
            if job is None:
                cells.append('<td class="mut">Not configured</td>')
                continue
            job_id = job["job_id"]
            rate = _comparison_rate(rates.get((release, job_id)))
            link = _comparison_history(job, "Job history")
            history = f"<br>{link}" if link else ""
            cells.append(f'<td title="{html.escape(job_id)}">{rate}{history}</td>')
        rows.append(
            f'<tr><th scope="row"><code>{html.escape(suffix)}</code></th>{"".join(cells)}</tr>'
        )
    return (
        f'<details open><summary>{title}</summary><div class="comparison-scroll">'
        f'<table aria-label="{title} across releases"><thead><tr><th scope="col">Job family</th>'
        f'{headers}</tr></thead><tbody>{"".join(rows)}</tbody></table></div></details>'
    )


def _mce_job_family(suffix: str) -> str:
    variant = suffix.removeprefix("mce-e2e-").removeprefix("v2-")
    for prefix, label in (
        ("agent-", "Agent"),
        ("aws-", "AWS"),
        ("ibmz-", "IBM Z"),
        ("power-", "Power and mixed architecture"),
        ("x86-power-", "Power and mixed architecture"),
    ):
        if variant.startswith(prefix):
            return label
    return "Other MCE Agent jobs"


def _render_periodic_release_details(
    group: tuple[str, str],
    jobs: list[tuple[str, str, dict[str, str]]],
    rates: dict[tuple[str, str], Any],
) -> str:
    by_release: dict[str, dict[str, list[tuple[str, dict[str, str]]]]] = defaultdict(
        lambda: defaultdict(list)
    )
    for release, suffix, job in jobs:
        family = _mce_job_family(suffix) if group[0] == "MCE Agent" else ""
        by_release[release][family].append((suffix, job))
    title = html.escape(f"{group[0]} ({group[1]})")
    blocks = [f'<details><summary>{title} by release</summary>']
    for release in sorted(by_release, key=release_key, reverse=True):
        blocks.append(f'<h3>OCP {html.escape(release)}</h3>')
        for family, entries in sorted(by_release[release].items()):
            if family:
                blocks.append(f'<h4>{html.escape(family)}</h4>')
            rows = []
            for suffix, job in sorted(entries, key=lambda entry: entry[0]):
                job_id = job["job_id"]
                link = _comparison_history(job, html.escape(suffix)) or html.escape(suffix)
                rate = _comparison_rate(rates.get((release, job_id)))
                rows.append(
                    f'<tr><th scope="row" title="{html.escape(job_id)}"><code>{link}</code></th>'
                    f'<td>{rate}</td></tr>'
                )
            blocks.append(
                '<table><thead><tr><th scope="col">Job</th><th scope="col">Pass rate</th>'
                f'</tr></thead><tbody>{"".join(rows)}</tbody></table>'
            )
    return "".join(blocks) + "</details>"


def _render_periodic_comparison(
    comparison: dict[str, Any] | None, periodics: list[dict[str, Any]]
) -> str:
    heading = '<section id="periodic-comparison"><h2>Periodic jobs across releases</h2>'
    if comparison is None:
        return heading + '<p class="mut">The configured periodic registry is unavailable.</p></section>'
    rates = {}
    for periodic in periodics:
        slo = periodic.get("slo") or {}
        if (slo.get("trend") or {}).get("runs") != 0:
            rates[(periodic["release"], periodic["job_id"])] = slo.get("rate")
    groups: dict[tuple[str, str], list[tuple[str, str, dict[str, str]]]] = defaultdict(list)
    for job in comparison["jobs"]:
        match = RELEASE_PERIODIC_RE.fullmatch(job["job_id"])
        assert match is not None  # Validated when the comparison snapshot was read.
        release, suffix = match.groups()
        groups[(job["platform"], job["framework"])].append((release, suffix, job))
    releases = sorted(comparison["releases"], key=release_key, reverse=True)
    sections = [
        _render_periodic_matrix(group, releases, groups[group], rates)
        for group in MATRIX_GROUPS
        if group in groups
    ]
    sections += [
        _render_periodic_release_details(group, groups[group], rates)
        for group in RELEASE_DETAIL_GROUPS
        if group in groups
    ]
    if not sections:
        return heading + '<p class="mut">No jobs are configured for these comparisons.</p></section>'
    return heading + (
        '<p class="mut">Rows match the exact job suffix across releases. Pass rates use the '
        'observations already collected for this report.</p>'
        + "".join(sections) + "</section>"
    )


def render_html_report(
    document: dict[str, Any], annotations: dict[str, Any] | None = None
) -> str:
    """Rich, deterministic HTML report from the data document (+ chaibot annotations).

    The layout is fixed here (readable per-release tables with pass-rate bars, status
    pills, payload phase, and collapsible trend charts, plus presubmit and flaky-test
    tables). The only free-form content is chaibot's optional annotations: an overall
    summary, the incident narrative, and per-job notes -- everything else is deterministic.
    """
    ann = annotations or {}
    notes = ann.get("job_notes") or {}
    scope = document.get("scope") or {}
    periodics = document.get("periodics") or []
    presubmits = document.get("presubmits") or {}
    incident = document.get("incident_set") or {}
    flaky = document.get("flaky_tests") or []
    parts: list[str] = []
    parts.append(_render_overview(document))

    if isinstance(ann.get("summary"), str) and ann["summary"].strip():
        parts.append(
            f'<section><h2>Summary</h2><div class="callout">{_ann_text(ann["summary"])}</div></section>'
        )

    release_blockers = incident.get("release_blockers") or []
    merge_blockers = incident.get("merge_queue_blockers") or []
    incident_note = ann.get("incident")
    has_incident_note = isinstance(incident_note, str) and bool(incident_note.strip())
    # Render the incident whenever the companion found a permafailing blocker OR chaibot recommended one
    # in the annotation -- a Phase-2 real-break verdict or a merge-queue-handoff branch is incident-worthy
    # yet absent from incident_set, so gating only on incident_set would drop the recommendation.
    if release_blockers or merge_blockers or has_incident_note:
        items = [
            f'<li>Release blocker · OCP {html.escape(str(b.get("release")))} · '
            f'<code>{html.escape(str(b.get("name") or b.get("job_id")))}</code> '
            f'({html.escape(str(b.get("gate") or ""))})</li>'
            for b in release_blockers
        ] + [
            f'<li>Merge-queue blocker · {html.escape(str(b.get("branch")))} · '
            f'<code>{html.escape(str(b.get("name") or b.get("job_id")))}</code></li>'
            for b in merge_blockers
        ]
        item_list = f'<ul class="notes">{"".join(items)}</ul>' if items else ""
        narrative = f'<p>{_ann_text(incident_note)}</p>' if has_incident_note else ""
        parts.append(
            '<section><h2>Recommended incident '
            '<span class="count">recommended for the team</span></h2>'
            f'<div class="callout red">{item_list}{narrative}</div></section>'
        )
    else:
        parts.append(
            '<section><h2>Recommended incident</h2>'
            '<div class="callout green">No permafailing release or merge-queue blockers.</div></section>'
        )

    by_release: dict[str, list[dict[str, Any]]] = {}
    for periodic in periodics:
        by_release.setdefault(str(periodic.get("release") or "?"), []).append(periodic)
    for release in sorted(by_release, key=_release_sort_key):
        rows: list[str] = []
        charts: list[str] = []
        for periodic in sorted(
            by_release[release], key=lambda item: str(item.get("name") or "")
        ):
            pf = periodic.get("permafail") or {}
            slo = periodic.get("slo") or {}
            payload = periodic.get("payload") or {}
            phase = str(payload.get("phase") or "—")
            status_url = str(payload.get("release_status_url") or "")
            phase_cell = (
                f'<a href="{html.escape(status_url)}">{html.escape(phase)}</a>'
                if status_url
                else html.escape(phase)
            )
            rows.append(
                "<tr>"
                f'<td><code>{html.escape(str(periodic.get("name") or periodic.get("job_id")))}</code></td>'
                f'<td class="mut">{html.escape(str(periodic.get("gate") or ""))}</td>'
                f'<td>{_rate_bar(slo.get("rate"))}</td>'
                f'<td>{_status_pill(pf.get("class"), slo.get("below_slo"), slo.get("rate"))}</td>'
                f'<td class="mut">{html.escape(_trend_label(slo.get("trend")))}</td>'
                f'<td class="mut">{phase_cell}</td>'
                f'<td class="mut">{_ann_text(notes.get(str(periodic.get("job_id"))))}</td>'
                "</tr>"
            )
            charts.append(
                build_chart_svg(
                    str(periodic.get("name") or "job"),
                    periodic.get("series") or [],
                    SLO_PASS_RATE_PERCENT,
                )
            )
        table = (
            "<table><thead><tr><th>Job</th><th>Gate</th><th>Pass rate</th><th>Status</th>"
            "<th>Trend</th><th>Payload</th><th>Note</th></tr></thead><tbody>"
            + "".join(rows)
            + "</tbody></table>"
        )
        chart_block = (
            f'<details><summary>Trend charts ({len(charts)})</summary>{"".join(charts)}</details>'
            if charts
            else ""
        )
        parts.append(
            f'<section><h2>OCP {html.escape(release)} — release payloads '
            f'<span class="count">{len(rows)} periodics</span></h2>{table}{chart_block}</section>'
        )

    branch_blocks: list[str] = []
    for branch in scope.get("branches") or []:
        branch_rows = presubmits.get(branch) or []
        if not branch_rows:
            continue
        signal_rows = [row for row in branch_rows if _presubmit_has_signal(row)]
        quiet_rows = [row for row in branch_rows if not _presubmit_has_signal(row)]
        tp = (document.get("presubmit_throughput") or {}).get(branch) or {}
        tp_label = (
            f' <span class="count">{html.escape(str(tp.get("volume") or "?"))} · '
            f'{tp.get("prs_per_business_day", 0)} PRs/bd</span>'
            if tp
            else ""
        )
        block = f"<h3>{html.escape(branch)}{tp_label}</h3>"
        if signal_rows:
            trs = []
            for row in signal_rows:
                pf = row.get("permafail") or {}
                slo = row.get("slo") or {}
                failing = pf.get("f")
                failing_cell = (
                    f"{failing} PR(s)"
                    if isinstance(failing, int) and not isinstance(failing, bool) and failing
                    else ""
                )
                trs.append(
                    "<tr>"
                    f'<td><code>{html.escape(str(row.get("name") or row.get("job_id")))}</code></td>'
                    f'<td>{_status_pill(pf.get("class"), slo.get("below_slo"), slo.get("rate"))}</td>'
                    f'<td class="mut">{html.escape(failing_cell)}</td>'
                    f'<td>{_rate_bar(slo.get("rate"))}</td>'
                    f'<td class="mut">{_ann_text(notes.get(str(row.get("job_id"))))}</td>'
                    "</tr>"
                )
            block += (
                "<table><thead><tr><th>Job</th><th>Status</th><th>Failing PRs</th>"
                "<th>Pass rate</th><th>Note</th></tr></thead><tbody>"
                + "".join(trs)
                + "</tbody></table>"
            )
        else:
            block += '<p class="mut">No presubmits with window data.</p>'
        if quiet_rows:
            names = ", ".join(
                f'<code>{html.escape(str(row.get("name") or row.get("job_id")))}</code>'
                for row in quiet_rows
            )
            block += (
                f"<details><summary>{len(quiet_rows)} presubmit(s) eliminated or without window data</summary>"
                '<p class="mut">No Sippy-backed pass rate/trend (Sippy ingests the development '
                "branch only) and no runs in the Prow window; shown for completeness.</p>"
                f"<p>{names}</p></details>"
            )
        branch_blocks.append(block)
    if branch_blocks:
        parts.append(
            '<section><h2>Merge queue — required presubmits</h2>'
            + "".join(branch_blocks)
            + "</section>"
        )

    if flaky:
        trs = "".join(
            "<tr>"
            f'<td><code>{html.escape(str(alert.get("test_name")))}</code></td>'
            f'<td>{html.escape(str(alert.get("failure_count")))}</td>'
            f'<td class="mut">{html.escape(", ".join(str(j) for j in (alert.get("jobs") or [])))}</td>'
            "</tr>"
            for alert in flaky
        )
        parts.append(
            f'<section><h2>Flaky tests <span class="count">{len(flaky)}</span></h2>'
            "<table><thead><tr><th>Test</th><th>Failures</th><th>Jobs</th></tr></thead>"
            f"<tbody>{trs}</tbody></table></section>"
        )

    if "periodic_comparison" in document:
        parts.append(_render_periodic_comparison(document["periodic_comparison"], periodics))

    body = "\n".join(parts) if parts else "<section><p>No data.</p></section>"
    meta = (
        f'as of {html.escape(str(document.get("generated_at") or ""))} · '
        f'source {html.escape(str(document.get("source_revision") or ""))} · '
        f'evidence {html.escape(str(document.get("collection_id") or ""))} · '
        f'coverage {html.escape(str(scope.get("state") or ""))} · '
        f'releases {html.escape(", ".join(scope.get("releases") or []))}'
    )
    template = string.Template(_load_asset("report.html.tmpl"))
    return template.safe_substitute(
        generated_at=html.escape(str(document.get("generated_at") or "")),
        meta=meta,
        slo=f"{SLO_PASS_RATE_PERCENT:g}",
        body=body,
    )


def collect_command(args: argparse.Namespace) -> int:
    as_of = parse_rfc3339(args.as_of)
    source_revision = validate_source_revision(args.source_revision)
    if source_revision != checked_out_source_revision():
        raise ReportError("collect source revision does not match checked-out HEAD")
    transport: HTTPTransport | FixtureTransport
    if args.fixture_dir:
        transport = FixtureTransport(Path(args.fixture_dir))
    else:
        transport = HTTPTransport(timeout=args.timeout)
    collector = Collector(
        transport,
        as_of,
        source_revision,
        deadline_seconds=args.collection_deadline,
        max_requests=args.max_requests,
    )
    document = collector.collect()
    atomic_write(
        Path(args.data_out),
        json.dumps(document, indent=2, sort_keys=True) + "\n",
    )
    if args.html_out:
        atomic_write(Path(args.html_out), collector.html_report + "\n")
    return 0


def validate_annotations(annotations: Any) -> dict[str, Any]:
    """Validate chaibot's optional free-form report annotations (bounded; escaped on render)."""
    if annotations is None:
        return {}
    if not isinstance(annotations, dict):
        raise ReportError("annotations must be a JSON object")
    result: dict[str, Any] = {}
    for key in ("summary", "incident"):
        value = annotations.get(key)
        if value is not None:
            result[key] = _bounded_freeform(value, f"annotations.{key}", 4000)
    job_notes = annotations.get("job_notes")
    if job_notes is not None:
        if not isinstance(job_notes, dict) or len(job_notes) > MAX_SOURCE_JOBS:
            raise ReportError("annotations.job_notes must be a bounded object")
        result["job_notes"] = {
            str(job_id): _bounded_freeform(note, "annotations.job_notes value", 1000)
            for job_id, note in job_notes.items()
        }
    return result


def report_command(args: argparse.Namespace) -> int:
    """Render the rich HTML report from a data document plus optional chaibot annotations."""
    document = validate_candidates_document(load_json(Path(args.data), "data document"))
    annotations = (
        validate_annotations(load_json(Path(args.annotations), "annotations"))
        if args.annotations
        else {}
    )
    atomic_write(Path(args.html_out), render_html_report(document, annotations) + "\n")
    return 0


_BODIES_SECTION_RE = re.compile(r"^@@ (\S+)[ \t]*$")


def parse_bodies(text: str) -> dict[str, str]:
    """Parse a plain-text bodies file: ``@@ <key>`` lines separate the section bodies.

    A section's body is the lines until the next ``@@ <key>`` (or EOF), verbatim, with
    leading/trailing blank lines trimmed (internal blank lines kept). No escaping — the LLM
    authors multi-line Slack text directly. Nothing is stripped from body lines, so the file MUST
    NOT contain the teaching ``<-- ...`` annotations shown in the references.
    """
    sections: list[tuple[str, list[str]]] = []
    for line in text.splitlines():
        match = _BODIES_SECTION_RE.match(line)
        if match:
            sections.append((match.group(1), []))
        elif sections:
            sections[-1][1].append(line)
        elif line.strip():
            raise ReportError("bodies has content before the first `@@ <key>` section")
    if not sections:
        raise ReportError("bodies has no `@@ <key>` sections")
    bodies: dict[str, str] = {}
    for key, lines in sections:
        if key in bodies:
            raise ReportError(f"bodies has a duplicate section `@@ {key}`")
        bodies[key] = "\n".join(lines).strip("\n")
    return bodies


def _template_identifiers(template: string.Template) -> list[str]:
    """The identifiers a string.Template declares (``$name`` / ``${name}``). Equivalent to the
    Python 3.11+ ``Template.get_identifiers()``, implemented via ``Template.pattern`` so it also works
    on the Python 3.9 CI build-root image."""
    seen: list[str] = []
    for match in template.pattern.finditer(template.template):
        name = match.group("named") or match.group("braced")
        if name is not None and name not in seen:
            seen.append(name)
    return seen


def render_message(template_text: str, bodies: dict[str, str]) -> str:
    """Stamp a phase Slack message: fill $placeholders from bodies, divider bars verbatim.

    The template owns the hand-tuned divider bars and section headers; only ``$name`` tokens
    are substituted, so every bar survives exactly. Every placeholder the template declares MUST
    be supplied (so a dropped section can never post as a literal ``$placeholder``); a ``$`` inside
    a body value is inserted literally, never re-scanned.
    """
    template = string.Template(template_text)
    missing = sorted(set(_template_identifiers(template)) - set(bodies))
    if missing:
        raise ReportError(f"bodies is missing required sections: {', '.join(missing)}")
    return template.safe_substitute(bodies)


def render_message_command(args: argparse.Namespace) -> int:
    """Stamp a phase's Slack message from its committed template + chaibot-authored bodies."""
    path = Path(args.bodies)
    try:
        raw = path.read_bytes()
    except OSError as exc:
        raise ReportError(f"unable to read bodies {path}: {exc}") from exc
    if len(raw) > MAX_CANDIDATE_DOCUMENT_BYTES:
        raise ReportError(f"bodies {path} exceeds the {MAX_CANDIDATE_DOCUMENT_BYTES}-byte bound")
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise ReportError(f"bodies {path} is not valid UTF-8: {exc}") from exc
    message = render_message(_load_asset(f"phase-{args.phase}.slack.tmpl"), parse_bodies(text))
    if args.out:
        atomic_write(Path(args.out), message)
    else:
        sys.stdout.write(message)
    return 0


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    subparsers = parser.add_subparsers(dest="command", required=True)

    collect = subparsers.add_parser(
        "collect", help="collect deterministic public CI evidence"
    )
    collect.add_argument(
        "--as-of", required=True, help="report time as timezone-aware RFC3339"
    )
    collect.add_argument(
        "--source-revision",
        required=True,
        help="canonical checked-out 40-hex Git commit",
    )
    collect.add_argument(
        "--data-out", required=True, help="deterministic data document JSON output"
    )
    collect.add_argument(
        "--html-out", help="deterministic HTML trend report (charts) output"
    )
    collect.add_argument(
        "--timeout", type=float, default=20.0, help="per-request timeout in seconds"
    )
    collect.add_argument(
        "--collection-deadline",
        type=float,
        default=COLLECTION_DEADLINE_SECONDS,
        help="overall collection deadline in seconds",
    )
    collect.add_argument(
        "--max-requests",
        type=int,
        default=MAX_COLLECTION_REQUESTS,
        help="overall public request budget",
    )
    collect.add_argument(
        "--fixture-dir", help="offline regex-manifest fixture directory"
    )
    collect.set_defaults(func=collect_command)

    report = subparsers.add_parser(
        "report", help="render the HTML trend report from a saved data document"
    )
    report.add_argument("--data", required=True, help="data document JSON from collect")
    report.add_argument(
        "--annotations",
        help="optional chaibot annotations JSON (summary, incident, job_notes)",
    )
    report.add_argument("--html-out", required=True, help="HTML report output")
    report.set_defaults(func=report_command)

    render = subparsers.add_parser(
        "render-message",
        help="stamp a phase Slack message from its template + chaibot-authored bodies",
    )
    render.add_argument(
        "--phase", type=int, choices=range(1, 6), required=True, help="phase number (1-5)"
    )
    render.add_argument(
        "--bodies", required=True, help="plain-text bodies file: `@@ <key>` sections, one per placeholder"
    )
    render.add_argument("--out", help="output file (default: stdout)")
    render.set_defaults(func=render_message_command)
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    try:
        return int(args.func(args))
    except ReportError as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
