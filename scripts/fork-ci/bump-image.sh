#!/usr/bin/env bash
set -euo pipefail

# Change exactly one pinned CLIProxyAPI image and switch the workers to the other
# Home enrollment pair (a <-> b); fail closed on config drift. Home refuses a worker
# whose certificate is still held by a draining one, so an update never keeps the pair.
: "${NEW_TAG:?}" "${GITHUB_OUTPUT:?}"

if [[ ! $NEW_TAG =~ ^[0-9a-f]{7,40}$ ]]; then
  echo 'NEW_TAG must be a commit hash' >&2
  exit 1
fi

path=docker-compose.yml
if [[ ! -f $path ]]; then
  echo "Missing $path" >&2
  exit 1
fi

image_re='^([[:blank:]]*image: ghcr\.io/nosovk/cli-proxy-api:)([A-Za-z0-9._-]+)([[:blank:]]*)$'
secret_re='^([[:blank:]]*name: ai_proxy_home_jwt_)([0-9a-f]+)(_[12][[:blank:]]*)$'
volume_re="^([[:blank:]]*name: 'ai-proxy_api-certs-)([0-9a-f]+)(-\{\{\.Task\.Slot\}\}'[[:blank:]]*)\$"
images=0
secrets=0
volumes=0
old=''
pairs=()
lines=()
trailing_newline=false
if [[ -s $path ]] && [[ $(tail -c 1 "$path" | wc -l) -eq 1 ]]; then
  trailing_newline=true
fi

while IFS= read -r line || [[ -n $line ]]; do
  if [[ $line =~ $image_re ]]; then
    images=$((images + 1))
    old="${BASH_REMATCH[2]}"
  elif [[ $line =~ $secret_re ]]; then
    secrets=$((secrets + 1))
    pairs+=("${BASH_REMATCH[2]}")
  elif [[ $line =~ $volume_re ]]; then
    volumes=$((volumes + 1))
    pairs+=("${BASH_REMATCH[2]}")
  fi
  lines+=("$line")
done < "$path"

if [[ $images -ne 1 ]]; then
  echo "Expected exactly one pinned image, found $images" >&2
  exit 1
fi
if [[ $secrets -ne 2 || $volumes -ne 1 || ${pairs[0]} != "${pairs[1]}" || ${pairs[0]} != "${pairs[2]}" ]]; then
  echo "Expected two enrollment secrets and one certificate volume of the same pair, found: ${pairs[*]:-none}" >&2
  exit 1
fi

# Anything but `a` (including the former per-image names) moves to `a`.
pair=a
if [[ ${pairs[0]} == a ]]; then
  pair=b
fi

changed=false
if [[ $old != "$NEW_TAG" ]]; then
  changed=true
  tmp=$(mktemp "${path}.tmp.XXXXXX")
  trap 'rm -f "${tmp:-}"' EXIT
  for i in "${!lines[@]}"; do
    line=${lines[$i]}
    if [[ $line =~ $image_re ]]; then
      line="${BASH_REMATCH[1]}${NEW_TAG}${BASH_REMATCH[3]}"
    elif [[ $line =~ $secret_re || $line =~ $volume_re ]]; then
      line="${BASH_REMATCH[1]}${pair}${BASH_REMATCH[3]}"
    fi
    if [[ $i -lt $((${#lines[@]} - 1)) ]] || [[ $trailing_newline == true ]]; then
      printf '%s\n' "$line" >> "$tmp"
    else
      printf '%s' "$line" >> "$tmp"
    fi
  done
  mv "$tmp" "$path"
  tmp=''
fi

{
  echo "old_tag=$old"
  echo "changed=$changed"
} >> "$GITHUB_OUTPUT"
