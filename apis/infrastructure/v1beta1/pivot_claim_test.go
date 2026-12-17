// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

type existingClaimFixture struct {
	old, next *ByoHost
	infra     *ByoMachine
	namespace *corev1.Namespace
	slot      *corev1.ConfigMap
	machine   *capi.Machine
	cluster   *capi.Cluster
	control   *unstructured.Unstructured
	bootstrap *unstructured.Unstructured
}

func newExistingClaimFixture(t *testing.T) existingClaimFixture {
	t.Helper()
	const namespace, clusterName, providerID = "example", "original", "byoh://host/instance"
	const cpVersion, bootstrapGroup = "controlplane.cluster.x-k8s.io/v1beta2", "bootstrap.cluster.x-k8s.io"
	authority := PivotAuthority{SourceManagementUID: "source", TargetManagementUID: "target", WorkloadUID: "workload", SlotUID: "slot",
		RunID: strings.Repeat("a", 32), Epoch: "4", PlanSHA256: strings.Repeat("b", 64), SourceFenceSHA256: strings.Repeat("c", 64)}
	placement := Placement{HostUID: "host-uid", NamespaceUID: "namespace", ClusterUID: "cluster", Role: controlPlaneRole, Generation: "generation",
		Adoption: &ExistingNodePlacement{MachineUID: "machine", InfrastructureUID: "infra", NodeUID: "node", ProviderID: providerID,
			NodeMachineID: "machine-id", PivotAuthority: authority}}
	encoding, err := json.Marshal(placement)
	if err != nil {
		t.Fatal(err)
	}
	placementLabels := map[string]string{PlacementRole: placement.Role, PlacementGeneration: placement.Generation}
	old := &ByoHost{ObjectMeta: metav1.ObjectMeta{Name: "host", Namespace: namespace, UID: "host-uid",
		Labels: placementLabels, Annotations: map[string]string{PlacementAuthorization: string(encoding)}}}
	next := old.DeepCopy()
	next.Spec.ByoMachineRef = &ByoMachineReference{Name: "infra", UID: "infra"}
	cluster := &capi.Cluster{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace, UID: "cluster"},
		Spec: capi.ClusterSpec{Topology: capi.Topology{Version: "v1.36.6"}, ControlPlaneRef: capi.ContractVersionedObjectReference{
			APIGroup: cpGroup, Kind: "KubeadmControlPlane", Name: "control"}}}
	control := &unstructured.Unstructured{}
	control.SetAPIVersion(cpVersion)
	control.SetKind("KubeadmControlPlane")
	control.SetName("control")
	control.SetNamespace(namespace)
	control.SetUID("control")
	control.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: capi.GroupVersion.String(), Kind: "Cluster", Name: clusterName, UID: cluster.UID}})
	machineOwner := metav1.OwnerReference{APIVersion: capi.GroupVersion.String(), Kind: "Machine", Name: "machine", UID: "machine",
		Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true)}
	machine := &capi.Machine{ObjectMeta: metav1.ObjectMeta{Name: machineOwner.Name, Namespace: namespace, UID: machineOwner.UID,
		Annotations: map[string]string{AdoptedNodeUID: "node"}, OwnerReferences: []metav1.OwnerReference{
			{APIVersion: cpVersion, Kind: "KubeadmControlPlane", Name: "control", UID: "control", Controller: ptr.To(true)},
		}}, Spec: capi.MachineSpec{ClusterName: clusterName, ProviderID: providerID,
		InfrastructureRef: capi.ContractVersionedObjectReference{APIGroup: GroupVersion.Group, Kind: "ByoMachine", Name: "infra"},
		Bootstrap: capi.Bootstrap{DataSecretName: ptr.To("historical-data"), ConfigRef: capi.ContractVersionedObjectReference{
			APIGroup: bootstrapGroup, Kind: "KubeadmConfig", Name: "bootstrap"}}}}
	infra := &ByoMachine{ObjectMeta: metav1.ObjectMeta{Name: "infra", Namespace: namespace, UID: "infra",
		OwnerReferences: []metav1.OwnerReference{machineOwner}, Labels: map[string]string{capi.ClusterNameLabel: clusterName}},
		Spec: ByoMachineSpec{ProviderID: providerID, Selector: &metav1.LabelSelector{MatchLabels: maps.Clone(placementLabels)}}}
	bootstrap := &unstructured.Unstructured{}
	bootstrap.SetAPIVersion(bootstrapGroup + "/v1beta2")
	bootstrap.SetKind("KubeadmConfig")
	bootstrap.SetNamespace(namespace)
	bootstrap.SetName("bootstrap")
	bootstrap.SetUID("bootstrap")
	bootstrap.SetOwnerReferences([]metav1.OwnerReference{machineOwner})
	bootstrap.SetLabels(map[string]string{capi.ClusterNameLabel: clusterName})
	bootstrap.SetAnnotations(map[string]string{capi.PausedAnnotation: "", AdoptedBootstrapMachine: machine.Name})
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace, UID: "namespace",
		Labels: map[string]string{PlacementMode: PlacementModeEnabled, ProtectedInPlaceNamespaceLabel: "true"}}}
	slot := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "okx-lifecycle-system", Name: "lifecycle-operation", UID: "slot"},
		Data: map[string]string{"managementUID": "target", "phase": "active", "operation": "protected-pivot", "stage": "reattach",
			"runID": authority.RunID, "epoch": authority.Epoch, "planSHA256": authority.PlanSHA256,
			"sourceManagementUID": authority.SourceManagementUID, "sourceFenceSHA256": authority.SourceFenceSHA256}}
	return existingClaimFixture{old: old, next: next, infra: infra, namespace: ns, slot: slot, machine: machine,
		cluster: cluster, control: control, bootstrap: bootstrap}
}

func (f existingClaimFixture) validator(t *testing.T) *ByoHostValidator {
	t.Helper()
	scheme := pivotTestScheme(t)
	for _, add := range []func(*runtime.Scheme) error{AddToScheme, capi.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	targetSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "target"}}
	workloadSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "workload"}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "host", UID: "node"}, Spec: corev1.NodeSpec{ProviderID: "byoh://host/instance"},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{MachineID: "machine-id"},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-node-lease", Name: "host",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: "host", UID: "node"}}},
		Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("host"), RenewTime: ptr.To(metav1.NewMicroTime(time.Now())), LeaseDurationSeconds: ptr.To(int32(60))}}
	workload := fake.NewClientBuilder().WithScheme(scheme).WithObjects(workloadSystem, node, lease).Build()
	target := fake.NewClientBuilder().WithScheme(scheme).WithObjects(targetSystem, f.namespace, f.infra, f.slot,
		f.cluster, f.machine, f.control, f.bootstrap).Build()
	return NewByoHostValidator(scheme).WithPlacement(target, "native").WithPivotPlacement(func(_ context.Context, key client.ObjectKey) (client.Reader, error) {
		if key != client.ObjectKeyFromObject(f.cluster) {
			t.Fatalf("workload reader received the wrong management lookup key: %v", key)
		}
		return workload, nil
	})
}

func TestExistingNodeClaimBindsTheExactAttachment(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*existingClaimFixture)
	}{
		{name: "exact existing control-plane attachment"},
		{name: "namespace protection removed", mutate: func(f *existingClaimFixture) { delete(f.namespace.Labels, ProtectedInPlaceNamespaceLabel) }},
		{name: "attachment omitted", mutate: func(f *existingClaimFixture) { f.next.Spec.ByoMachineRef = nil }},
		{name: "wrong infrastructure name", mutate: func(f *existingClaimFixture) { f.next.Spec.ByoMachineRef.Name = "other" }},
		{name: "wrong infrastructure UID", mutate: func(f *existingClaimFixture) { f.next.Spec.ByoMachineRef.UID = "other" }},
		{name: "bootstrap payload added", mutate: func(f *existingClaimFixture) { f.next.Spec.BootstrapSecret = &corev1.ObjectReference{Name: "fresh"} }},
		{name: "reset requested", mutate: func(f *existingClaimFixture) { f.next.Spec.ResetRequested = true }},
		{name: "host relabeled", mutate: func(f *existingClaimFixture) { f.next.Labels["unrelated"] = "changed" }},
		{name: "host annotation changed", mutate: func(f *existingClaimFixture) { f.next.Annotations["unrelated"] = "changed" }},
		{name: "host owner changed", mutate: func(f *existingClaimFixture) { f.next.OwnerReferences = []metav1.OwnerReference{{Kind: "ConfigMap"}} }},
		{name: "host finalizer changed", mutate: func(f *existingClaimFixture) { f.next.Finalizers = []string{"test.example/hold"} }},
		{name: "selector changed", mutate: func(f *existingClaimFixture) { f.infra.Spec.Selector.MatchLabels[PlacementGeneration] = "other" }},
		{name: "provider changed", mutate: func(f *existingClaimFixture) { f.infra.Spec.ProviderID += "-different" }},
		{name: "adopted Node replaced", mutate: func(f *existingClaimFixture) { f.machine.Annotations[AdoptedNodeUID] = "different" }},
		{name: "controller replaced", mutate: func(f *existingClaimFixture) { f.control.SetUID(types.UID("other")) }},
		{name: "fence changed", mutate: func(f *existingClaimFixture) { f.slot.Data["sourceFenceSHA256"] = strings.Repeat("d", 64) }},
		{name: "bootstrap pause removed", mutate: func(f *existingClaimFixture) {
			f.bootstrap.SetAnnotations(map[string]string{AdoptedBootstrapMachine: f.machine.Name})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExistingClaimFixture(t)
			if tc.mutate != nil {
				tc.mutate(&f)
			}
			err := f.validator(t).VerifyExistingNodeAttachment(context.Background(), f.old, f.next, f.infra)
			if (err == nil) != (tc.mutate == nil) {
				t.Fatalf("unexpected claim decision: %v", err)
			}
		})
	}
}

func TestAttachedExistingNodeUsesTheOriginalDestroyAuthority(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*existingClaimFixture, *ByoHost)
	}{
		{name: "adopted host can detach only during exact destroy"},
		{name: "reset scope changed", mutate: func(f *existingClaimFixture, _ *ByoHost) { f.slot.Data["operation"] = "protected-pivot" }},
		{name: "slot replaced", mutate: func(f *existingClaimFixture, _ *ByoHost) { f.slot.UID = "replacement" }},
		{name: "different infrastructure UID", mutate: func(f *existingClaimFixture, _ *ByoHost) { f.infra.UID = "replacement" }},
		{name: "ByoMachine still active", mutate: func(f *existingClaimFixture, _ *ByoHost) { f.infra.DeletionTimestamp = nil }},
		{name: "fresh bootstrap data", mutate: func(_ *existingClaimFixture, requested *ByoHost) {
			requested.Spec.BootstrapSecret = &corev1.ObjectReference{Name: "fresh"}
		}},
		{name: "fresh installation data", mutate: func(_ *existingClaimFixture, requested *ByoHost) {
			requested.Spec.InstallationSecret = &corev1.ObjectReference{Name: "fresh"}
		}},
		{name: "placement removed", mutate: func(_ *existingClaimFixture, requested *ByoHost) { requested.Annotations = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExistingClaimFixture(t)
			f.slot.Data = map[string]string{"managementUID": "target", "phase": "active", "operation": "destroy", "epoch": "5",
				"runID": strings.Repeat("d", 32), "planSHA256": strings.Repeat("e", 64)}
			f.infra.DeletionTimestamp, f.infra.Finalizers = ptr.To(metav1.Now()), []string{"test.example/hold"}
			old, requested := f.next, f.next.DeepCopy()
			requested.Spec.ByoMachineRef = nil
			if tc.mutate != nil {
				tc.mutate(&f, requested)
			}
			req := &admission.Request{}
			req.Namespace, req.Name = old.Namespace, old.Name
			req.UserInfo = authenticationv1.UserInfo{Username: "native", Groups: []string{placementAdminGroup}}
			if result := f.validator(t).validatePlacementUpdate(context.Background(), req, old, requested); (result == nil) != (tc.mutate == nil) {
				t.Fatalf("unexpected attached-host admission decision: %v", result)
			}
		})
	}
}
