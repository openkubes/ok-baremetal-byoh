#!/usr/bin/env python3
# Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
# SPDX-License-Identifier: Apache-2.0
"""Verify a separate workload operator credential for a completed protected Pivot."""

import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import ssl
import stat
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from kubeconfig_identity import Mismatch, decoded, workload


SHA = re.compile(r"[a-f0-9]{64}")
UID = re.compile(r"[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}")
NAME = re.compile(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?")
RUN = re.compile(r"[a-f0-9]{32}")
EPOCH = re.compile(r"[1-9][0-9]{0,15}")
POST_PIVOT_CONTRACT = "protected-upgrade-v1"
LIFECYCLE_NAMESPACE = "okx-lifecycle-system"
PLAN = "safety.openkubes.org/pivot-plan"
CLUSTER_LABEL = "cluster.x-k8s.io/cluster-name"
LIMIT = 256 * 1024
REQUEST_KEYS = {"runID", "completionUID", "activationSHA256", "operatorKubeconfig", "operatorKubeconfigSHA256",
                "upgradeRunID", "upgradeEpoch", "upgradePlanSHA256"}
ACTIVATION_UIDS = ("sourceManagementUID", "targetManagementUID", "targetNamespaceUID", "targetClusterUID",
                   "targetKCPUID", "targetSlotUID", "targetSecretUID", "workloadUID")
ACTIVATION_HASHES = ("planSHA256", "sourceFenceSHA256", "sourceCAPICredentialSHA256", "targetKubeconfigSHA256",
                     "workloadCASHA256", "targetPKISHA256", "sourceEtcdFenceSHA256", "sourceCAPIPublicKeySHA256")


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def record(raw):
    def unique(pairs):
        value = dict(pairs)
        if len(pairs) != len(value):
            raise Mismatch("a credential input contains duplicate fields")
        return value

    value = json.loads(raw, object_pairs_hook=unique)
    if not isinstance(value, dict):
        raise Mismatch("a credential input was not a record")
    return value


def read_private(path, digest):
    if not isinstance(digest, str) or not SHA.fullmatch(digest):
        raise Mismatch("an explicit SHA-256 is required for the operator input")
    path = Path(path)
    if not path.is_absolute() or path.resolve(strict=True) != path:
        raise Mismatch("the operator input path must be canonical and absolute")
    with os.fdopen(os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as stream:
        meta = os.fstat(stream.fileno())
        if not stat.S_ISREG(meta.st_mode) or meta.st_uid != os.getuid() or meta.st_mode & 0o077:
            raise Mismatch("the operator input must be an owner-only regular file")
        raw = stream.read(LIMIT + 1)
    if not raw or len(raw) > LIMIT or sha(raw) != digest:
        raise Mismatch("the operator input differs from its approved bytes or size limit")
    return raw


def command(args, failure, *, data=None):
    try:
        result = subprocess.run(args, input=data, capture_output=True, timeout=24)
    except (OSError, subprocess.TimeoutExpired):
        raise Mismatch(failure) from None
    if result.returncode:
        raise Mismatch(failure)
    return result.stdout


def get(kube, kind, name, namespace=None):
    scope = () if namespace is None else ("-n", namespace)
    obj = record(command((*kube, *scope, "get", f"{kind}/{name}", "-o", "json"), "an approved API read failed"))
    meta = obj["metadata"]
    if (meta.get("name"), meta.get("namespace")) != (name, namespace) or meta.get("deletionTimestamp"):
        raise Mismatch("an approved object differs from its live name or namespace")
    return obj


def write_private(path, data):
    with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600), "wb") as stream:
        stream.write(data)


def view(path, raw):
    write_private(path, raw)
    try:
        return record(command(("kubectl", "--kubeconfig", str(path), "config", "view", "--raw", "-o", "json"),
                              "a credential kubeconfig could not be decoded"))
    finally:
        path.unlink()


def certificate(config, endpoint, ca):
    context = workload(config, endpoint, ca)
    [binding] = config["contexts"]
    [cluster] = config["clusters"]
    [user] = config["users"]
    if (not context or config.get("current-context") != context or set(binding["context"]) != {"cluster", "user"}
            or binding["context"]["cluster"] != cluster["name"] or binding["context"]["user"] != user["name"]
            or set(user["user"]) != {"client-certificate-data", "client-key-data"}
            or not decoded(user["user"]["client-key-data"])):
        raise Mismatch("the workload operator path requires one context and an embedded client certificate and key")
    cert = decoded(user["user"]["client-certificate-data"])
    if not cert or cert.count(b"-----BEGIN CERTIFICATE-----") != 1:
        raise Mismatch("the operator path requires a single client certificate")
    return context, cert


def public_key(cert):
    public = command(("openssl", "x509", "-noout", "-pubkey"), "a client certificate public key could not be read", data=cert)
    for kind, args in ((b"rsa", ("rsa", "-modulus", "-noout")),
                       (b"ec", ("ec", "-pubout", "-conv_form", "uncompressed", "-param_enc", "named_curve", "-outform", "DER")),
                       (b"spki", ("pkey", "-pubout", "-outform", "DER"))):
        result = subprocess.run(("openssl", *args, "-pubin"), input=public, capture_output=True, timeout=10)
        if not result.returncode and result.stdout:
            return sha(kind + b"\0" + result.stdout)
    raise Mismatch("a client public key could not be verified")


def completion(kube, request, namespace, cluster_uid):
    obj = get(kube, "configmap", f"okx-pivot-completed-{request['runID']}", LIFECYCLE_NAMESPACE)
    meta = obj["metadata"]
    raw = obj["data"]["activation"].encode()
    if (obj.get("immutable") is not True or obj.get("binaryData") or set(obj["data"]) != {"activation"}
            or meta.get("uid") != request["completionUID"] or meta.get("ownerReferences") or meta.get("finalizers")
            or sha(raw) != request["activationSHA256"]):
        raise Mismatch("the original immutable Pivot completion differs from the approved readback")
    approved = record(raw)
    if (set(approved) != {*ACTIVATION_UIDS, *ACTIVATION_HASHES, "runID", "epoch", "schemaVersion", "targetPKIUIDs", "targetPlacement"}
            or approved["schemaVersion"] != "okx-pivot-target-activation/v4" or approved["runID"] != request["runID"]
            or approved["targetClusterUID"] != cluster_uid or any(not SHA.fullmatch(approved[key]) for key in ACTIVATION_HASHES)
            or any(not UID.fullmatch(approved[key]) for key in ACTIVATION_UIDS)
            or not EPOCH.fullmatch(approved["epoch"])
            or meta.get("annotations", {}).get(PLAN) != approved["planSHA256"]
            or get(kube, "namespace", "kube-system")["metadata"]["uid"] != approved["targetManagementUID"]):
        raise Mismatch("the approved Pivot completion belongs to a different target management or Cluster")
    ns = get(kube, "namespace", namespace)["metadata"]
    if ns["uid"] != approved["targetNamespaceUID"] or ns.get("labels", {}).get("safety.openkubes.org/in-place-only") != "true":
        raise Mismatch("the approved Pivot destination namespace changed or lost its protection")
    slot = get(kube, "configmap", "lifecycle-operation", LIFECYCLE_NAMESPACE)
    claim = {"managementUID": approved["targetManagementUID"], "phase": "active", "operation": "protected-upgrade",
             "epoch": request["upgradeEpoch"], "runID": request["upgradeRunID"], "planSHA256": request["upgradePlanSHA256"],
             "targetClusterUID": cluster_uid, "pivotCompletionUID": request["completionUID"],
             "pivotActivationSHA256": request["activationSHA256"], "operatorKubeconfigSHA256": request["operatorKubeconfigSHA256"]}
    if (slot["metadata"].get("uid") != approved["targetSlotUID"] or slot.get("immutable") is True
            or int(claim["epoch"]) <= int(approved["epoch"]) or claim["runID"] == approved["runID"] or slot.get("data") != claim):
        raise Mismatch("the lifecycle slot does not hold this exact post-Pivot upgrade claim")
    return approved


def verify_nodes(client, placement):
    if not isinstance(placement, dict) or not placement:
        raise Mismatch("the original completed Pivot placement is missing")
    expected = {}
    for name, row in placement.items():
        node_uid, provider, machine_id = (row[key] for key in ("nodeUID", "providerID", "machineID"))
        if (not NAME.fullmatch(name) or not UID.fullmatch(node_uid) or not isinstance(provider, str) or not provider
                or not re.fullmatch(r"[a-f0-9]{32}", machine_id)):
            raise Mismatch("the original completed Pivot placement is invalid")
        expected[name] = node_uid, provider, machine_id
    nodes = record(command((*client, "get", "nodes", "-o", "json"), "the original workload Nodes could not be read"))["items"]
    if any(len(set(values)) != len(expected) for values in zip(*expected.values(), strict=True)):
        raise Mismatch("the original completed Pivot placement is not one-to-one")
    observed = {node["metadata"]["name"]: (node["metadata"]["uid"], node["spec"].get("providerID"),
                 node["status"]["nodeInfo"].get("machineID")) for node in nodes if not node["metadata"].get("deletionTimestamp")}
    if len(nodes) != len(expected) or observed != expected:
        raise Mismatch("the live workload Nodes differ from the original completed Pivot placement")


def verify(arguments):
    request_path, request_sha, mgmt_path, mgmt_context, namespace, name, cluster_uid, temporary = arguments
    request = record(read_private(request_path, request_sha))
    if (set(request) != REQUEST_KEYS or not all(isinstance(value, str) for value in request.values())
            or not RUN.fullmatch(request["runID"]) or not UID.fullmatch(request["completionUID"])
            or not RUN.fullmatch(request["upgradeRunID"]) or not EPOCH.fullmatch(request["upgradeEpoch"])
            or any(not SHA.fullmatch(request[key]) for key in ("activationSHA256", "upgradePlanSHA256"))
            or not NAME.fullmatch(name) or not NAME.fullmatch(namespace)
            or not UID.fullmatch(cluster_uid)):
        raise Mismatch("the Pivot operator request does not identify an exact completed operation")
    raw_operator = read_private(request["operatorKubeconfig"], request["operatorKubeconfigSHA256"])
    kube = ("kubectl", "--kubeconfig", mgmt_path, "--context", mgmt_context, "--request-timeout=20s")
    cluster = get(kube, "clusters.cluster.x-k8s.io", name, namespace)
    if (cluster["metadata"]["uid"] != cluster_uid or cluster["spec"].get("paused")
            or "cluster.x-k8s.io/paused" in cluster["metadata"].get("annotations", {})):
        raise Mismatch("the approved Pivot Cluster changed or is still paused")
    approved = completion(kube, request, namespace, cluster_uid)
    cp = cluster["spec"]["controlPlaneRef"]
    if (cp["apiGroup"] != "controlplane.cluster.x-k8s.io" or cp["kind"] != "KubeadmControlPlane"
            or cp.get("namespace", namespace) != namespace or "apiVersion" in cp
            or not re.fullmatch(r"[a-z0-9][a-z0-9.-]{0,252}", cp["name"])):
        raise Mismatch("the Pivot control plane reference is outside the completed workload")
    control = get(kube, "kubeadmcontrolplanes.controlplane.cluster.x-k8s.io", cp["name"], namespace)
    if control["metadata"]["uid"] != approved["targetKCPUID"]:
        raise Mismatch("the original destination control plane changed")
    published = cluster["spec"]["controlPlaneEndpoint"]
    if (str(ipaddress.IPv4Address(published["host"])) != published["host"]
            or type(published["port"]) is not int or not 1 <= published["port"] <= 65535):
        raise Mismatch("the Pivot workload endpoint must use its recorded native IPv4 address")
    endpoint = f"https://{published['host']}:{published['port']}"
    ca_secret = get(kube, "secret", f"{name}-ca", namespace)
    ca = ca_secret["data"]["tls.crt"]
    ca_meta = ca_secret["metadata"]
    if (ca_secret.get("immutable") is not True or ca_secret.get("type") != "cluster.x-k8s.io/secret"
            or set(ca_secret["data"]) != {"tls.crt"} or ca_meta["uid"] != record(approved["targetPKIUIDs"])[f"{name}-ca"]
            or ca_meta.get("annotations", {}).get(PLAN) != approved["planSHA256"]
            or sha(decoded(ca)) != approved["workloadCASHA256"]):
        raise Mismatch("the destination serving CA differs from the original workload trust")
    secret = get(kube, "secret", f"{name}-kubeconfig", namespace)
    meta = secret["metadata"]
    current_cap = decoded(secret["data"]["value"])
    if (secret.get("type") != "Opaque" or secret.get("immutable") is not True or set(secret["data"]) != {"value"}
            or meta.get("uid") != approved["targetSecretUID"] or meta.get("ownerReferences") or meta.get("finalizers")
            or meta.get("labels", {}).get(CLUSTER_LABEL) != name or meta.get("annotations", {}).get(PLAN) != approved["planSHA256"]
            or sha(current_cap) != approved["targetKubeconfigSHA256"]):
        raise Mismatch("the separate CAPI workload credential differs from the completed Pivot")
    scratch = Path(temporary).resolve(strict=True)
    cap = view(scratch / "pivot-capi-input.kubeconfig", current_cap)
    operator = view(scratch / "pivot-operator-input.kubeconfig", raw_operator)
    _, cap_cert = certificate(cap, endpoint, ca)
    context, operator_cert = certificate(operator, endpoint, ca)
    operator_leaf = ssl.PEM_cert_to_DER_cert(operator_cert.decode("ascii"))
    operator_key = public_key(operator_cert)
    if (not operator_leaf or sha(operator_leaf) == approved["sourceCAPICredentialSHA256"]
            or operator_key in (approved["sourceCAPIPublicKeySHA256"], public_key(cap_cert))):
        raise Mismatch("the workload operator credential must be separate from the source and destination CAPI clients")
    candidate = scratch / "pivot-verified-operator.json"
    write_private(candidate, json.dumps(operator).encode())
    client = ("kubectl", "--kubeconfig", str(candidate), "--context", context, "--request-timeout=20s")
    if get(client, "namespace", "kube-system")["metadata"]["uid"] != approved["workloadUID"]:
        raise Mismatch("the operator credential reaches a different live workload UID")
    verify_nodes(client, approved["targetPlacement"])
    if completion(kube, request, namespace, cluster_uid) != approved:
        raise Mismatch("the Pivot completion changed during workload readback")
    os.link(candidate, scratch / "workload.kubeconfig", follow_symlinks=False)
    candidate.unlink()
    print(context)


if __name__ == "__main__":
    try:
        verify(sys.argv[1:])
    except Mismatch as error:
        print(f"refused: {error}", file=sys.stderr)
        raise SystemExit(1) from None
    except (OSError, ValueError, TypeError, KeyError, AttributeError, subprocess.TimeoutExpired):
        print("refused: the Pivot workload operator input or live identity was malformed", file=sys.stderr)
        raise SystemExit(1) from None
