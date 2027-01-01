# 12 – Validation & Limitations

## v1.2.0 release boundaries

- Use the signed installer and release locks. See the [installation guide](https://github.com/openkubes/ok-cluster/blob/v1.2.0/docs/byoh-installation.md) for supported operator platforms and host prerequisites. The [CLI quickstart](https://github.com/openkubes/ok-cluster/blob/d1484039e27f76c50884c070b75c36a9f11c861f/README.md#quickstart--bring-your-own-hosts-byoh) documents Ubuntu 24.04 amd64 hosts on a private IPv4 network and independently verified SSH host fingerprints.
- Keep infrastructure provisioning with the infrastructure owner. Use separate management and workload roles, review protected lifecycle plans and keep exported credentials private.
- Kubernetes API audit records are local from first boot. Configure and verify the pinned off-host collector when an independent audit copy is required. Use the documented CLI recovery for supported interrupted installs or teardowns.
- The [v1.2.0 release evidence](https://github.com/openkubes/ok-cluster/releases/tag/v1.2.0) covers a protected v1.36.6 to v1.36.7 upgrade with three control planes and one worker. Fresh unattended multicluster deployment through the public CLI remains unqualified. Protected scale-out remains disabled. General snapshot restore, rollback, disaster recovery and Protected Cluster Move are outside the release scope.

## Historical native integration evidence

For the original test scope and findings, see the [archived native guide](https://github.com/openkubes/ok-baremetal-byoh/tree/562f7e4cbaee6cdf935a17107e9bfce75b9d8d46/docs/advanced-guide).

## Reference E2E: 24 November 2026

CAPI v1.14.4; three stacked-etcd control planes and two workers; Ubuntu 24.04.5; containerd 2.3.7; Kubernetes v1.36.6 to v1.37.2; Cilium 1.21.0-pre.4 under a lab-only exception. The project evidence reports 5/5 Nodes Ready, 20/20 Machine/ByoMachine/ByoHost/Node UIDs retained, unchanged etcd member IDs, 3/3 healthy etcd members and no Machine replacement. The supplied project briefing reports 70/70 netcheck PASS and 2,216 worker-phase API probes without error. Control-plane API probes did experience failures; do not claim zero downtime. Worker timings are lab observations, not performance guarantees.

The published protocol records component revisions and hashes, including changes made during recovery. It distinguishes scripts actually used from later fixes. Independently rebuilt artifacts were bit-identical in the lab, but were not signed. PR #40 agent was merged after the run and is not part of the validated historical artifact set.

## Native integration limits

Review enrollment permissions, credential lifetime and Guard trust before adopting the native examples. Namespace-scoped allocation alone does not provide tenant isolation. The historical examples do not grant approval to bypass host or admission checks or to run destructive recovery.

References: [README](../../README.md), [E2E protocol](../scaleway-kubeadm-e2e/inplace-upgrade-testprotocol.md), [Host registration](../host_registration.md). <!-- provider-neutrality: allow (link to the labeled Scaleway E2E evidence protocol) -->
