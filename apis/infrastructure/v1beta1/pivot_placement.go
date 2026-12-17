// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AdoptedBootstrapMachine identifies the completed Machine whose historical
// KubeadmConfig stays paused across transfer and recovery.
const AdoptedBootstrapMachine = "byoh.infrastructure.cluster.x-k8s.io/adopted-bootstrap-machine"

// ExistingNodePlacement binds a target administrator's placement to the
// adopted Machine, verified workload, and active target transfer.
type ExistingNodePlacement struct {
	MachineUID        string `json:"machineUID"`
	InfrastructureUID string `json:"infrastructureUID"`
	NodeUID           string `json:"nodeUID"`
	ProviderID        string `json:"providerID"`
	NodeMachineID     string `json:"nodeMachineID"`
	PivotAuthority
}

// PivotAuthority identifies one active target operation and the verified
// source fencing receipt that allowed the target operation to begin.
type PivotAuthority struct {
	SourceManagementUID string `json:"sourceManagementUID"`
	TargetManagementUID string `json:"targetManagementUID"`
	WorkloadUID         string `json:"workloadUID"`
	SlotUID             string `json:"slotUID"`
	RunID               string `json:"runID"`
	Epoch               string `json:"epoch"`
	PlanSHA256          string `json:"planSHA256"`
	SourceFenceSHA256   string `json:"sourceFenceSHA256"`
}

var (
	pivotDigest    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	lifecycleRun   = regexp.MustCompile(`^[a-f0-9]{32}$`)
	lifecycleEpoch = regexp.MustCompile(`^[1-9][0-9]{0,15}$`)
)

// ProtectedInPlaceNamespaceLabel routes the namespace to the No-Replacement Guard.
const ProtectedInPlaceNamespaceLabel = "safety.openkubes.org/in-place-only"

// Valid reports whether the transfer authority fields can identify a target
// operation. The active slot must still be read from the target API.
func (a PivotAuthority) Valid() bool {
	return a.SourceManagementUID != "" && a.WorkloadUID != "" && a.SourceManagementUID != a.WorkloadUID &&
		a.TargetManagementUID != "" && a.TargetManagementUID != a.SourceManagementUID && a.TargetManagementUID != a.WorkloadUID &&
		a.SlotUID != "" && lifecycleRun.MatchString(a.RunID) && lifecycleEpoch.MatchString(a.Epoch) &&
		pivotDigest.MatchString(a.PlanSHA256) && pivotDigest.MatchString(a.SourceFenceSHA256)
}

// VerifyExistingNodeAttachment checks the native controller's proposed
// attachment independently of the admission routes. Both webhooks also
// repeat the checks against their own live reads when the CAS is submitted.
func (v *ByoHostValidator) VerifyExistingNodeAttachment(ctx context.Context, old, next *ByoHost, bm *ByoMachine) error {
	ns, err := PlacementNamespace(ctx, v.reader, old.Namespace)
	if err != nil {
		return err
	}
	placement, err := decodePlacement(old, ns)
	if err != nil {
		return err
	}
	if placement.Adoption == nil {
		return errors.New("the previously provisioned host has no adoption approval")
	}
	return v.verifyExistingNodeClaim(ctx, old, next, ns, bm, placement)
}

func (v *ByoHostValidator) verifyExistingNodeClaim(ctx context.Context, old, next *ByoHost, ns *corev1.Namespace, bm *ByoMachine, placement Placement) error {
	adoption := placement.Adoption
	if adoption == nil || v.pivotWorkloadReader == nil || ns.Labels[ProtectedInPlaceNamespaceLabel] != "true" ||
		adoption.MachineUID == "" || adoption.NodeUID == "" || adoption.NodeMachineID == "" || !adoption.PivotAuthority.Valid() {
		return errors.New("existing-Node attachment requires a verified protected transfer")
	}
	ref := next.Spec.ByoMachineRef
	expected := ByoHostSpec{ByoMachineRef: ref}
	if bm == nil || ref == nil || ref.Name != bm.Name || !apiequality.Semantic.DeepEqual(old.Spec, ByoHostSpec{}) ||
		!apiequality.Semantic.DeepEqual(next.Spec, expected) || !next.DeletionTimestamp.IsZero() ||
		bm.UID == "" || ref.UID != bm.UID || string(bm.UID) != adoption.InfrastructureUID ||
		bm.Namespace != ns.Name || !bm.DeletionTimestamp.IsZero() ||
		!apiequality.Semantic.DeepEqual(old.Labels, next.Labels) || !apiequality.Semantic.DeepEqual(old.Annotations, next.Annotations) ||
		!apiequality.Semantic.DeepEqual(old.OwnerReferences, next.OwnerReferences) || !apiequality.Semantic.DeepEqual(old.Finalizers, next.Finalizers) {
		return errors.New("existing-Node attachment may set only the exact ByoMachine reference on a free host")
	}
	selector := bm.Spec.Selector
	if selector == nil || len(selector.MatchExpressions) != 0 ||
		selector.MatchLabels[PlacementGeneration] != placement.Generation || selector.MatchLabels[PlacementRole] != placement.Role ||
		!labels.SelectorFromSet(selector.MatchLabels).Matches(labels.Set(old.Labels)) {
		return errors.New("existing-Node attachment differs from the authorized placement selector")
	}
	machine, err := readPlacementMachine(ctx, v.reader, bm)
	if err != nil {
		return err
	}
	providerID := machine.Spec.ProviderID
	suffix, providerBelongsToHost := strings.CutPrefix(providerID, "byoh://"+old.Name+"/")
	if string(machine.UID) != adoption.MachineUID || bm.Spec.ProviderID != providerID ||
		adoption.ProviderID != providerID || !providerBelongsToHost || suffix == "" ||
		machine.Annotations[AdoptedNodeUID] != adoption.NodeUID ||
		(machine.Status.NodeRef.IsDefined() && machine.Status.NodeRef.Name != old.Name) {
		return errors.New("existing-Node attachment requires the adopted Machine and its sealed provider and Node identities")
	}
	cluster := &capi.Cluster{}
	clusterKey := client.ObjectKey{Namespace: ns.Name, Name: machine.Spec.ClusterName}
	if err := v.reader.Get(ctx, clusterKey, cluster); err != nil {
		return err
	}
	if string(cluster.UID) != placement.ClusterUID || !cluster.DeletionTimestamp.IsZero() ||
		!cluster.Spec.Topology.IsDefined() || bm.Labels[capi.ClusterNameLabel] != cluster.Name {
		return errors.New("existing-Node attachment differs from the verified target Cluster")
	}
	if err := VerifyPlacementOwner(ctx, v.reader, machine, cluster, placement.Role); err != nil {
		return err
	}
	if err := VerifyPivotTargetSlot(ctx, v.reader, adoption.PivotAuthority, "reattach"); err != nil {
		return err
	}
	if _, err := ReadPausedAdoptedBootstrap(ctx, v.reader, machine); err != nil {
		return err
	}

	reader, err := v.pivotWorkloadReader(ctx, clusterKey)
	if err != nil {
		return err
	}
	if err := VerifyLiveExistingNode(ctx, reader, adoption.WorkloadUID, old.Name, machine.Annotations[AdoptedNodeUID], providerID, adoption.NodeMachineID); err != nil {
		return err
	}
	return VerifyPivotTargetSlot(ctx, v.reader, adoption.PivotAuthority, "reattach")
}

// ReadPausedAdoptedBootstrap verifies ownership and the persisted bootstrap
// barrier independently of the placement marker.
func ReadPausedAdoptedBootstrap(ctx context.Context, reader client.Reader, machine *capi.Machine) (*unstructured.Unstructured, error) {
	const group = "bootstrap.cluster.x-k8s.io"
	ref := machine.Spec.Bootstrap.ConfigRef
	if machine.UID == "" || ref.APIGroup != group || ref.Kind != "KubeadmConfig" || ref.Name == "" ||
		machine.Spec.Bootstrap.DataSecretName == nil || *machine.Spec.Bootstrap.DataSecretName == "" {
		return nil, errors.New("the adopted Machine must retain its approved historical KubeadmConfig reference")
	}
	config := &unstructured.Unstructured{}
	config.SetAPIVersion(group + "/v1beta2")
	config.SetKind(ref.Kind)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: ref.Name}, config); err != nil ||
		config.GetUID() == "" || config.GetDeletionTimestamp() != nil {
		return nil, errors.New("the paused historical bootstrap configuration is unavailable")
	}
	annotations := config.GetAnnotations()
	pause, paused := annotations[capi.PausedAnnotation]
	owner := metav1.GetControllerOf(config)
	status, _, err := unstructured.NestedMap(config.Object, "status")
	if !paused || pause != "" || annotations[AdoptedBootstrapMachine] != machine.Name ||
		config.GetLabels()[capi.ClusterNameLabel] != machine.Spec.ClusterName ||
		owner == nil || owner.APIVersion != capi.GroupVersion.String() || owner.Kind != "Machine" ||
		owner.Name != machine.Name || owner.UID != machine.UID || len(config.GetOwnerReferences()) != 1 ||
		owner.BlockOwnerDeletion == nil || !*owner.BlockOwnerDeletion || err != nil ||
		(len(status) != 0 && !OnlyAdoptedBootstrapPausedCondition(status)) {
		return nil, errors.New("the historical bootstrap configuration must retain its adopted owner and permanent pause")
	}
	return config, nil
}

// OnlyAdoptedBootstrapPausedCondition recognizes the single status
// observation made by native CABPK before it returns without bootstrapping.
func OnlyAdoptedBootstrapPausedCondition(status map[string]any) bool {
	if len(status) != 1 {
		return false
	}
	conditions, ok := status["conditions"].([]any)
	if !ok || len(conditions) != 1 {
		return false
	}
	condition, ok := conditions[0].(map[string]any)
	return ok && condition["type"] == capi.PausedCondition && condition["status"] == string(metav1.ConditionTrue) &&
		condition["reason"] == capi.PausedReason
}

// ReadAdoptedHostIdentity binds the host agent to the sealed identity on
// its own admitted host record, without requiring permission to read Machines.
func ReadAdoptedHostIdentity(host *ByoHost) (*ExistingNodePlacement, error) {
	raw := host.Annotations[PlacementAuthorization]
	if raw == "" {
		return nil, nil
	}
	var placement Placement
	if err := json.Unmarshal([]byte(raw), &placement); err != nil {
		return nil, errors.New("invalid host placement authorization")
	}
	a := placement.Adoption
	if a == nil {
		return nil, nil
	}
	data, err := json.Marshal(placement)
	provider, matches := strings.CutPrefix(a.ProviderID, "byoh://"+host.Name+"/")
	if err != nil || string(data) != raw || placement.HostUID == "" || placement.HostUID != string(host.UID) ||
		a.NodeUID == "" || a.NodeMachineID == "" || !matches || provider == "" ||
		host.Spec.ByoMachineRef == nil || a.InfrastructureUID == "" || a.InfrastructureUID != string(host.Spec.ByoMachineRef.UID) ||
		!a.PivotAuthority.Valid() || host.Spec.BootstrapSecret != nil || host.Spec.InstallationSecret != nil {
		return nil, errors.New("the running host's adoption identity or exact attachment cannot be verified")
	}
	return a, nil
}

// VerifyLiveExistingNode independently verifies the workload API, Node and
// live kubelet lease using a direct authenticated workload reader.
func VerifyLiveExistingNode(ctx context.Context, reader client.Reader, workloadUID, nodeName, nodeUID, providerID, machineID string) error {
	if reader == nil {
		return errors.New("the authenticated live workload reader is unavailable")
	}
	system := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: "kube-system"}, system); err != nil {
		return err
	}
	var node corev1.Node
	if err := reader.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		return err
	}
	if string(system.UID) != workloadUID || !system.DeletionTimestamp.IsZero() ||
		string(node.UID) != nodeUID || !node.DeletionTimestamp.IsZero() ||
		node.Spec.ProviderID != providerID || node.Status.NodeInfo.MachineID != machineID {
		return errors.New("live workload or Node identity differs from the approved existing-Node attachment")
	}
	if !slices.ContainsFunc(node.Status.Conditions, func(condition corev1.NodeCondition) bool {
		return condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue
	}) {
		return errors.New("the approved workload Node is not Ready")
	}
	var lease coordinationv1.Lease
	if err := reader.Get(ctx, client.ObjectKey{Namespace: "kube-node-lease", Name: node.Name}, &lease); err != nil {
		return err
	}
	if !lease.DeletionTimestamp.IsZero() || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity != node.Name ||
		lease.Spec.RenewTime == nil || lease.Spec.LeaseDurationSeconds == nil || *lease.Spec.LeaseDurationSeconds <= 0 ||
		!slices.ContainsFunc(lease.OwnerReferences, func(owner metav1.OwnerReference) bool {
			return owner.APIVersion == "v1" && owner.Kind == "Node" && owner.Name == node.Name && owner.UID == node.UID
		}) || !time.Now().Before(lease.Spec.RenewTime.Add(time.Duration(*lease.Spec.LeaseDurationSeconds)*time.Second)) {
		return errors.New("the adopted workload Node has no current UID-bound kubelet lease")
	}
	return nil
}

// VerifyPivotTargetSlot checks the current independently identified target and
// requires the exact recorded operation, verified source fence, and stage.
func VerifyPivotTargetSlot(ctx context.Context, reader client.Reader, authority PivotAuthority, stage string) error {
	system := &corev1.Namespace{}
	if err := reader.Get(ctx, client.ObjectKey{Name: "kube-system"}, system); err != nil {
		return err
	}
	slot := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: "okx-lifecycle-system", Name: "lifecycle-operation"}, slot); err != nil {
		return err
	}
	data := slot.Data
	if !authority.Valid() || string(system.UID) != authority.TargetManagementUID || !system.DeletionTimestamp.IsZero() ||
		string(slot.UID) != authority.SlotUID || !slot.DeletionTimestamp.IsZero() ||
		data["managementUID"] != string(system.UID) || data["phase"] != "active" || data["operation"] != "protected-pivot" ||
		data["runID"] != authority.RunID || data["epoch"] != authority.Epoch || data["planSHA256"] != authority.PlanSHA256 || data["stage"] != stage ||
		data["sourceManagementUID"] != authority.SourceManagementUID || data["sourceFenceSHA256"] != authority.SourceFenceSHA256 {
		return errors.New("the target protected transfer does not authorize the requested stage or source fence")
	}
	return nil
}

func verifyAdoptedHostDestroy(ctx context.Context, reader client.Reader, authority PivotAuthority) error {
	system := &corev1.Namespace{}
	slot := &corev1.ConfigMap{}
	if err := reader.Get(ctx, client.ObjectKey{Name: "kube-system"}, system); err != nil {
		return err
	}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: "okx-lifecycle-system", Name: "lifecycle-operation"}, slot); err != nil {
		return err
	}
	if !authority.Valid() || string(system.UID) != authority.TargetManagementUID || !system.DeletionTimestamp.IsZero() ||
		string(slot.UID) != authority.SlotUID ||
		!slot.DeletionTimestamp.IsZero() || slot.Data["managementUID"] != string(system.UID) ||
		len(slot.Data) != 6 || slot.Data["phase"] != "active" || slot.Data["operation"] != "destroy" ||
		!lifecycleEpoch.MatchString(slot.Data["epoch"]) || !lifecycleRun.MatchString(slot.Data["runID"]) ||
		!pivotDigest.MatchString(slot.Data["planSHA256"]) {
		return errors.New("adopted host reset or detach requires explicit destroy on the original target lifecycle slot")
	}
	return nil
}
