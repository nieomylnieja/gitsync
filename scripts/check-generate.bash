#!/usr/bin/env bash

set -euo pipefail

repo_root=$(git rev-parse --show-toplevel)
tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT

# Copy current sources without Git metadata so linked worktrees stay isolated.
git -C "$repo_root" ls-files --cached --others --exclude-standard -z |
  while IFS= read -r -d '' file; do
    if [[ -f "$repo_root/$file" || -L "$repo_root/$file" ]]; then
      printf '%s\0' "$file"
    fi
  done |
  tar -C "$repo_root" --null -T - -cf - |
  tar -C "$tmp_dir" -xf -

git -C "$tmp_dir" init --quiet
git -C "$tmp_dir" add --all

just --justfile "$tmp_dir/justfile" --working-directory "$tmp_dir" generate

generated_paths=('*.go' '*.yaml' '*.yml' '*.json')
changed=$(git -C "$tmp_dir" diff --name-only -- "${generated_paths[@]}")
untracked=$(git -C "$tmp_dir" ls-files --others --exclude-standard -- "${generated_paths[@]}")
if [[ -n "$changed" || -n "$untracked" ]]; then
  printf 'Generated files differ from current sources:\n%s\n%s\n' "$changed" "$untracked" >&2
  exit 1
fi

echo "Generated files match current sources."
