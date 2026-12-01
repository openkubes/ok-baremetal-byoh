#!/usr/bin/env bash
# Runs only in the independently approved signing environment.
set +x +a
set -euo pipefail
umask 077
# Keep secrets in this shell until the authenticated request or signing process needs them.
export -n WP4_STAGE_USER WP4_STAGE_TOKEN ACTIONS_ID_TOKEN_REQUEST_TOKEN ACTIONS_ID_TOKEN_REQUEST_URL

repository=openkubes/ok-baremetal-byoh
workflow=.github/workflows/wp4-sign-release.yml
identity="https://github.com/$repository/$workflow@refs/heads/main"
issuer=https://token.actions.githubusercontent.com
sha256_pattern='^[0-9a-f]{64}$'
git_pattern='^[0-9a-f]{40}$'
number_pattern='^[1-9][0-9]*$'
policy_pattern='^[a-z0-9][a-z0-9._-]{0,127}$'
stop() { echo "STOP: $1" >&2; exit 1; }

check_workflow() {
  [[ ${GITHUB_REPOSITORY:-} == "$repository" && ${GITHUB_REPOSITORY_ID:-} == 1459317962 &&
     ${GITHUB_EVENT_NAME:-} == workflow_dispatch && ${GITHUB_REF:-} == refs/heads/main &&
     ${GITHUB_WORKFLOW_REF:-} == "$repository/$workflow@refs/heads/main" ]] || stop 'wrong workflow identity'
  [[ ${WP4_APPROVED_WORKFLOW_SHA:-} =~ $git_pattern &&
     ${GITHUB_WORKFLOW_SHA:-} == "$WP4_APPROVED_WORKFLOW_SHA" &&
     ${GITHUB_SHA:-} == "$WP4_APPROVED_WORKFLOW_SHA" ]] || stop 'unapproved workflow revision'
}
check_dispatch() {
  [[ ${WP4_SIGNING_ENABLED:-} == true ]] || stop 'signing switch is disabled'
  check_workflow
  [[ ${WP4_APPROVED_RECORD_SHA256:-} =~ $sha256_pattern &&
     ${REQUESTED_RECORD_SHA256:-} == "$WP4_APPROVED_RECORD_SHA256" ]] || stop 'unapproved record digest'
  [[ ${WP4_QUALIFIED_DRAFT_SHA256:-} =~ $sha256_pattern &&
     ${WP4_TRUSTED_ROOT_SHA256:-} =~ $sha256_pattern &&
     ${WP4_SIGNING_CONFIG_SHA256:-} =~ $sha256_pattern &&
     ${WP4_COSIGN_SHA256:-} =~ $sha256_pattern &&
     ${WP4_APPROVED_POLICY_ID:-} =~ $policy_pattern ]] || stop 'missing or malformed approval pins'
}

check_record() {
  [[ $(sha256sum -- "$1" | cut -d' ' -f1) == "$WP4_APPROVED_RECORD_SHA256" ]] || stop 'unapproved record bytes'
  python3 - "$1" <<'PY'
import hashlib
import json
import os
from pathlib import Path
import sys

def unique(pairs):
    value = {}
    for key, entry in pairs:
        if key in value:
            raise ValueError("duplicate key")
        value[key] = entry
    return value

def encoded(value):
    return (json.dumps(value, ensure_ascii=True, sort_keys=True, separators=(",", ":"), allow_nan=False)
            + "\n").encode()

raw = Path(sys.argv[1]).read_bytes()
record = json.loads(raw, object_pairs_hook=unique)
if encoded(record) != raw:
    sys.exit("STOP: noncanonical release record")
expected = {
    "repository": "openkubes/ok-baremetal-byoh",
    "workflow_path": ".github/workflows/wp4-sign-release.yml",
    "workflow_commit": os.environ["WP4_APPROVED_WORKFLOW_SHA"],
    "ref": "refs/heads/main",
    "event": "workflow_dispatch",
}
if record.pop("signing_policy_id", None) != os.environ["WP4_APPROVED_POLICY_ID"]:
    sys.exit("STOP: signing policy binding differs")
if record.pop("producer", {}).get("authorized_signer") != expected:
    sys.exit("STOP: authorized signer binding differs")
if hashlib.sha256(encoded(record)).hexdigest() != os.environ["WP4_QUALIFIED_DRAFT_SHA256"]:
    sys.exit("STOP: qualified release material differs")
PY

}

mode=${1:-}
case "$mode" in
  --prepare)
    [[ $# == 1 && ${WP4_PREPARATION_ENABLED:-} == true ]] || stop 'preparation switch is disabled'
    check_workflow
    [[ ${WP4_QUALIFIED_DRAFT_SHA256:-} =~ $sha256_pattern &&
       ${REQUESTED_RECORD_SHA256:-} == "$WP4_QUALIFIED_DRAFT_SHA256" ]] || stop 'unapproved draft digest'
    exchange_version=$WP4_QUALIFIED_DRAFT_SHA256
    ;;
  ''|--check-dispatch|--check-record)
    check_dispatch
    case "$mode" in
      --check-dispatch) [[ $# == 1 ]]; exit ;;
      --check-record) [[ $# == 2 ]]; check_record "$2"; exit ;;
    esac
    exchange_version=$WP4_APPROVED_RECORD_SHA256
    ;;
  *) stop 'unexpected arguments' ;;
esac
[[ $(git rev-parse HEAD) == "$WP4_APPROVED_WORKFLOW_SHA" ]] || stop 'checkout differs from reviewed signer'
[[ ${WP4_STAGE_PROJECT_ID:-} =~ $number_pattern &&
   ${GITHUB_RUN_ID:-} =~ $number_pattern && ${GITHUB_RUN_ATTEMPT:-} =~ $number_pattern &&
   -n ${WP4_STAGE_USER:-} && -n ${WP4_STAGE_TOKEN:-} ]] || stop 'private exchange is not configured'

valid_stage_credentials() {
  local LC_ALL=C
  [[ $WP4_STAGE_USER != *:* && $WP4_STAGE_USER != *[![:print:]]* &&
     $WP4_STAGE_TOKEN != *[![:print:]]* ]]
}
valid_stage_credentials || stop 'invalid private exchange credentials'

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
mkdir home offline-home
exchange="https://gitlab.com/api/v4/projects/$WP4_STAGE_PROJECT_ID/packages/generic/wp4-signing-stage/$exchange_version"
curl_private() {
  local credentials="$WP4_STAGE_USER:$WP4_STAGE_TOKEN"
  credentials=${credentials//\\/\\\\}
  credentials=${credentials//\"/\\\"}
  printf 'user = "%s"\n' "$credentials" |
    curl --disable --config - --silent --show-error --proto '=https' --proto-redir '=https' --tlsv1.2 \
      --connect-timeout 10 --max-time 120 --max-filesize 160000000 "$@"
}
return_private() {
  local name=$1 status
  status=$(curl_private --upload-file "$name" --output /dev/null --write-out '%{http_code}' "$exchange/$name")
  [[ $status == 201 ]] || stop 'private exchange did not accept the output'
  curl_private --fail --location --output read-back.json "$exchange/$name" || stop 'private output read-back failed'
  cmp -s "$name" read-back.json || stop 'private output read-back differs'
}

check_absent() {
  local status
  status=$(curl_private --location --output /dev/null --write-out '%{http_code}' "$exchange/$1")
  [[ $status == 404 ]] || stop 'private output already exists or could not be checked'
}

if [[ $mode == --prepare ]]; then
  curl_private --fail --location --output release.unsigned.json "$exchange/release.unsigned.json" ||
    stop 'private unsigned input retrieval failed'
  printf '%s  %s\n' "$WP4_QUALIFIED_DRAFT_SHA256" release.unsigned.json |
    sha256sum -c - >/dev/null || stop 'approved draft digest differs'
  name="assembly-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT.json"
  check_absent "$name"
  jq -n --arg repo "$repository" --arg path "$workflow" --arg sha "$GITHUB_WORKFLOW_SHA" \
    --argjson run "$GITHUB_RUN_ID" --argjson attempt "$GITHUB_RUN_ATTEMPT" \
    --arg evidence "frozen-verification" \
    '{repository:$repo, workflow_path:$path, workflow_commit:$sha, ref:"refs/heads/main",
      event:"workflow_dispatch", run_id:$run, attempt:$attempt, evidence_id:$evidence}' > "$name"
  return_private "$name"
  exit 0
fi

for file in release.json trusted-root.json signing-config.json cosign-linux-amd64; do
  curl_private --fail --location --output "$file" "$exchange/$file" || stop 'private input retrieval failed'
done
printf '%s  %s\n' \
  "$WP4_APPROVED_RECORD_SHA256" release.json "$WP4_TRUSTED_ROOT_SHA256" trusted-root.json \
  "$WP4_SIGNING_CONFIG_SHA256" signing-config.json "$WP4_COSIGN_SHA256" cosign-linux-amd64 |
  sha256sum -c - >/dev/null || stop 'approved input digest differs'
check_record release.json
output="release-$GITHUB_RUN_ID-$GITHUB_RUN_ATTEMPT.sigstore.json"
check_absent "$output"

chmod 0755 cosign-linux-amd64
[[ -n ${ACTIONS_ID_TOKEN_REQUEST_TOKEN:-} && -n ${ACTIONS_ID_TOKEN_REQUEST_URL:-} ]] ||
  stop 'GitHub OIDC is not available'
# Hand OIDC values to the clean signing environment without putting them in argv.
printf '%s\0%s\0' "$ACTIONS_ID_TOKEN_REQUEST_TOKEN" "$ACTIONS_ID_TOKEN_REQUEST_URL" |
  env -i HOME="$work/home" PATH=/usr/bin:/bin LC_ALL=C GITHUB_ACTIONS=true \
    bash -c '
      set -eu
      IFS= read -r -d "" ACTIONS_ID_TOKEN_REQUEST_TOKEN
      IFS= read -r -d "" ACTIONS_ID_TOKEN_REQUEST_URL
      export ACTIONS_ID_TOKEN_REQUEST_TOKEN ACTIONS_ID_TOKEN_REQUEST_URL
      exec "$@" </dev/null
    ' bash ./cosign-linux-amd64 sign-blob --yes \
    --signing-config signing-config.json --trusted-root trusted-root.json --bundle "$output" release.json

# Verify with no network or ambient token before returning the private bundle.
sudo -n unshare --net --setgid "$(id -g)" --setuid "$(id -u)" -- \
  env -i HOME="$work/offline-home" PATH=/usr/bin:/bin LC_ALL=C "$work/cosign-linux-amd64" verify-blob \
  --bundle "$output" --trusted-root trusted-root.json --use-signed-timestamps \
  --certificate-identity "$identity" --certificate-oidc-issuer "$issuer" \
  --certificate-github-workflow-repository "$repository" --certificate-github-workflow-ref refs/heads/main \
  --certificate-github-workflow-sha "$WP4_APPROVED_WORKFLOW_SHA" \
  --certificate-github-workflow-trigger workflow_dispatch release.json

return_private "$output"
