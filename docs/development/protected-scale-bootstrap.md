# Protected scale-out bootstrap qualification

The OKLab CAPI lock pins CABPK v1.14.4, source
`4356c154f4a76b8939748ef7ebc2d0793ffe47e8`, OCI index
`sha256:674dd5e666d209c7bdb72525dd3bb40a670c068bd12d610b596b532a84463e62`
and linux/amd64 manifest
`sha256:e52744f0f9f05e3eee91ed236fd988244b5441e9689fe66a86286a7381970a8f`.
Configure `BYOH_SCALE_BOOTSTRAP_USER` from the verified CABPK Deployment's
namespace and ServiceAccount. It must differ from the CAPI core, BYOH and
Guard claim principals. An unconfigured Guard keeps its legacy behavior.

In the pinned source, `joinWorker` invokes `reconcileDiscovery` before
`storeBootstrapData`. The deferred CAPI patch helper writes conditions,
spec and status separately, and attempts the status patch if the spec
patch fails. The Guard accepts only native initialization of the token,
Cluster endpoint and CA hashes on the exact Machine-owned bootstrap clone.
The native data reference can be published only after those discovery
fields are present on the same live UID. The Guard checks claim expiry
after its last reads, including after a claim submission. If a submission
has an ambiguous outcome, preserve the consumed grant and lifecycle slot.

Run the actual pinned CABPK reconciler through the disposable API server
and production Guard routes, without changing production Go requirements:

```bash
qualification="$(mktemp -d)"
cp go.mod "$qualification/cabpk.mod"
cp go.sum "$qualification/cabpk.sum"
go mod edit -modfile="$qualification/cabpk.mod" \
  -require=sigs.k8s.io/cluster-api@v1.14.4 \
  -require=sigs.k8s.io/cluster-api/api@v1.14.4
KUBEBUILDER_ASSETS=/path/to/envtest go test -mod=mod -modfile="$qualification/cabpk.mod" \
  ./internal/safety/noreplacement/admissiontest -run '^TestScaleJoinAdmissionChain$' -count=1 -v
```

The test exercises native discovery and a fenced discovery failure. The
disposable fixture can attribute the token to its sole issuer, delete
the exact UID and resourceVersion, and prove pre-expiry HTTP 401. It checks
that CABPK does not recreate the token after a Machine has a NodeRef. In the
fenced case it also removes the data Secret owned by the original clone.
The rest of the worker-join chain uses API fixtures.

An admission denial cannot undo CABPK's earlier calls to the workload API.
If discovery never persists, a generic workload token has no operation
identifier usable by the failure handler. A receipt without the original
token identity cannot establish revocation. Keep that operation
indeterminate and hold the slot and grant. The disposable fixture's
sole-issuer cleanup is not an operational recovery mechanism.
