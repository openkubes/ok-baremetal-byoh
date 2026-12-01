# Opt-in placement for managed topologies

A management administrator enables placement when creating a dedicated workload namespace. Set the label `byoh.infrastructure.cluster.x-k8s.io/placement-required: "true"`. Namespace admission accepts it from `byoh:placement-admins` or `system:masters`, subject to existing Kubernetes RBAC. The label is immutable for the life of the namespace. Existing namespaces keep their legacy behavior. In-place conversion of an existing namespace is outside this contract.

Run the provider with the rendered components, including both fail-closed validators, the controller service account and its read permissions for Namespace, KCP, MachineSet and MachineDeployment. The Pod downward API supplies the manager service account identity for authorized claims. A deployment must verify the new components and webhook configuration before creating a placement namespace. An older controller cannot claim opted-in hosts through the new admission contract merely by adding selector labels.

After creating the native Cluster and verifying its live UID, an authorized administrator can write the two reserved ByoHost labels, `placement-generation` and `placement-role`, and the `placement-authorization` annotation. All three use the prefix `byoh.infrastructure.cluster.x-k8s.io/`. Use one UID/resourceVersion-bound write per host. The annotation is a compact JSON object in this order.

```json
{"hostUID":"host-uid","namespaceUID":"namespace-uid","clusterUID":"cluster-uid","role":"worker","generation":"generation-token"}
```

Generate a fresh token for a new workload Cluster and preserve it across retries, scale and upgrades of that Cluster. The native ByoMachine template selects the token and role with `matchLabels`. Supported roles are `control-plane` and `worker`. Only free, non-deleting hosts can receive authorization. Agent registration can still create an unlabeled object and report status. Admission rejects agent writes to reserved ownership and placement fields.

The controller keeps native selection, attachment and conflict handling. A protected claim requires a live ByoMachine, its Machine's reverse infrastructure reference and exact CAPI owner chain. The control-plane chain uses the Cluster's KubeadmControlPlane. The worker chain uses MachineSet and MachineDeployment. Admission verifies the same host grant and Bootstrap Secret identity for that claim. The claim patch tests the host UID and resourceVersion before persisting the reference.

Quarantine or revoke by atomically removing all three placement fields from the same authorized host object. The namespace remains opted in and the host becomes unclaimable. A competing claim either precedes that write or fails its original preconditions. Existing controller detach behavior remains available for an attached host. A same-name host created later receives a fresh UID and cannot use the old authorization.

The claim transaction is on the ByoHost. CAPI objects are read through the API at admission and are managed by trusted principals. Before authorized reconfiguration of a consumer or ownership chain, fence the affected host authorization. Kubernetes does not offer a multi-object transaction for those objects. Keep CAPI owner and selector writes inside the management trust boundary. Namespace labels, per-host authorization, verification and claim identities remain independent for sibling namespaces. Cross-namespace fleet assignment, endpoint reservation, shared Guard registry operations and management-wide lifecycle serialization are separate operator concerns.
