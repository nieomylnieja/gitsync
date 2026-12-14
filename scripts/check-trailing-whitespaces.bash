#!/usr/bin/env bash

set -euo pipefail

git ls-files --cached --others --exclude-standard -z | (
  found=0
  while IFS= read -r -d '' file; do
    case "$file" in
    *.ico | *.png | *.desc | *.gif) continue ;;
    esac
    if [[ ! -f "$file" ]]; then
      continue
    fi

    line_number=0
    while IFS= read -r line || [[ -n "$line" ]]; do
      line_number=$((line_number + 1))
      if [[ "$line" == *' ' ]]; then
        if ((found == 0)); then
          echo "Trailing whitespaces found!" >&2
        fi
        printf '%s:%s\n' "$file" "$line_number" >&2
        found=1
      fi
    done <"$file"
  done
  exit "$found"
)
