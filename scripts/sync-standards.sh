#!/usr/bin/env bash
# Sync shared coding standards (code-advice) and worktrace skill/templates
# from shared/standards/ (single source of truth) into repo plugins & kits.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SRC="$ROOT/shared/standards"

if [ ! -d "$SRC/code-advice" ] || [ ! -d "$SRC/worktrace" ]; then
  echo "ERROR: missing $SRC/code-advice or $SRC/worktrace" >&2
  exit 1
fi

sync_skill_tree() {
  local src_dir="$1"
  local dst_dir="$2"
  rm -rf "$dst_dir"
  mkdir -p "$dst_dir"
  cp -R "$src_dir/." "$dst_dir/"
}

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
