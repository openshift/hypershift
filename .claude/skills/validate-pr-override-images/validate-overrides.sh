#!/bin/bash
# validate-overrides.sh
# Parses a PR description for the override contract (branch: X.Y wants: PR-links),
# extracts override images from the diff, and validates each image contains the claimed PRs.
# Usage: ./validate-overrides.sh <pr-number> [repo]

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../../.." && pwd)"

if [[ $# -lt 1 || $# -gt 2 ]]; then
  echo "Usage: $0 <pr-number> [repo]" >&2
  exit 2
fi

PR="$1"
GH_REPO="${2:-openshift/hypershift}"

echo "=== Validating CPO override images for PR #${PR} ==="
echo ""

OVERRIDES_PATH="hypershift-operator/controlplaneoperator-overrides/assets/overrides.yaml"

# override_entries_unchanged succeeds only when it can show that the PR's
# overrides.yaml holds the same override entries as at the merge base, so the PR
# cannot change which CPO image the operator selects. It loads both versions with
# hack/compare-cpo-overrides, which decodes them strictly with the operator's
# types and compares each platform's ordered entries; comments, formatting and
# testing blocks are ignored. Any failure (API, missing Go, decode error) returns
# non-zero, so the full contract check below still runs.
override_entries_unchanged() {
  local base_sha head_sha merge_base tmp rc
  base_sha=$(gh pr view "$PR" --repo "$GH_REPO" --json baseRefOid -q .baseRefOid) || return 1
  head_sha=$(gh pr view "$PR" --repo "$GH_REPO" --json headRefOid -q .headRefOid) || return 1
  merge_base=$(gh api "repos/${GH_REPO}/compare/${base_sha}...${head_sha}" -q .merge_base_commit.sha) || return 1
  [[ -n "$merge_base" ]] || return 1
  tmp=$(mktemp -d)
  rc=1
  if gh api -H "Accept: application/vnd.github.raw" \
       "repos/${GH_REPO}/contents/${OVERRIDES_PATH}?ref=${merge_base}" >"$tmp/base.yaml" &&
     gh api -H "Accept: application/vnd.github.raw" \
       "repos/${GH_REPO}/contents/${OVERRIDES_PATH}?ref=${head_sha}" >"$tmp/head.yaml"; then
    echo "  Comparing ${OVERRIDES_PATH} at merge base ${merge_base:0:12} and head ${head_sha:0:12}"
    (cd "$REPO_ROOT" && go run ./hack/compare-cpo-overrides "$tmp/base.yaml" "$tmp/head.yaml") && rc=0
  fi
  rm -rf "$tmp"
  return $rc
}

# Step 0: Skip the contract when no override entry changed
echo "--- Step 0: Comparing override entries with the merge base ---"
if override_entries_unchanged; then
  echo ""
  echo "No override entry was added, changed, removed or reordered; no images to validate."
  exit 0
fi
echo "  Override entries changed (or could not be compared); validating the contract."
echo ""

# Step 1: Parse PR description for the contract
echo "--- Step 1: Parsing PR description ---"
BODY=$(gh pr view "$PR" --repo "$GH_REPO" --json body -q .body | tr -d '\r')

BRANCH_LIST=""
FOUND_LINES=0
in_code_block=false

while IFS= read -r line; do
  if [[ "$line" == '```'* ]]; then
    if $in_code_block; then
      in_code_block=false
    else
      in_code_block=true
    fi
    continue
  fi
  if $in_code_block; then
    continue
  fi

  lower_line=$(echo "$line" | tr '[:upper:]' '[:lower:]')
  if [[ ! "$lower_line" == *branch:*wants:* ]]; then
    continue
  fi

  branch=$(echo "$line" | sed -n 's/^[[:space:]]*[bB][rR][aA][nN][cC][hH]:[[:space:]]*\([0-9]*\.[0-9]*\)[[:space:]]*[wW][aA][nN][tT][sS]:[[:space:]]*\(.*\)$/\1/p')
  wants=$(echo "$line" | sed -n 's/^[[:space:]]*[bB][rR][aA][nN][cC][hH]:[[:space:]]*[0-9]*\.[0-9]*[[:space:]]*[wW][aA][nN][tT][sS]:[[:space:]]*\(.*\)$/\1/p')

  if [[ -n "$branch" && -n "$wants" ]]; then
    FOUND_LINES=$((FOUND_LINES + 1))
    pr_numbers=""
    for url in $(echo "$wants" | tr ',' ' '); do
      url=$(echo "$url" | xargs)
      num=$(echo "$url" | grep -oE '[0-9]+$' || true)
      if [[ -n "$num" ]]; then
        if [[ -n "$pr_numbers" ]]; then
          pr_numbers="$pr_numbers $num"
        else
          pr_numbers="$num"
        fi
      fi
    done
    if [[ -z "$pr_numbers" ]]; then
      echo "ERROR: branch $branch has 'wants:' but no valid PR numbers could be parsed"
      exit 1
    fi
    BRANCH_LIST="${BRANCH_LIST}${branch}=${pr_numbers}
"
    echo "  branch $branch wants PRs: $pr_numbers"
  fi
done <<< "$BODY"

if [[ $FOUND_LINES -eq 0 ]]; then
  echo ""
  echo "ERROR: No 'branch: X.Y wants: <PR-links>' lines found in PR description."
  echo ""
  echo "The PR description must include lines like:"
  echo "  branch: 4.19 wants: https://github.com/openshift/hypershift/pull/1234"
  echo "  branch: 4.20 wants: https://github.com/openshift/hypershift/pull/1234, https://github.com/openshift/hypershift/pull/5678"
  exit 1
fi

echo ""

# Step 2: Extract images per branch from the diff
echo "--- Step 2: Extracting override images from diff ---"
DIFF=$(gh pr diff "$PR" --repo "$GH_REPO")

# An entry is a list item with a version and a cpoImage. The version may be
# unquoted (4.20.15) or quoted ("4.20.15") and may be a glob pattern
# ("4.20.15-*"); the branch is the leading major.minor. An entry counts when
# either of its two lines is added in the diff, taking the unchanged counterpart
# from the context lines, so image-only and version-only changes are both
# collected.
IMAGE_LIST=""
pending_branch=""
pending_image=""
pending_changed=0

flush_override_entry() {
  if [[ -n "$pending_branch" && -n "$pending_image" && $pending_changed -eq 1 ]]; then
    entry="${pending_branch}=${pending_image}"
    if [[ "$IMAGE_LIST" != *"$entry"* ]]; then
      IMAGE_LIST="${IMAGE_LIST}${entry}
"
    fi
  fi
  pending_branch=""
  pending_image=""
  pending_changed=0
}

while IFS= read -r line; do
  # Hunk and file boundaries mean the diff elided lines between entries, so a
  # pending entry cannot continue across them. Flush it, otherwise a context
  # cpoImage line at the top of the next hunk is attributed to the previous
  # entry and its image gets validated against the wrong PRs.
  if [[ "$line" == "@@"* || "$line" == "diff --git "* ]]; then
    flush_override_entry
    continue
  fi

  diff_prefix="${line:0:1}"
  content="${line:1}"

  if [[ "$content" =~ ^[[:space:]]*-[[:space:]]*version:[[:space:]]*\"?([0-9]+\.[0-9]+)(\.[0-9]+)? ]]; then
    if [[ "$diff_prefix" == "-" ]]; then
      # Removed version line: the entry is being replaced or deleted.
      flush_override_entry
      continue
    fi
    flush_override_entry
    pending_branch="${BASH_REMATCH[1]}"
    if [[ "$diff_prefix" == "+" ]]; then
      pending_changed=1
    fi
    continue
  fi

  if [[ "$content" =~ ^[[:space:]]*cpoImage:[[:space:]]*(.*)$ ]]; then
    if [[ "$diff_prefix" == "-" ]]; then
      continue
    fi
    image="${BASH_REMATCH[1]}"
    image="${image%\"}"
    image="${image#\"}"
    image="$(echo "$image" | xargs)"
    if [[ -n "$image" ]]; then
      pending_image="$image"
      if [[ "$diff_prefix" == "+" ]]; then
        pending_changed=1
      fi
    fi
    continue
  fi
done <<< "$DIFF"
flush_override_entry

echo "$IMAGE_LIST" | while IFS= read -r entry; do
  if [[ -n "$entry" ]]; then
    branch="${entry%%=*}"
    image="${entry#*=}"
    echo "  branch $branch image: $image"
  fi
done

echo ""

# Step 3: Validate each (branch, image, PR) tuple
echo "--- Step 3: Validating images contain claimed PRs ---"
echo ""

echo "$BRANCH_LIST" | while IFS= read -r branch_entry; do
  if [[ -z "$branch_entry" ]]; then
    continue
  fi
  branch="${branch_entry%%=*}"
  prs="${branch_entry#*=}"

  branch_images=$(echo "$IMAGE_LIST" | grep "^${branch}=" | sed "s/^${branch}=//" | sort -u)

  if [[ -z "$branch_images" ]]; then
    echo "WARNING: branch $branch declared in description but no override images found in diff"
    echo "FAILURE_COUNT:1"
    continue
  fi

  echo "$branch_images" | while IFS= read -r image; do
    if [[ -z "$image" ]]; then
      continue
    fi
    echo "Image: $image (branch $branch)"
    for pr_num in $prs; do
      verify_output=$("$SCRIPT_DIR/verify-pr-in-image.sh" "$image" "$pr_num" "$REPO_ROOT" 2>&1) && verify_rc=0 || verify_rc=$?
      echo "$verify_output" | sed 's/^/    /'
      if echo "$verify_output" | tail -1 | grep -q "PASS"; then
        echo "  PR #${pr_num}: PASS"
        echo "PASS_COUNT:1"
      else
        echo "  PR #${pr_num}: FAIL"
        echo "FAILURE_COUNT:1"
      fi
    done
    echo ""
  done
done > /tmp/validate-overrides-output.$$

grep -v "COUNT:" /tmp/validate-overrides-output.$$
PASSES=$(grep -c "PASS_COUNT:" /tmp/validate-overrides-output.$$ || true)
FAILURES=$(grep -c "FAILURE_COUNT:" /tmp/validate-overrides-output.$$ || true)
rm -f /tmp/validate-overrides-output.$$

# Summary
echo "=== Summary ==="
echo "Passed: $PASSES"
echo "Failed: $FAILURES"

if [[ $FAILURES -gt 0 ]]; then
  echo ""
  echo "OVERALL: FAIL"
  exit 1
else
  echo ""
  echo "OVERALL: PASS"
fi
