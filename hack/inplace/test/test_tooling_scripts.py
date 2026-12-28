#!/usr/bin/env python3
# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
"""Offline checks of shell tooling that only runs against a cluster: python3 -I hack/inplace/test/test_tooling_scripts.py

Each check pins a defect found in the ha1 run of 2026-11-24, where the script reported a failure that was its own."""
import json
import os
import re
import subprocess
import unittest

HERE = os.path.dirname(__file__)


def code(name):
    with open(os.path.join(HERE, "..", name)) as f:
        return "\n".join(line for line in f.read().splitlines() if not line.lstrip().startswith("#"))


class DrainerVerify(unittest.TestCase):
    """`kubectl auth can-i create pods/eviction` asks for a pod named "eviction": the verify reported the eviction
    right of the drainer as missing although the ClusterRole grants it."""

    def setUp(self):
        self.script = code("drainer-credential.sh")

    def test_eviction_is_asked_as_a_subresource(self):
        self.assertIn('"yes create pods --subresource=eviction -A"', self.script)

    def test_no_resource_slash_name_query(self):
        self.assertNotRegex(self.script, r"can-i[^\n]*pods/eviction")
        self.assertNotIn("create pods/eviction", self.script)


class NegativeTests(unittest.TestCase):
    """Two cases could not reach the guard: maxSurge 2 is rejected by Cluster API's own validation, and a patch to
    the version the KCP already has is no change."""

    def setUp(self):
        self.script = code("negative-tests.sh")

    def test_maxsurge_is_raised_only_from_0_to_1(self):
        self.assertNotRegex(self.script, r'"maxSurge":\s*2')
        self.assertRegex(self.script, r'"maxSurge":\s*1')
        self.assertIn('if [ "$surge" = 0 ]; then', self.script)

    def test_version_case_never_patches_the_current_version(self):
        self.assertNotIn("${TARGET:-v1.37.2}", self.script)
        self.assertIn('[ "$ungranted" != "$current" ]', self.script)
        self.assertRegex(self.script, r"ungranted=\$\{TARGET:-")

    def test_every_request_is_a_dry_run(self):
        # every mutating verb goes through dry(), which adds --dry-run=server
        for line in self.script.splitlines():
            if re.search(r"\bk (-n \S+ )?(delete|patch|scale|create|label|annotate|apply)\b", line):
                self.fail("a request outside dry(): " + line.strip())
        self.assertIn('dry() { k --dry-run=server "$@" 2>&1; }', self.script)


class PreflightProtection(unittest.TestCase):
    """OKX_PROTECTION=none checks a workload without Guard protection: its namespace must be unlabelled. The
    default still requires the protected namespace."""

    def setUp(self):
        self.script = code("preflight.sh")

    def run_preflight(self, value):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("MGMT_", "OKX_"))}
        env.update(OKX_PROTECTION=value, NS="", CLUSTER="")
        return subprocess.run(["bash", os.path.join(HERE, "..", "preflight.sh"), "v1.0.0"], env=env,
                              capture_output=True, text=True, timeout=30)

    def test_marker_announces_the_input(self):
        with open(os.path.join(HERE, "..", "preflight.sh")) as f:
            self.assertIn("# OKX_PROTECTION: v1\n", f.read())

    def test_default_requires_the_protected_namespace(self):
        self.assertIn('check "namespace protected" "$(is "$label" true)"', self.script)
        self.assertIn('if [ "${OKX_PROTECTION:-}" = none ]; then\n\tcheck "namespace unprotected (none)" '
                      '"$(is "$label" "")"', self.script)

    def test_an_unknown_value_is_refused_before_any_cluster_read(self):
        result = self.run_preflight("off")
        self.assertEqual(result.returncode, 1)
        self.assertIn("refused: OKX_PROTECTION must be empty or none", result.stderr)

    def test_none_is_accepted_as_input(self):
        result = self.run_preflight("none")
        self.assertNotIn("OKX_PROTECTION", result.stderr)
        self.assertIn("set MGMT_KUBECONFIG", result.stderr)   # lib.sh: the identity inputs come next


class PreflightSingleControlPlane(unittest.TestCase):
    """A single control plane keeps KCP maxSurge 1 (KCP admission rejects 0 below three replicas) and is updated in
    place because this commit's extension allows no Replace for it; HA still requires maxSurge 0."""

    def setUp(self):
        self.script = code("preflight.sh")

    def test_marker_announces_the_capability(self):
        with open(os.path.join(HERE, "..", "preflight.sh")) as f:
            self.assertIn("# OKX_SINGLE_CONTROL_PLANE: v1\n", f.read())

    def test_singleton_requires_surge_one_and_ha_surge_zero(self):
        self.assertIn('if [ "$CPS" = 1 ]; then\n\tcheck "KCP maxSurge is 1 (single control plane)" "$(is "$surge" 1)"', self.script)
        self.assertIn('else\n\tcheck "KCP maxSurge is 0" "$(is "$surge" 0)"', self.script)

    def test_default_expects_three_control_planes(self):
        self.assertIn("CPS=${2:-3}", self.script)


class ExtensionRouting(unittest.TestCase):
    """Discovery alone does not route a Machine to the extension: the preflight requires that the ExtensionConfig
    routes the workload namespace by name (or, older installations, by the Guard label), whatever the protection."""

    def selector(self, namespace_selector):
        spec = {} if namespace_selector is None else {"namespaceSelector": namespace_selector}
        return subprocess.run(["jq", "-r", "-f", os.path.join(HERE, "..", "label-selector.jq")], input=json.dumps({"spec": spec}),
                              capture_output=True, text=True, timeout=30)

    def test_the_base_selects_the_workload_namespace_by_name(self):
        with open(os.path.join(HERE, "..", "..", "..", "config", "inplace", "base", "extensionconfig.yaml")) as f:
            text = f.read()
        self.assertIn("  namespaceSelector:\n    matchExpressions:\n      - key: kubernetes.io/metadata.name\n"
                      "        operator: In\n        values: [\"ha1\"]\n", text)
        self.assertNotIn("in-place-only", text)

    def test_selectors_become_api_server_label_selectors(self):
        cases = [({"matchExpressions": [{"key": "kubernetes.io/metadata.name", "operator": "In", "values": ["ha1"]}]},
                  "kubernetes.io/metadata.name in (ha1)"),
                 ({"matchExpressions": [{"key": "kubernetes.io/metadata.name", "operator": "In",
                                         "values": ["okx-inplace-system", "ha1", "ha2"]}]},
                  "kubernetes.io/metadata.name in (okx-inplace-system,ha1,ha2)"),
                 ({"matchLabels": {"safety.openkubes.org/in-place-only": "true"}}, "safety.openkubes.org/in-place-only=true")]
        for namespace_selector, want in cases:
            result = self.selector(namespace_selector)
            self.assertEqual((result.returncode, result.stdout.strip()), (0, want))

    def test_cluster_wide_and_other_selectors_are_errors(self):
        name = lambda op, values: {"key": "kubernetes.io/metadata.name", "operator": op, "values": values}
        for namespace_selector in (None, {}, {"matchLabels": {}}, {"matchExpressions": [{"key": "a", "operator": "Gt", "values": ["1"]}]},
                                   {"matchExpressions": [name("NotIn", ["kube-system"])]}, {"matchExpressions": [name("In", [])]},
                                   {"matchExpressions": [name("In", ["ha1"]), {"key": "x", "operator": "Exists"}]},
                                   {"matchExpressions": [name("In", ["ha1,kube-system"])]}, {"matchLabels": {"a": "b"}},
                                   {"matchLabels": {"safety.openkubes.org/in-place-only": "true", "a": "b"}}):
            result = self.selector(namespace_selector)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stdout, "")

    def test_preflight_requires_this_namespace_among_the_routed_ones(self):
        script = code("preflight.sh")
        self.assertIn('selector=$(jq -r -f "$HERE/label-selector.jq"', script)
        self.assertIn('routed=$(k get namespaces -l "$selector"', script)
        self.assertIn('check "extension routed to $NS" "$(case " $routed" in *" $NS "*) echo ok ;; *) echo no ;; esac)"', script)


if __name__ == "__main__":
    unittest.main()
