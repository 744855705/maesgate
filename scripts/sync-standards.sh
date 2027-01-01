#!/usr/bin/env bash
# Sync shared coding standards (code-advice) and worktrace skill/templates
# from shared/standards/ (single source of truth) into repo plugins & kits.
#
# Usage:
#   bash scripts/sync-standards.sh          # overwrite targets from shared/standards/
#   bash scripts/sync-standards.sh --check  # dry-run drift check (exit 1 on drift)
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SRC="$ROOT/shared/standards"

CHECK_MODE=0
for arg in "$@"; do
  case "$arg" in
    --check) CHECK_MODE=1 ;;
    -h|--help)
      echo "Usage: bash scripts/sync-standards.sh [--check]"
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument: $arg" >&2
      exit 2
      ;;
  esac
done

if [ ! -d "$SRC/code-advice" ] || [ ! -d "$SRC/worktrace" ]; then
  echo "ERROR: missing $SRC/code-advice or $SRC/worktrace" >&2
  exit 1
fi

DRIFT=0

check_file_equal() {
  local src_file="$1"
  local dst_file="$2"
  if [ ! -f "$dst_file" ] || ! cmp -s "$src_file" "$dst_file"; then
    echo "DRIFT: $dst_file differs from $src_file" >&2
    DRIFT=1
  fi
}

check_skill_tree() {
  local src_dir="$1"
  local dst_dir="$2"
  local exclude_file="${3:-}"
  local tmp_expected
  tmp_expected="$(mktemp -d)"
  cp -R "$src_dir/." "$tmp_expected/"
  if [ -n "$exclude_file" ]; then
    rm -f "$tmp_expected/$exclude_file"
  fi
  if [ ! -d "$dst_dir" ] || ! diff -rq "$tmp_expected" "$dst_dir" >/dev/null 2>&1; then
    echo "DRIFT: $dst_dir differs from $src_dir" >&2
    diff -rq "$tmp_expected" "$dst_dir" >&2 || true
    DRIFT=1
  fi
  rm -rf "$tmp_expected"
}

sync_skill_tree() {
  local src_dir="$1"
  local dst_dir="$2"
  rm -rf "$dst_dir"
  mkdir -p "$dst_dir"
  cp -R "$src_dir/." "$dst_dir/"
}

if [ "$CHECK_MODE" -eq 1 ]; then
  check_file_equal "$SRC/code-advice/standing-rule.md" "$ROOT/plugins/antigravity/rules/AGENTS.md"
  check_skill_tree "$SRC/code-advice" "$ROOT/plugins/antigravity/skills/code-advice" "standing-rule.md"
  check_skill_tree "$SRC/worktrace" "$ROOT/plugins/antigravity/skills/worktrace"

  check_file_equal "$SRC/code-advice/standing-rule.md" "$ROOT/architect-kit/core/rules/coding-standards.md"
  check_skill_tree "$SRC/code-advice" "$ROOT/architect-kit/core/skills/code-advice" "standing-rule.md"
  check_skill_tree "$SRC/worktrace" "$ROOT/architect-kit/core/skills/worktrace"

  check_file_equal "$SRC/code-advice/standing-rule.md" "$ROOT/executor-kit/rules/coding-standards.md"
  check_skill_tree "$SRC/code-advice" "$ROOT/executor-kit/skills/code-advice" "standing-rule.md"
  check_skill_tree "$SRC/worktrace" "$ROOT/executor-kit/skills/worktrace"

  check_skill_tree "$SRC/code-advice" "$ROOT/dsh-kit/skills/code-advice" "standing-rule.md"
  check_skill_tree "$SRC/worktrace" "$ROOT/dsh-kit/skills/worktrace"

  if [ "$DRIFT" -ne 0 ]; then
    echo "ERROR: shared/standards drift detected; run 'bash scripts/sync-standards.sh'" >&2
    exit 1
  fi
  echo "OK: shared/standards in sync across plugins/antigravity, architect-kit, executor-kit, dsh-kit"
  exit 0
fi

# 1. Antigravity plugin (native always-on rule + skills)
mkdir -p "$ROOT/plugins/antigravity/rules"
cp "$SRC/code-advice/standing-rule.md" "$ROOT/plugins/antigravity/rules/AGENTS.md"
sync_skill_tree "$SRC/code-advice" "$ROOT/plugins/antigravity/skills/code-advice"
rm -f "$ROOT/plugins/antigravity/skills/code-advice/standing-rule.md"
sync_skill_tree "$SRC/worktrace" "$ROOT/plugins/antigravity/skills/worktrace"

# 2. architect-kit/core (client-agnostic architect bundle)
mkdir -p "$ROOT/architect-kit/core/rules"
cp "$SRC/code-advice/standing-rule.md" "$ROOT/architect-kit/core/rules/coding-standards.md"
sync_skill_tree "$SRC/code-advice" "$ROOT/architect-kit/core/skills/code-advice"
rm -f "$ROOT/architect-kit/core/skills/code-advice/standing-rule.md"
sync_skill_tree "$SRC/worktrace" "$ROOT/architect-kit/core/skills/worktrace"

# 3. executor-kit (client-agnostic executor bundle)
mkdir -p "$ROOT/executor-kit/rules"
cp "$SRC/code-advice/standing-rule.md" "$ROOT/executor-kit/rules/coding-standards.md"
sync_skill_tree "$SRC/code-advice" "$ROOT/executor-kit/skills/code-advice"
rm -f "$ROOT/executor-kit/skills/code-advice/standing-rule.md"
sync_skill_tree "$SRC/worktrace" "$ROOT/executor-kit/skills/worktrace"

# 4. dsh-kit (DSH executor bundle)
sync_skill_tree "$SRC/code-advice" "$ROOT/dsh-kit/skills/code-advice"
rm -f "$ROOT/dsh-kit/skills/code-advice/standing-rule.md"
sync_skill_tree "$SRC/worktrace" "$ROOT/dsh-kit/skills/worktrace"

echo "Synced shared/standards -> plugins/antigravity, architect-kit, executor-kit, dsh-kit"
