#!/usr/bin/env bash
# Refuses a release whose tag, commit or chart doesn't fit: check-release.sh <tag>, from the repository's root.
# Runs before anything is published. Needs origin/main with its history.
set -euo pipefail

tag="${1:-}"
chart=deploy/helm/infinity-void

fail() {
  echo "check-release: $1" >&2
  exit 1
}

number='(0|[1-9][0-9]*)'
[[ $tag =~ ^v$number\.$number\.$number$ ]] || fail "tag '$tag' is not vMAJOR.MINOR.PATCH"

git merge-base --is-ancestor HEAD refs/remotes/origin/main || fail "commit $(git rev-parse HEAD) is not on main"

for field in version appVersion; do
  value="$(sed -n "s/^$field: *//p" "$chart/Chart.yaml" | tr -d '"')"
  [[ $value == "${tag#v}" ]] || fail "$chart/Chart.yaml: $field is '$value', but the tag is $tag"
done

# The workflow fills in the digest after it has pushed the image, too late to find out that it can't.
[[ $(grep -cx '  digest: ""' "$chart/values.yaml") == 1 ]] ||
  fail "$chart/values.yaml needs exactly one empty image digest (  digest: \"\")"
