#!/usr/bin/env python3
"""Verify that paired Tekton PipelineRun files (PR-branch vs main-branch pipeline)
stay in sync.

Each pull-request PipelineRun that uses a local pipeline annotation
(pipelinesascode.tekton.dev/pipeline) has a paired "-from-main" variant that
resolves the same pipeline via a git resolver pointing at the main branch.
The two files in each pair MUST be identical except for the expected
differences:
  1. metadata.name  (different suffix)
  2. The pipelinesascode.tekton.dev/pipeline annotation (present vs absent)
  3. The CEL filter's pipeline-file guards (specific pathChanged() vs negated)
  4. spec.pipelineRef  (name-based vs git resolver)

The manifest checks only apply where the paired manifests are active: their
CEL expressions require target_branch == "main". When a base ref is supplied
by CI (Prow's PULL_BASE_REF, GitHub Actions' GITHUB_BASE_REF) or by
VERIFY_TEKTON_BASE_REF, the checks run only for main. For local runs there is
no base ref: the checked-out branch is the PR's head, not its target, so the
checks run when .tekton/ actually contains pairs (for example a feature
branch destined for main) and are skipped when it does not (a backport or
release branch, or the release-branch cleanup itself); main still fails when
its pairs are missing. An unknown ref fails closed. The unit tests in
verify-tekton-pipeline-pairs_test.py always run.

This script exits 0 if all pairs are consistent, 1 otherwise.
"""
import sys
import os
import re
import copy
import subprocess

# Requires PyYAML – available in most CI images; stdlib fallback not attempted.
try:
    import yaml
except ImportError:
    print("ERROR: PyYAML is required.  pip install pyyaml", file=sys.stderr)
    sys.exit(2)


REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
TEKTON_DIR = os.path.join(REPO_ROOT, ".tekton")

# The paired manifests are only active on the main branch, so the manifest
# checks are gated on the branch the change targets.
DEFAULT_BRANCH = "main"
BASE_REF_OVERRIDE_ENV = "VERIFY_TEKTON_BASE_REF"
CI_BASE_REF_ENVS = ("PULL_BASE_REF", "GITHUB_BASE_REF")

# Annotation key constants to reduce typo risk.
ANN_PIPELINE = "pipelinesascode.tekton.dev/pipeline"
ANN_CEL_EXPRESSION = "pipelinesascode.tekton.dev/on-cel-expression"

# Expected pipeline source for the git-resolver variant.
EXPECTED_GIT_RESOLVER = {
    "url": "https://github.com/openshift/hypershift.git",
    "revision": "main",
    "pathInRepo": ".tekton/pipelines/common-operator-build.yaml",
}


def find_pairs():
    """Return list of (original_path, from_main_path) tuples."""
    pairs = []
    for name in sorted(os.listdir(TEKTON_DIR)):
        if name.endswith("-pull-request.yaml"):
            from_main = name.replace("-pull-request.yaml",
                                     "-pull-request-from-main.yaml")
            from_main_path = os.path.join(TEKTON_DIR, from_main)
            if os.path.exists(from_main_path):
                pairs.append((os.path.join(TEKTON_DIR, name), from_main_path))
    return pairs


def find_orphaned_from_main():
    """Return list of -from-main filenames without a matching -pull-request.yaml."""
    orphans = []
    for name in sorted(os.listdir(TEKTON_DIR)):
        if name.endswith("-pull-request-from-main.yaml"):
            original = name.replace("-pull-request-from-main.yaml",
                                    "-pull-request.yaml")
            if not os.path.exists(os.path.join(TEKTON_DIR, original)):
                orphans.append(name)
    return orphans


def find_orphaned_pull_requests():
    """Return list of -pull-request.yaml filenames that have a local pipeline
    annotation but no matching -from-main.yaml counterpart."""
    orphans = []
    for name in sorted(os.listdir(TEKTON_DIR)):
        if name.endswith("-pull-request.yaml"):
            from_main = name.replace("-pull-request.yaml",
                                     "-pull-request-from-main.yaml")
            if not os.path.exists(os.path.join(TEKTON_DIR, from_main)):
                # Only flag as orphan if the file uses a local pipeline annotation.
                doc = load(os.path.join(TEKTON_DIR, name))
                annot = doc.get("metadata", {}).get("annotations", {})
                if ANN_PIPELINE in annot:
                    orphans.append(name)
    return orphans


def load(path):
    try:
        with open(path) as f:
            return yaml.safe_load(f)
    except (OSError, yaml.YAMLError) as exc:
        print(f"ERROR: failed to load {path}: {exc}", file=sys.stderr)
        sys.exit(1)


def _find_balanced_paren(text, start):
    """Return index past matching ')' for text[start]=='(', skipping string literals."""
    depth = 1
    i = start + 1
    in_str = None
    while i < len(text) and depth > 0:
        c = text[i]
        if in_str:
            if c == '\\' and i + 1 < len(text):
                i += 2
                continue
            if c == in_str:
                in_str = None
        else:
            if c in ('"', "'"):
                in_str = c
            elif c == '(':
                depth += 1
            elif c == ')':
                depth -= 1
        i += 1
    return i if depth == 0 else None


def normalise_cel(cel_text):
    """Strip path-trigger clauses from a CEL expression, leaving only the base
    conditions (event type, target branch) for cross-pair comparison.

    Handles five guard forms:
      1. Legacy wildcard:  && ".tekton/***".pathChanged()  (positive or negated)
      2. Specific negated: && !".tekton/<file>.yaml".pathChanged()
      3. PR-branch block:  && (".tekton/<a>".pathChanged() || ".tekton/<b>".pathChanged())
      4. Source-trigger OR block: && ("path".pathChanged() || ...)  with any paths
      5. Complex blocks:   && (files.all.exists(...) || "path".pathChanged() || ...)
    """
    if cel_text is None:
        return ""
    # 1. Remove legacy '.tekton/***' guard (positive or negated).
    normalized = re.sub(
        r'\s*&&\s*!?"\s*\.tekton/\*\*\*\s*"\.pathChanged\(\)\s*', ' ',
        cel_text,
    )
    # 2. Remove PR-branch guard block:
    #    && ("<common>".pathChanged() || "<self>".pathChanged())
    normalized = re.sub(
        r'\s*&&\s*\(\s*"\.tekton/[^"]+\.yaml"\.pathChanged\(\)\s*'
        r'\|\|\s*"\.tekton/[^"]+\.yaml"\.pathChanged\(\)\s*\)',
        ' ',
        normalized,
    )
    # 3. Remove specific negated guards: && !"<file>".pathChanged()
    normalized = re.sub(
        r'\s*&&\s*!"\.tekton/[^"]+\.yaml"\.pathChanged\(\)',
        ' ',
        normalized,
    )
    # 4+5. Remove remaining AND-connected parenthesized source-path blocks.
    #       Handles from-main files where the positive trigger group contains
    #       non-.tekton/ source paths or files.all.exists() expressions.
    #       Uses balanced-paren matching for nested expressions.
    normalized = _strip_and_paren_blocks(normalized)
    # Collapse whitespace for comparison.
    return " ".join(normalized.split())


def _strip_and_paren_blocks(text):
    """Strip && (...) blocks containing .pathChanged() or files.all.exists()."""
    result = []
    i = 0
    while i < len(text):
        if text[i:i + 2] == '&&':
            # Check if whitespace + '(' follows the &&
            j = i + 2
            while j < len(text) and text[j] in ' \t\n\r':
                j += 1
            if j < len(text) and text[j] == '(':
                end = _find_balanced_paren(text, j)
                if end is not None:
                    block = text[j:end]
                    if '.pathChanged()' in block or 'files.all.exists' in block:
                        # Consume leading whitespace before &&
                        while result and result[-1] in ' \t\n\r':
                            result.pop()
                        result.append(' ')
                        i = end
                        continue
        result.append(text[i])
        i += 1
    return ''.join(result)


def normalise_pipelineref(doc):
    """Return a copy of the doc with pipelineRef normalised out so we can
    compare the rest."""
    d = copy.deepcopy(doc)
    d.get("spec", {}).pop("pipelineRef", None)
    return d


def check_pair(orig_path, from_main_path):
    """Return list of error strings (empty = OK)."""
    errors = []
    orig = load(orig_path)
    fm = load(from_main_path)

    orig_name = os.path.basename(orig_path)
    fm_name = os.path.basename(from_main_path)

    # ---- 1.  Annotations ----
    orig_annot = dict(orig.get("metadata", {}).get("annotations", {}))
    fm_annot = dict(fm.get("metadata", {}).get("annotations", {}))

    # Original MUST have the pipeline annotation.
    if ANN_PIPELINE not in orig_annot:
        errors.append(f"{orig_name}: missing {ANN_PIPELINE} annotation")

    # From-main MUST NOT have the pipeline annotation.
    if ANN_PIPELINE in fm_annot:
        errors.append(f"{fm_name}: must NOT have {ANN_PIPELINE} annotation")

    # ---- 2.  CEL pipeline-file guards ----
    orig_cel = orig_annot.get(ANN_CEL_EXPRESSION, "")
    fm_cel = fm_annot.get(ANN_CEL_EXPRESSION, "")

    common_pipeline = ".tekton/pipelines/common-operator-build.yaml"
    orig_pipeline_file = f".tekton/{orig_name}"

    # PR-branch must trigger on common pipeline or self-file changes.
    if f'"{common_pipeline}".pathChanged()' not in orig_cel:
        errors.append(
            f"{orig_name}: CEL missing common pipeline guard "
            f"(\"{common_pipeline}\".pathChanged())"
        )
    if f'"{orig_pipeline_file}".pathChanged()' not in orig_cel:
        errors.append(
            f"{orig_name}: CEL missing self-file guard "
            f"(\"{orig_pipeline_file}\".pathChanged())"
        )

    # From-main must contain negated guards for both the common pipeline
    # and the corresponding PR-branch pipeline file.
    if f'!"{common_pipeline}".pathChanged()' not in fm_cel:
        errors.append(
            f"{fm_name}: CEL missing negated common pipeline guard "
            f"(!\"{common_pipeline}\".pathChanged())"
        )
    if f'!"{orig_pipeline_file}".pathChanged()' not in fm_cel:
        errors.append(
            f"{fm_name}: CEL missing negated PR-branch pipeline guard "
            f"(!\"{orig_pipeline_file}\".pathChanged())"
        )

    # After checking the specific guards, normalise both CEL expressions
    # (strip pipeline-file guard clauses) and verify the base expression
    # (event, target_branch, source-path triggers) matches.
    orig_normalised = normalise_cel(orig_cel)
    fm_normalised = normalise_cel(fm_cel)
    if orig_normalised != fm_normalised:
        errors.append(
            f"Normalised CEL mismatch between {orig_name} and {fm_name}: "
            f"source-path triggers differ after stripping pipeline-file guards"
        )

    # ---- 3.  Compare everything else (minus expected diffs) ----
    # Strip annotations we already checked.
    for key in (ANN_CEL_EXPRESSION, ANN_PIPELINE):
        orig_annot.pop(key, None)
        fm_annot.pop(key, None)

    if orig_annot != fm_annot:
        errors.append(
            f"Annotation mismatch (excluding CEL and pipeline) between "
            f"{orig_name} and {fm_name}"
        )

    # Labels must match.
    orig_labels = orig.get("metadata", {}).get("labels", {})
    fm_labels = fm.get("metadata", {}).get("labels", {})
    if orig_labels != fm_labels:
        errors.append(f"Label mismatch between {orig_name} and {fm_name}")

    # Namespace must match.
    if orig.get("metadata", {}).get("namespace") != fm.get("metadata", {}).get("namespace"):
        errors.append(f"Namespace mismatch between {orig_name} and {fm_name}")

    # ---- 4.  spec (minus pipelineRef) must match ----
    orig_spec_data = normalise_pipelineref(orig).get("spec", {})
    fm_spec_data = normalise_pipelineref(fm).get("spec", {})
    if orig_spec_data != fm_spec_data:
        differing = sorted(
            k for k in set(orig_spec_data) | set(fm_spec_data)
            if orig_spec_data.get(k) != fm_spec_data.get(k)
        )
        errors.append(
            f"spec mismatch (excluding pipelineRef) between "
            f"{orig_name} and {fm_name}: differing fields: {', '.join(differing)}"
        )

    # ---- 5.  Validate from-main pipelineRef uses git resolver ----
    fm_ref = fm.get("spec", {}).get("pipelineRef", {})
    if fm_ref.get("resolver") != "git":
        errors.append(f"{fm_name}: pipelineRef.resolver must be 'git'")
    else:
        params = {p["name"]: p["value"]
                  for p in fm_ref.get("params", [])}
        for key, expected in EXPECTED_GIT_RESOLVER.items():
            if params.get(key) != expected:
                errors.append(
                    f"{fm_name}: pipelineRef param '{key}' = {params.get(key)!r}, "
                    f"expected {expected!r}"
                )

    return errors


def _normalise_ref(ref):
    """Strip whitespace and a leading refs/heads/ from a branch reference."""
    ref = (ref or "").strip()
    prefix = "refs/heads/"
    if ref.startswith(prefix):
        ref = ref[len(prefix):]
    return ref


def resolve_base_ref():
    """Return (base_ref, source) for the change, or (None, None) if unknown.

    source is the environment variable that supplied an authoritative base
    ref, or "local" when the ref comes from the checked-out branch. Locally
    the checked-out branch is the PR's head, not its target, so callers must
    not treat "local" like a CI-provided base ref.
    """
    for env_var in (BASE_REF_OVERRIDE_ENV,) + CI_BASE_REF_ENVS:
        ref = _normalise_ref(os.environ.get(env_var))
        if ref:
            return ref, env_var

    try:
        completed = subprocess.run(
            ["git", "-C", REPO_ROOT, "rev-parse", "--abbrev-ref", "HEAD"],
            check=True,
            capture_output=True,
            text=True,
        )
    except (OSError, subprocess.CalledProcessError):
        return None, None

    # A detached HEAD (for example a CI merge checkout) resolves to "HEAD".
    ref = _normalise_ref(completed.stdout)
    if ref in ("", "HEAD"):
        return None, None
    return ref, "local"


def should_run_manifest_checks(base_ref, source, pairs):
    """Manifest checks apply only where the paired manifests are active.

    An authoritative base ref (CI or VERIFY_TEKTON_BASE_REF) is the PR's
    target, so run only for main. The local checked-out branch is the PR's
    head: run when the tree has pairs and skip when it does not, while main
    still fails if its pairs are missing. An unknown ref fails closed.
    """
    if base_ref is None:
        return True
    if source == "local":
        return bool(pairs) or base_ref == DEFAULT_BRANCH
    return base_ref == DEFAULT_BRANCH


def main():
    base_ref, source = resolve_base_ref()
    pairs = find_pairs()
    if not should_run_manifest_checks(base_ref, source, pairs):
        if source == "local":
            reason = (f"the checked-out branch {base_ref!r} has no "
                      f"-from-main pairs")
        else:
            reason = f"base ref {base_ref!r} is not {DEFAULT_BRANCH!r}"
        print(
            f"Skipping -from-main manifest checks: {reason}. The paired "
            f'manifests require target_branch == "{DEFAULT_BRANCH}"; set '
            f"{BASE_REF_OVERRIDE_ENV}={DEFAULT_BRANCH} to run them anyway."
        )
        sys.exit(0)
    if base_ref is None:
        print(
            "WARNING: cannot determine the base ref; running the -from-main "
            f"manifest checks. Set {BASE_REF_OVERRIDE_ENV} to override.",
            file=sys.stderr,
        )

    if not pairs:
        print("WARNING: no PipelineRun pairs found in .tekton/", file=sys.stderr)
        sys.exit(1)

    all_errors = []

    # Detect orphaned -from-main files without a matching pull-request file.
    for orphan in find_orphaned_from_main():
        all_errors.append(
            f"{orphan}: orphaned -from-main file with no matching "
            f"-pull-request.yaml"
        )

    # Detect pull-request files (with local pipeline annotation) that are
    # missing a matching -from-main counterpart.
    for orphan in find_orphaned_pull_requests():
        all_errors.append(
            f"{orphan}: pull-request file with local pipeline annotation "
            f"has no matching -from-main.yaml counterpart"
        )

    for orig, fm in pairs:
        print(f"Checking pair: {os.path.basename(orig)} <-> {os.path.basename(fm)}")
        errs = check_pair(orig, fm)
        all_errors.extend(errs)

    if all_errors:
        print(f"\n{len(all_errors)} error(s) found:", file=sys.stderr)
        for e in all_errors:
            print(f"  - {e}", file=sys.stderr)
        sys.exit(1)

    print(f"\nAll {len(pairs)} pipeline pair(s) are consistent.")
    sys.exit(0)


if __name__ == "__main__":
    main()
