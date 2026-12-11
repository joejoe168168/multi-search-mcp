#!/bin/sh
# Installs the SearchHub web-search skill for AI agents.
#   curl -fsSL {{BASE_URL}}/skill/install.sh | sh                  # Claude Code (~/.claude/skills)
#   curl -fsSL {{BASE_URL}}/skill/install.sh | sh -s -- DIR       # any skills folder, e.g. ~/.codex/skills
# The skill reads your key from the SEARCHHUB_API_KEY environment variable.
set -eu
BASE="{{BASE_URL}}"
ROOT="${1:-$HOME/.claude/skills}"
DIR="$ROOT/searchhub-web-search"
mkdir -p "$DIR/scripts"
curl -fsSL "$BASE/skill/SKILL.md" -o "$DIR/SKILL.md"
curl -fsSL "$BASE/skill/searchhub.py" -o "$DIR/scripts/searchhub.py"
chmod +x "$DIR/scripts/searchhub.py"
echo "Installed the SearchHub skill in $DIR"
if [ -z "${SEARCHHUB_API_KEY:-}" ]; then
  echo "Now set your key, for example in ~/.bashrc or ~/.zshrc:"
  echo "  export SEARCHHUB_API_KEY=shub_..."
fi
