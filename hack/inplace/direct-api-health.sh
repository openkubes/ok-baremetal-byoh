# shellcheck shell=bash
# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
#
# Read-only check for an upgrade whose reviewed control-plane inventory has
# directly reachable APIs. The caller supplies node names and native IPv4 addresses.
# 'w' uses the authenticated workload kubeconfig and its locked CA.
direct_api_health() {
	local nodes endpoints endpoint expected_uid backend_uid
	[ -z "${GW_SSH:-}" ] && [ -n "${OKX_DIRECT_CONTROL_PLANES:-}" ] || return 1
	nodes=$(w get nodes -l node-role.kubernetes.io/control-plane -o json) || return 1
	endpoints=$(printf '%s\n' "$nodes" | python3 -I -c '
import ipaddress
import json
import sys

nodes = json.load(sys.stdin)["items"]
with open(sys.argv[1], encoding="utf-8") as file:
    reviewed = json.load(file)
names = [node["metadata"]["name"] for node in nodes]
if not isinstance(reviewed, dict) or not reviewed or sorted(names) != sorted(reviewed):
    sys.exit("control-plane nodes differ from the reviewed direct inventory")
addresses = set()
for node in nodes:
    name = node["metadata"]["name"]
    raw = reviewed[name]
    try:
        if not isinstance(raw, str):
            raise ipaddress.AddressValueError()
        address = ipaddress.IPv4Address(raw)
    except ipaddress.AddressValueError:
        sys.exit("reviewed control-plane address must be native IPv4")
    reported = [entry["address"] for entry in node["status"]["addresses"] if entry["type"] == "InternalIP"]
    if str(address) not in reported or address in addresses or address.is_unspecified or address.is_loopback:
        sys.exit("control-plane address differs from the reviewed direct inventory")
    addresses.add(address)
    print(f"https://{address}:6443")
' "$OKX_DIRECT_CONTROL_PLANES") || return 1
	w get --raw=/readyz >/dev/null || return 1
	expected_uid=$(w get namespace kube-system -o jsonpath='{.metadata.uid}') || return 1
	[ -n "$expected_uid" ] || return 1
	while IFS= read -r endpoint; do
		# A successful CONNECT through an ambient proxy cannot attest this backend.
		backend_uid=$(
			unset HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy
			w --server="$endpoint" get --raw=/readyz >/dev/null &&
				w --server="$endpoint" get namespace kube-system -o jsonpath='{.metadata.uid}'
		) || return 1
		[ "$backend_uid" = "$expected_uid" ] || return 1
	done <<< "$endpoints"
}
