#!/usr/bin/env bash
# Succeeds only if GHCR clearly says that a version doesn't exist: check-unpublished.sh <owner/name> <version>
# Needs GITHUB_ACTOR and GH_TOKEN. Any doubt is an error, because publishing would overwrite the version.
set -euo pipefail

repo="$1" version="$2"

fail() {
  echo "::error::$1"
  exit 1
}

# curl reads credentials from stdin: arguments are visible to other processes.
token="$(curl -sS --max-time 30 -K - "https://ghcr.io/token?service=ghcr.io&scope=repository:$repo:pull" \
  <<<"user = \"$GITHUB_ACTOR:$GH_TOKEN\"" | sed -n 's/.*"token" *: *"\([^"]*\)".*/\1/p')" || token=""
[[ -n $token ]] || fail "can't tell whether $repo:$version exists: GHCR refused the login"

# Without the Accept header GHCR answers 404 for images and charts that do exist. It is also 404, once logged in,
# for a package that was never published; docker's own commands report "denied" for that.
types="application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json"
types+=", application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.docker.distribution.manifest.v2+json"
status="$(curl -sS --max-time 30 -o /dev/null -w '%{http_code}' -H "Accept: $types" -K - \
  "https://ghcr.io/v2/$repo/manifests/$version" <<<"header = \"Authorization: Bearer $token\"")" || status="none"

case "$status" in
  404) echo "$repo:$version is not published yet" ;;
  200) fail "$repo:$version is already published" ;;
  *) fail "can't tell whether $repo:$version exists: GHCR's status is $status" ;;
esac
