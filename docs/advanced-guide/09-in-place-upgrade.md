# 09 – In-Place Upgrade

## Protected CLI upgrade in v1.2.0

Follow the [CLI quickstart](https://github.com/openkubes/ok-cluster/blob/d1484039e27f76c50884c070b75c36a9f11c861f/README.md#quickstart--bring-your-own-hosts-byoh) for `ok upgrade run` and `ok upgrade verify`. The qualified Kubernetes transition is v1.36.6 to v1.36.7 on a workload with three control planes, one worker and a preconfigured TCP API frontend. Review the bound plan. The runtime verifies identities and health, retains Guard enforcement and closes the temporary upgrade grants after successful verification.

If the upgrade stops, retain the evidence and follow the release diagnostics. Review and remediate a failed Cilium Secret-access check through the [original Cilium ownership model](https://github.com/openkubes/ok-lab/blob/291b9998d3f037bb148a3497f9c37a048c145316/docs/cilium-upgrade.md#remediate-an-existing-installation-that-fails-the-secret-access-check) before retrying.

## Historical native lab procedure

The sections below describe the v1.36.6 to v1.37.2 transition under CAPI v1.14.4, exercised in a five-host lab on 24 November 2026. The artifacts and pending checks in that lab are specific to its run.

![Controlled upgrade sequence](images/upgrade.svg)

## Prerequisites and gates

Verify the reviewed package lock, image digests and agent binary; compatible CNI; management/workload identity; healthy baseline and UID snapshot; independently stored etcd backup with restore verification; discovered Runtime Extension and actual hook behavior; configured trusted registry, protected namespace and fail-closed Guard; scoped drainer credentials; authorization identities; KCP surge zero; and full applicable test suites. The latest agent from PR #40 must be independently verified and validated in the next lab run, not described as tested in the historical run.

## Declare and authorize intent

A grant is bound to the KCP or MachineDeployment UID and exact source/target versions, with a defined expiration. Use one grant per target, without machineUID; overlapping valid grants cause ambiguity and denial. Separate approver and initiator identities. Review generated grants before creation and claim. Grant expiry does not authorize removal of protection or destructive recovery.

The authorized initiator changes the KCP version first, then the worker MachineDeployment template version only after control-plane completion. Use resourceVersion-bound changes and the repository's reviewed procedures. No unconditional patch command is provided because identity and grant checks are essential.

## Host execution

RuntimeSDK hooks evaluate in-place eligibility. Unsupported changes can result in CAPI replacement attempts; the configured Guard must reject unauthorized fallback. The extension verifies the Machine/ByoMachine/ByoHost chain, waits for the explicit host approval, drains using eviction respecting PDBs, and requests execution. The agent persists checkpoints, verifies package hashes, upgrades kubeadm and kubelet, and reports observed versions. The extension verifies the Node independently and uncordons after success.

CAPI chooses the next eligible Machine; the operator must verify which host is selected, not force selection through deletion annotations. Control planes precede workers. Approve exactly one host and wait for verified completion before the next. The one-host-at-a-time check is not an atomic lock.

## Operational tooling

The repository provides `hack/inplace/preflight.sh`, `progress.sh`, `host-step.sh`, `uids.py`, `monitor.sh`, `netcheck.sh`, `render_grant.py` and `etcd-snapshot.sh`. Use the documented arguments and explicit identity environment in the pinned runbook, not inferred invocation flags. Inspect the actual hook response before approving a host. Stop on unexpected denial, inconsistent versions, unhealthy etcd, failed readiness or evidence mismatch.

## HITL versus HOTL

Manual host approvals (HITL) were validated. Plan-level authorization with automated host release (HOTL) remains pending E2E validation. Future automation must enforce serialization, current grant validity, health and identity gates, explicit stop conditions and durable audit evidence. It must not simply annotate all hosts in advance.

References: [Runbook](../inplace-upgrade.md), [Executed E2E protocol](../scaleway-kubeadm-e2e/inplace-upgrade-testprotocol.md). <!-- provider-neutrality: allow (link to the labeled Scaleway E2E evidence protocol) -->
