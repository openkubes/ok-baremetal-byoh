# OpenKubes BYOH

## Operator path for v1.2.0

Install the [signed Universal Installer](https://github.com/openkubes/ok-cluster/releases/tag/v1.2.0) and verify the checksum and build attestation as described in the [installation guide](https://github.com/openkubes/ok-cluster/blob/v1.2.0/docs/byoh-installation.md). Use the [Trainer](https://trainer.openkubes.org/) and [CLI quickstart](https://github.com/openkubes/ok-cluster/blob/d1484039e27f76c50884c070b75c36a9f11c861f/README.md#quickstart--bring-your-own-hosts-byoh) for onboarding. The quickstart covers preparing Ubuntu hosts, verifying SSH fingerprints, provisioning, checking status and recovering interrupted operations.

Use the protected CLI path for upgrades from Kubernetes v1.36.6 to v1.36.7. See [In-Place Upgrade](09-in-place-upgrade.md) for the qualified topology and [Validation & Limitations](12-validation-limitations.md) for release boundaries.

## Native Cluster API reference

These chapters explain the provider internals and retain earlier native integration and lab evidence. Use the signed release documentation for operator procedures.

- [01 – Introduction](01-introduction.md)
- [02 – Architecture](02-architecture.md)
- [03 – Infrastructure Requirements](03-infrastructure-requirements.md)
- [04 – Management Cluster](04-management-cluster.md)
- [05 – Host Registration](05-host-registration.md)
- [06 – Cluster Provisioning](06-cluster-provisioning.md)
- [07 – Networking](07-networking.md)
- [08 – Cluster Operations](08-cluster-operations.md)
- [09 – In-Place Upgrade](09-in-place-upgrade.md)
- [10 – Safety & Recovery](10-safety-recovery.md)
- [11 – Cluster Lifecycle](11-cluster-lifecycle.md)
- [12 – Validation & Limitations](12-validation-limitations.md)

