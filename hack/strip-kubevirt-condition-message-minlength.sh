#!/usr/bin/env bash
# Cluster API's v1beta1 Condition type marks message with MinLength=1, while the
# field comment says the message may be empty. Kubevirt controllers call
# conditions.MarkTrue, which sets message to "". The generated CRD then rejects
# every KubevirtMachine status patch and the Ready condition stays stuck.
# Drop that minLength from the Kubevirt CRDs after controller-gen.
set -euo pipefail

dir=${1:-cmd/install/assets/cluster-api-provider-kubevirt}

strip_file() {
  local file=$1
  local tmp
  tmp=$(mktemp)
  awk '
    {
      if (drop && $0 ~ /minLength: 1/) {
        drop = 0
        next
      }
      if (drop && $0 ~ /type: string/) {
        drop = 0
      }
      print
      if ($0 ~ /message is a human readable message indicating details about the transition/) {
        drop = 1
      }
    }
  ' "$file" >"$tmp"

  if grep -q "message is a human readable message indicating details about the transition" "$file"; then
    local before after removed
    before=$(grep -c "minLength: 1" "$file" || true)
    after=$(grep -c "minLength: 1" "$tmp" || true)
    removed=$((before - after))
    if [[ "$removed" -gt 1 ]]; then
      echo "expected to remove at most 1 condition message minLength from ${file}, removed ${removed}" >&2
      rm -f "$tmp"
      exit 1
    fi
    if awk '
      /message is a human readable message indicating details about the transition/ { inmsg = 1 }
      inmsg && /minLength:/ { found = 1 }
      inmsg && /type: string/ { inmsg = 0 }
      END { exit found ? 1 : 0 }
    ' "$tmp"; then
      :
    else
      echo "condition message in ${file} still has minLength" >&2
      rm -f "$tmp"
      exit 1
    fi
  fi

  mv "$tmp" "$file"
}

shopt -s nullglob
for file in "$dir"/*.yaml; do
  strip_file "$file"
done
