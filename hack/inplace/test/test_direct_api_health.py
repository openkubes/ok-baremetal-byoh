#!/usr/bin/env python3
# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
"""Verify exact direct API coverage with read-only kubectl fixtures."""

import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


HELPER = Path(__file__).resolve().parents[1] / "direct-api-health.sh"
BACKENDS = {"cp1": "192.0.2.1", "cp2": "192.0.2.2"}
LISTENER = "listener"
FIRST = "--server=https://192.0.2.1:6443"
SECOND = "--server=https://192.0.2.2:6443"


class DirectHealth(unittest.TestCase):
    def run_probe(self, *, expected=None, observed=None, down="", foreign="", gateway="", ambient_proxy=False):
        expected = BACKENDS if expected is None else expected
        observed = BACKENDS if observed is None else observed
        fixtures = {"items": [
            {"metadata": {"name": name}, "status": {"addresses": [
                {"type": "InternalIP", "address": address}
                for address in (addresses if isinstance(addresses, list) else [addresses])
            ]}}
            for name, addresses in observed.items()
        ]}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "control-planes.json"
            path.write_text(json.dumps(expected))
            log = path.with_name("calls")
            env = {**os.environ, "OKX_DIRECT_CONTROL_PLANES": str(path), "GW_SSH": gateway,
                   "CALLS": str(log), "NODES": json.dumps(fixtures), "DOWN": down, "FOREIGN": foreign,
                   "EXPECT_AMBIENT": "yes" if ambient_proxy else ""}
            if ambient_proxy:
                for name in ("HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
                             "http_proxy", "https_proxy", "all_proxy", "no_proxy"):
                    env[name] = "http://unused.invalid:3128"
            result = subprocess.run(
                ["bash", "-c", '''
                    set -euo pipefail
                    . "$1"
                    w() {
                        if [ "$*" = "get nodes -l node-role.kubernetes.io/control-plane -o json" ]; then
                            printf '%s\n' "$NODES"
                            return
                        fi
                        local endpoint=listener
                        if [[ "$1" == --server=* ]]; then
                            endpoint=$1; shift
                            for name in HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy; do
                                if printenv "$name" >/dev/null; then return 98; fi
                            done
                        elif [ -n "$EXPECT_AMBIENT" ] && [ -z "${HTTPS_PROXY:-}" ]; then
                            return 97
                        fi
                        case "$*" in
                            "get --raw=/readyz")
                                printf '%s\n' "$endpoint" >> "$CALLS"
                                [ "$endpoint" != "$DOWN" ] ;;
                            "get namespace kube-system -o jsonpath={.metadata.uid}")
                                if [ "$endpoint" = "$FOREIGN" ]; then echo foreign; else echo workload; fi ;;
                            *) return 99 ;;
                        esac
                    }
                    direct_api_health
                ''', "bash", str(HELPER)],
                env=env, capture_output=True, text=True, timeout=10,
            )
            return result.returncode, log.read_text().splitlines() if log.exists() else []

    def test_listener_and_every_pinned_backend_are_probed(self):
        self.assertEqual(self.run_probe(), (0, [LISTENER, FIRST, SECOND]))

    def test_only_backend_probes_clear_the_ambient_proxy(self):
        self.assertEqual(self.run_probe(ambient_proxy=True), (0, [LISTENER, FIRST, SECOND]))

    def test_nodes_can_report_an_additional_ipv6_internal_address(self):
        observed = {**BACKENDS, "cp2": ["2001:db8::2", BACKENDS["cp2"]]}
        self.assertEqual(self.run_probe(observed=observed), (0, [LISTENER, FIRST, SECOND]))

    def test_an_unavailable_endpoint_refuses_approval(self):
        for endpoint in (LISTENER, FIRST, SECOND):
            with self.subTest(endpoint=endpoint):
                status, calls = self.run_probe(down=endpoint)
                self.assertEqual(status, 1)
                self.assertEqual(calls[-1], endpoint)

    def test_different_workload_uid_is_refused_even_when_ready(self):
        self.assertEqual(self.run_probe(foreign=FIRST), (1, [LISTENER, FIRST]))

    def test_non_native_or_unusable_backend_stops_before_readyz(self):
        for address in ("2001:db8::2", "::ffff:192.0.2.2", "::ffff:c000:202", "fe80::2%eth0",
                        "127.0.0.1", "0.0.0.0", "192.0.2.02", "cp2.example", 3221225986):
            with self.subTest(address=address):
                addresses = {**BACKENDS, "cp2": address}
                self.assertEqual(self.run_probe(expected=addresses, observed=addresses), (1, []))

    def test_mapped_node_address_cannot_match_native_inventory(self):
        self.assertEqual(self.run_probe(observed={**BACKENDS, "cp2": "::ffff:192.0.2.2"}), (1, []))

    def test_inventory_drift_and_mixed_health_modes_stop_before_readyz(self):
        for options in ({"expected": {}}, {"observed": {"cp1": "192.0.2.1"}},
                        {"observed": {**BACKENDS, "cp2": "192.0.2.3"}},
                        {"expected": {"cp1": "192.0.2.1", "cp2": "192.0.2.1"},
                         "observed": {"cp1": "192.0.2.1", "cp2": "192.0.2.1"}},
                        {"gateway": "gateway-check"}):
            with self.subTest(options=options):
                self.assertEqual(self.run_probe(**options), (1, []))


if __name__ == "__main__":
    unittest.main()
