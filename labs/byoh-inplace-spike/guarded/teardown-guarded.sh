#!/usr/bin/env bash
# Ownership-verified teardown. Deletes ONLY the guarded kind cluster this run created
# (proven via the spike ownership ConfigMap == our RUN_ID). Never deletes anything else.
set -uo pipefail
source "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/lib-guarded.sh"
if ! kind get clusters 2>/dev/null | grep -qx "$MGMT_CLUSTER"; then echo "no cluster '$MGMT_CLUSTER'"; exit 0; fi
kind export kubeconfig --name "$MGMT_CLUSTER" --kubeconfig "$KUBECONFIG" 2>/dev/null || true
guard_protected
owner="$(k get cm "$OWNER_CM" -n kube-system -o jsonpath='{.data.run-id}' 2>/dev/null || true)"
[ -n "$owner" ] || die "cluster '$MGMT_CLUSTER' has no spike ownership marker; refusing to delete"
if [ -s "$RUN_FILE" ]; then
  want="$(jq -r .run_id "$RUN_FILE")"
  [ "$owner" = "$want" ] || die "ownership mismatch (cluster owned by '$owner', run.json '$want'); refusing"
fi
# The Guard denies the deletion of a protected workload, and deleting the management cluster first would strand the
# workload's CAPD containers. Decommission it as docs/inplace-upgrade.md describes (empty the registry, roll the Guard,
# remove the namespace label), delete it, and only then delete the management cluster.
WL="${WL:-ipw-guarded}"
if k get cluster "$WL" -n "$WL_NS" >/dev/null 2>&1; then
  wl_owner="$(k get cluster "$WL" -n "$WL_NS" -o json | jq -r --arg k "$OWNER_KEY" '.metadata.labels[$k] // ""')"
  [ "$wl_owner" = "$owner" ] || die "workload '$WL' is not owned by this run (owner '$wl_owner'); refusing"
  if k get deploy no-replacement-guard -n "$GUARD_NS" >/dev/null 2>&1; then
    log "decommissioning workload $WL: empty Guard registry, roll the Guard, unprotect namespace $WL_NS"
    jq -n '{registrations:[]}' > "$STATE_DIR/registry-empty.json"
    k create cm no-replacement-registry -n "$GUARD_NS" --from-file=registry.json="$STATE_DIR/registry-empty.json" \
      --dry-run=client -o yaml | k apply -f -
    k -n "$GUARD_NS" rollout restart deploy/no-replacement-guard
    k -n "$GUARD_NS" rollout status deploy/no-replacement-guard --timeout=180s
  fi
  k label ns "$WL_NS" "$PROTECT_LABEL-" >/dev/null 2>&1 || true
  log "deleting workload $WL (CAPD removes its containers)"
  k delete cluster "$WL" -n "$WL_NS" --timeout=900s \
    || die "workload '$WL' was not deleted within 900s; management cluster kept for inspection"
fi
log "deleting spike-owned cluster $MGMT_CLUSTER (owner=$owner)"
kind delete cluster --name "$MGMT_CLUSTER"
rm -rf "/tmp/${MGMT_CLUSTER}" 2>/dev/null || true
echo "done. state kept in $STATE_DIR (delete manually if desired)."
