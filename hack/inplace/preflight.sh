#!/usr/bin/env bash
# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Read-only preflight of an in-place upgrade of a BYOH cluster (default: 3 control planes,
# 2 workers). Usage: preflight.sh TARGET_VERSION [EXPECTED_CONTROL_PLANES EXPECTED_WORKERS]
# Exit 0 READY, 2 BLOCKED (every failed check is listed), 1 error.
# OKX_DIRECT_CONTROL_PLANES: v1
# OKX_PROTECTION: v1
# OKX_SINGLE_CONTROL_PLANE: v1
# Optional: GW_SSH="ssh -o UserKnownHostsFile=... -o StrictHostKeyChecking=yes root@GW" adds the HAProxy check;
# OKX_DIRECT_CONTROL_PLANES instead verifies the workload listener and each approved control-plane API directly.
# OKX_CILIUM_PRERELEASE=<version> approves a pinned Cilium pre-release of cilium-compat.json for this run.
# OKX_PROTECTION=none checks a workload without Guard protection: its namespace must be unlabelled. Both modes require
# the extension to be routed to the namespace (its ExtensionConfig names it, independent of the Guard label).
# A single control plane (CONTROL_PLANES 1) keeps KCP maxSurge 1, because KCP admission rejects 0 below three replicas.
# The extension of this commit declares the only control-plane Machine in-place only (no Replace). The A1 KCP then
# updates it in place, accepting the API downtime. HA still requires maxSurge 0.
case "${OKX_PROTECTION:-}" in "" | none) ;; *) echo "refused: OKX_PROTECTION must be empty or none" >&2; exit 1 ;; esac
. "$(dirname "$0")/lib.sh"

TARGET=${1:?usage: preflight.sh TARGET_VERSION [CONTROL_PLANES WORKERS]}
CPS=${2:-3}
WORKERS=${3:-2}
fails=0
check() { # check NAME OK DETAIL
	if [ "$2" = ok ]; then printf 'PASS  %-34s %s\n' "$1" "$3"; else printf 'FAIL  %-34s %s\n' "$1" "$3"; fails=$((fails + 1)); fi
}
is() { [ "$1" = "$2" ] && echo ok || echo no; }

echo "== $(ts) preflight $NS/$CLUSTER -> $TARGET (context $MGMT_CONTEXT)"
avail=$(k -n "$NS" get cluster "$CLUSTER" -o jsonpath='{.status.conditions[?(@.type=="Available")].status}')
check "Cluster Available" "$(is "$avail" True)" "$avail"

kcp=$(k -n "$NS" get kcp -l "cluster.x-k8s.io/cluster-name=$CLUSTER" -o jsonpath='{.items[0].metadata.name}')
read -r rep ready upd ver surge <<<"$(k -n "$NS" get kcp "$kcp" -o jsonpath='{.spec.replicas} {.status.readyReplicas} {.status.upToDateReplicas} {.spec.version} {.spec.rollout.strategy.rollingUpdate.maxSurge}')"
check "KCP $kcp replicas" "$(is "$rep/$ready/$upd" "$CPS/$CPS/$CPS")" "$rep/$ready/$upd"
if [ "$CPS" = 1 ]; then
	check "KCP maxSurge is 1 (single control plane)" "$(is "$surge" 1)" "maxSurge=$surge (in place only: the extension allows no Replace)"
else
	check "KCP maxSurge is 0" "$(is "$surge" 0)" "maxSurge=$surge (a surge creates a replacement Machine)"
fi
FROM=$ver
python3 - "$FROM" "$TARGET" <<'PY' && tr_ok=ok || tr_ok=no
import re, sys
f, t = (tuple(map(int, re.fullmatch(r"v(\d+)\.(\d+)\.(\d+)", v).groups())) for v in sys.argv[1:3])
sys.exit(0 if f[0] == t[0] and t > f and t[1] <= f[1] + 1 else 1)
PY
check "supported transition" "$tr_ok" "$FROM -> $TARGET"

md=$(k -n "$NS" get md -l "cluster.x-k8s.io/cluster-name=$CLUSTER" -o jsonpath='{.items[0].metadata.name}')
read -r mrep mready mupd mver msurge <<<"$(k -n "$NS" get md "$md" -o jsonpath='{.spec.replicas} {.status.readyReplicas} {.status.upToDateReplicas} {.spec.template.spec.version} {.spec.rollout.strategy.rollingUpdate.maxSurge}')"
check "MD $md replicas" "$(is "$mrep/$mready/$mupd" "$WORKERS/$WORKERS/$WORKERS")" "$mrep/$mready/$mupd"
check "MD maxSurge is 0" "$(is "$msurge" 0)" "maxSurge=$msurge"
check "MD version matches KCP" "$(is "$mver" "$FROM")" "$mver"

machines=$(k -n "$NS" get machines -l "cluster.x-k8s.io/cluster-name=$CLUSTER" -o jsonpath='{range .items[*]}{.metadata.name}={.status.nodeInfo.kubeletVersion} {end}')
n=$(wc -w <<<"$machines" | tr -d ' ')
check "Machines" "$(is "$n" $((CPS + WORKERS)))" "$machines"
bad=$(tr ' ' '\n' <<<"$machines" | grep -v "=$FROM\$" | grep -c . || true)
check "Machine kubelets at $FROM" "$(is "$bad" 0)" "$bad differ"

hosts=$(k -n "$NS" get byohosts -o jsonpath='{range .items[*]}{.metadata.name}:{.spec.byoMachineRef.name}:{.status.inPlaceUpgrade.phase}:{.status.agentInfo.version} {end}')
attached=$(tr ' ' '\n' <<<"$hosts" | awk -F: 'NF>1 && $2!=""' | grep -c . || true)
running=$(tr ' ' '\n' <<<"$hosts" | awk -F: '$3=="Running"' | grep -c . || true)
check "ByoHosts attached" "$(is "$attached" $((CPS + WORKERS)))" "$hosts"
check "no running in-place upgrade" "$(is "$running" 0)" "$running running"
crd=$(k get crd byohosts.infrastructure.cluster.x-k8s.io -o jsonpath='{.spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.inPlaceUpgrade.type}')
check "ByoHost CRD has inPlaceUpgrade" "$(is "$crd" object)" "${crd:-absent} (controller/agent with in-place support)"

for d in capi-system/capi-controller-manager capi-kubeadm-control-plane-system/capi-kubeadm-control-plane-controller-manager; do
	args=$(k -n "${d%/*}" get deploy "${d#*/}" -o jsonpath='{.spec.template.spec.containers[0].args}')
	gate=$(grep -o 'InPlaceUpdates=true' <<<"$args" || true)
	check "${d#*/} InPlaceUpdates" "$(is "$gate" InPlaceUpdates=true)" "${gate:-off}"
done
sdk=$(k -n capi-system get deploy capi-controller-manager -o jsonpath='{.spec.template.spec.containers[0].args}' | grep -o 'RuntimeSDK=true' || true)
check "RuntimeSDK" "$(is "$sdk" RuntimeSDK=true)" "${sdk:-off}"
ext=$(k get extensionconfig okx-inplace-extension -o json 2>/dev/null || true)
disc=$(jq -r '[.status.conditions[]? | select(.type == "Discovered") | .status] | first // ""' <<<"${ext:-null}" 2>/dev/null || true)
check "ExtensionConfig Discovered" "$(is "$disc" True)" "${disc:-absent}"
# Discovery alone does not route a Machine to the extension: its namespaceSelector must select this namespace, by name
# (other named workloads of the management may be routed too) or, older installations, by the Guard label. The API
# server evaluates the selector (label-selector.jq); a cluster-wide or other selector is refused.
selector=$(jq -r -f "$HERE/label-selector.jq" <<<"${ext:-null}" 2>/dev/null || true)
routed=""
[ -z "$selector" ] || routed=$(k get namespaces -l "$selector" -o jsonpath='{range .items[*]}{.metadata.name}{" "}{end}' 2>/dev/null || true)
check "extension routed to $NS" "$(case " $routed" in *" $NS "*) echo ok ;; *) echo no ;; esac)" "${routed:-no namespace} (selector: ${selector:-refused or absent})"
hooks=$(k get validatingwebhookconfiguration okx-no-replacement-guard -o jsonpath='{range .webhooks[*]}{.failurePolicy}{" "}{end}' 2>/dev/null || true)
nfail=$(wc -w <<<"$hooks" | tr -d ' ')
check "guard webhooks (6, Fail)" "$(is "$nfail/$(tr ' ' '\n' <<<"$hooks" | grep -c '^Fail$' || true)" 6/6)" "$hooks"
label=$(k get ns "$NS" -o jsonpath='{.metadata.labels.safety\.openkubes\.org/in-place-only}')
if [ "${OKX_PROTECTION:-}" = none ]; then
	check "namespace unprotected (none)" "$(is "$label" "")" "${label:-unlabelled}"
else
	check "namespace protected" "$(is "$label" true)" "${label:-unlabelled}"
fi

nodes=$(w get nodes -o jsonpath='{range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Ready")].status}/{.status.nodeInfo.kubeletVersion} {end}')
nready=$(tr ' ' '\n' <<<"$nodes" | grep -c "=True/$FROM\$" || true)
check "Nodes Ready at $FROM" "$(is "$nready" $((CPS + WORKERS)))" "$nodes"
cp1=$(w get nodes -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[0].metadata.name}')
health=$(etcdctl_cp "$cp1" endpoint health --cluster 2>&1 | grep -c 'is healthy' || true)
check "etcd members healthy" "$(is "$health" "$CPS")" "$health/$CPS"
read -r cdes crdy cimg <<<"$(w -n kube-system get ds cilium -o jsonpath='{.status.desiredNumberScheduled} {.status.numberReady} {.spec.template.spec.containers[0].image}')"
check "Cilium ready" "$(is "$crdy" "$cdes")" "$crdy/$cdes"
oimg=$(w -n kube-system get deploy cilium-operator -o jsonpath='{.spec.template.spec.containers[0].image}')
# A pre-release passes only when pinned in cilium-compat.json and approved for this run (OKX_CILIUM_PRERELEASE).
cdetail=$(python3 -I "$HERE/cilium_compat.py" "$HERE/cilium-compat.json" "$cimg" "$oimg" "$TARGET" "${OKX_CILIUM_PRERELEASE:-}") && cc=ok || cc=no
check "Cilium supports ${TARGET%.*}" "$cc" "$cdetail"
if [ -n "${OKX_DIRECT_CONTROL_PLANES:-}" ]; then
	if direct_api_health; then direct=ok; else direct=no; fi
	check "direct workload APIs" "$direct" "workload listener and reviewed control-plane endpoints"
elif [ -n "${GW_SSH:-}" ]; then
	up=$($GW_SSH "journalctl -u haproxy -o cat --no-pager | grep -E 'is (UP|DOWN)' | tail -1" || true)
	active=$(grep -o '[0-9] active' <<<"$up" | cut -d' ' -f1)
	check "HAProxy backends" "$(is "${active:-}" "$CPS")" "${up:-no events}"
else
	echo "SKIP  HAProxy backends                   GW_SSH not set"
fi
if [ "$fails" -gt 0 ]; then
	echo "BLOCKED: $fails checks failed"
	exit 2
fi
echo "READY"
