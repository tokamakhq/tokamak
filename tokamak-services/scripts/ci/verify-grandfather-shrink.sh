#!/usr/bin/env bash
# Verifies that every grandfather file is monotone-shrinking vs the base
# branch. Plan §8. CI-enforced.
set -euo pipefail

name="verify-grandfather-shrink"

base_ref="${GITHUB_BASE_REF:-${BASE_REF:-main}}"

# Resolve base ref to something git can show. Prefer origin/<ref> when
# available (PR runs), fall back to bare ref (local), bail out clean if
# neither exists (fresh clone with no main).
resolved=""
if git rev-parse --verify --quiet "origin/${base_ref}" >/dev/null 2>&1; then
  resolved="origin/${base_ref}"
elif git rev-parse --verify --quiet "${base_ref}" >/dev/null 2>&1; then
  resolved="${base_ref}"
else
  echo "⚠ ${name}: base ref '${base_ref}' not found locally; skipping (this is expected on shallow clones with no remote)"
  echo "✓ ${name} clean"
  exit 0
fi

files=(
  services/core/grandfather/legacy_param.txt
  services/core/grandfather/nonstandard_auth.txt
  services/core/grandfather/forbidden_header_reads.txt
)

count_entries() {
  # stdin: file contents. Counts non-blank, non-comment lines.
  grep -vE '^\s*(#|$)' || true
}

violations=0
for f in "${files[@]}"; do
  if [ ! -f "$f" ]; then
    echo "✗ ${name}: missing file $f"
    violations=$((violations + 1))
    continue
  fi
  # git show <ref>:<path> exits non-zero when the path doesn't exist on
  # the ref. Treat that as a zero-line base (the file is brand new on
  # this branch, so "shrinkage" is undefined — we still gate growth from
  # the brand-new baseline of zero).
  if base_contents=$(git show "${resolved}:${f}" 2>/dev/null); then
    base_count=$(printf '%s' "$base_contents" | count_entries | wc -l | tr -d ' ')
  else
    base_count=0
  fi
  head_count=$(count_entries < "$f" | wc -l | tr -d ' ')
  if [ "$head_count" -gt "$base_count" ]; then
    # A new file added with non-zero entries is OK on the first commit
    # that introduces it; flag it only when the file existed on base.
    if [ "$base_count" -eq 0 ] && ! git cat-file -e "${resolved}:${f}" 2>/dev/null; then
      echo "  ${f}: new grandfather file (${head_count} initial entries) — allowed"
      continue
    fi
    echo "✗ ${name}: ${f} grew from ${base_count} -> ${head_count} entries vs ${resolved}"
    git diff "${resolved}" -- "$f" || true
    violations=$((violations + 1))
  fi
done

if [ "$violations" -gt 0 ]; then
  echo "✗ ${name}: ${violations} grandfather file(s) grew"
  exit 1
fi
echo "✓ ${name} clean"
