#!/usr/bin/env bash
# Tests check-release.sh in throwaway Git repositories: bash .github/scripts/check-release_test.sh
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/check-release.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failed=0

# repo <name> <version> <appVersion> <digest line>: a repository whose one commit is on origin/main.
repo() {
  local chart="$work/$1/deploy/helm/infinity-void"
  mkdir -p "$chart"
  printf 'apiVersion: v2\nname: infinity-void\nversion: %s\nappVersion: %s\n' "$2" "$3" >"$chart/Chart.yaml"
  printf 'image:\n%s\n' "$4" >"$chart/values.yaml"
  cd "$work/$1"
  git init -q
  commit
  git update-ref refs/remotes/origin/main HEAD
}

# Every commit gets its own message: equal commits made in the same second have the same hash.
commits=0
commit() {
  commits=$((commits + 1))
  git -c core.autocrlf=false add -A
  git -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false commit -q --allow-empty -m "test $commits"
}

# want <ok|text of the error> <name of the case> <tag>, in the current repository.
want() {
  local out status=0
  out="$(bash "$script" "$3" 2>&1)" || status=$?
  if [[ $1 == ok && $status == 0 ]] || [[ $1 != ok && $status == 1 && $out == *"$1"* ]]; then
    echo "ok    $2"
  else
    echo "FAIL  $2: exit $status, want '$1', got: $out"
    failed=1
  fi
}

empty='  digest: ""'

repo good 0.1.0 '"0.1.0"' "$empty"
want ok "matching tag on main" v0.1.0
want "vMAJOR.MINOR.PATCH" "two-part tag" v0.1
want "vMAJOR.MINOR.PATCH" "no v" 0.1.0
want "vMAJOR.MINOR.PATCH" "leading zero" v0.01.0
want "vMAJOR.MINOR.PATCH" "text after the version" v0.1.0-rc.1
want "vMAJOR.MINOR.PATCH" "no tag" ""
want "version" "tag for another version" v0.2.0

commit # main moves on: an older commit of main is still fine
git update-ref refs/remotes/origin/main HEAD
git checkout -q --detach HEAD~1
want ok "older commit of main" v0.1.0
commit
want "not on main" "commit that isn't on main" v0.1.0

repo version 0.2.0 0.1.0 "$empty"
want "version is '0.2.0'" "another version" v0.1.0

repo appversion 0.1.0 0.2.0 "$empty"
want "appVersion is '0.2.0'" "another appVersion" v0.1.0

repo prerelease 0.1.0-rc.1 0.1.0-rc.1 "$empty"
want "version is '0.1.0-rc.1'" "chart is a pre-release" v0.1.0

repo twodigests 0.1.0 0.1.0 "$empty"$'\n'"$empty"
want "digest" "two empty digests" v0.1.0

repo indented 0.1.0 0.1.0 "  $empty"
want "digest" "digest at another depth" v0.1.0

repo digest 0.1.0 0.1.0 '  digest: "sha256:abc"'
want "digest" "digest already set" v0.1.0

repo novalues 0.1.0 0.1.0 "$empty"
rm deploy/helm/infinity-void/values.yaml
want "digest" "no values.yaml" v0.1.0

exit "$failed"
