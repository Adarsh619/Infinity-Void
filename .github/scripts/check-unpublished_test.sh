#!/usr/bin/env bash
# Tests check-unpublished.sh with a fake curl: bash .github/scripts/check-unpublished_test.sh
set -euo pipefail

script="$(cd "$(dirname "$0")" && pwd)/check-unpublished.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
failed=0

# Answers the token request with $TOKEN_BODY and the manifest request with $MANIFEST_STATUS (empty = no connection).
cat >"$work/curl" <<'FAKE'
#!/usr/bin/env bash
cat >/dev/null
case "$*" in
  *secret-token*) echo "the token is on the command line" >&2; exit 99 ;;
  *https://ghcr.io/token?*scope=repository:owner/name:pull*) echo "$TOKEN_BODY" ;;
  *https://ghcr.io/v2/owner/name/manifests/0.1.0*) 
    [[ -n $MANIFEST_STATUS ]] || exit 7
    # Like GHCR: 404 for an existing manifest whose type isn't accepted.
    [[ $* == *vnd.oci.image.index.v1+json*vnd.oci.image.manifest.v1+json* ]] || MANIFEST_STATUS=404
    printf '%s' "$MANIFEST_STATUS" ;;
  *) echo "unexpected request: $*" >&2; exit 98 ;;
esac
FAKE
chmod +x "$work/curl"

# want <exit status> <text in the output> <name of the case> <token body> <manifest status>
want() {
  local out status=0
  out="$(PATH="$work:$PATH" GITHUB_ACTOR=me GH_TOKEN=secret-token TOKEN_BODY="$4" MANIFEST_STATUS="$5" \
    bash "$script" owner/name 0.1.0 2>&1)" || status=$?
  if [[ $status == "$1" && $out == *"$2"* && $out != *secret-token* ]]; then
    echo "ok    $3"
  else
    echo "FAIL  $3: exit $status, want $1 and '$2', got: $out"
    failed=1
  fi
}

token='{"token":"abc"}'
want 0 "" "not published" "$token" 404
want 1 "already published" "published" "$token" 200
want 1 "can't tell" "no access" "$token" 403
want 1 "can't tell" "rate limited" "$token" 429
want 1 "can't tell" "registry is down" "$token" 503
want 1 "can't tell" "no connection" "$token" ""
want 1 "can't tell" "login refused" '{"errors":[{"code":"DENIED"}]}' 404

exit "$failed"
