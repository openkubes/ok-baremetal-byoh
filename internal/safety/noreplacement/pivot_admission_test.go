// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	admissionv1 "k8s.io/api/admission/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func pivotAdmissionBytes(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func pivotAdmissionSlot(a infrav1.PivotAuthority, stage string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "lifecycle-operation", Namespace: scaleOutSystemNamespace, UID: "slot"},
		Data: map[string]string{"managementUID": a.TargetManagementUID, "phase": "active", "operation": "protected-pivot",
			"stage": stage, "runID": a.RunID, "epoch": a.Epoch, "planSHA256": a.PlanSHA256, "sourceManagementUID": a.SourceManagementUID,
			"sourceFenceSHA256": a.SourceFenceSHA256}}
}

func pivotAdmissionGrant(t *testing.T, namespace, name, key string, grant any) *corev1.ConfigMap {
	t.Helper()
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: "grant", Labels: map[string]string{GrantLabel: labelValueTrue}},
		Immutable: ptr.To(true), Data: map[string]string{key: string(pivotAdmissionBytes(t, grant))}}
}

func TestPivotParentAdmissionUsesTheOriginalApproval(t *testing.T) {
	const namespace = "example"
	const parentName = "workers"
	const clusterName = "original"
	parent := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"replicas": int64(1)}}}
	parent.SetAPIVersion(capi.GroupVersion.String())
	parent.SetKind("MachineDeployment")
	parent.SetNamespace(namespace)
	parent.SetName(parentName)
	parent.SetLabels(map[string]string{capi.ClusterNameLabel: clusterName})
	parent.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: capi.GroupVersion.String(), Kind: "Cluster", Name: clusterName, UID: "cluster"}})
	digest, err := PivotParentProjectionDigest(parent)
	if err != nil {
		t.Fatal(err)
	}
	authority := testPivotAuthority()
	now := time.Now()
	grant := PivotParentGrant{PivotAuthority: authority, PivotGrantValidity: PivotGrantValidity{now.Add(-time.Minute), now.Add(time.Minute)},
		Namespace: namespace, NamespaceUID: "namespace", ClusterUID: "cluster", Parents: map[string]string{"MachineDeployment/workers": digest}}
	reg := NamespaceRegistration{Protected: true, ClusterName: clusterName, ClusterUID: "cluster"}
	kind := &intentKind{group: capi.GroupVersion.Group, target: TargetMachineDeployment}
	for _, tc := range []struct {
		name   string
		mutate func(*unstructured.Unstructured, *corev1.Namespace, *corev1.ConfigMap, *PivotParentGrant)
	}{
		{name: "original staged parent"},
		{name: "different replicas", mutate: func(parent *unstructured.Unstructured, _ *corev1.Namespace, _ *corev1.ConfigMap, _ *PivotParentGrant) {
			parent.Object["spec"] = map[string]any{"replicas": int64(2)}
		}},
		{name: "different owner UID", mutate: func(parent *unstructured.Unstructured, _ *corev1.Namespace, _ *corev1.ConfigMap, _ *PivotParentGrant) {
			refs := parent.GetOwnerReferences()
			refs[0].UID = "different-cluster"
			parent.SetOwnerReferences(refs)
		}},
		{name: "replaced namespace", mutate: func(_ *unstructured.Unstructured, ns *corev1.Namespace, _ *corev1.ConfigMap, _ *PivotParentGrant) {
			ns.UID = "different-namespace"
		}},
		{name: "staging completed", mutate: func(_ *unstructured.Unstructured, _ *corev1.Namespace, slot *corev1.ConfigMap, _ *PivotParentGrant) {
			slot.Data["stage"] = "admit"
		}},
		{name: "different authorized Cluster", mutate: func(_ *unstructured.Unstructured, _ *corev1.Namespace, _ *corev1.ConfigMap, approval *PivotParentGrant) {
			approval.ClusterUID = "new-cluster"
		}},
		{name: "stored approval expired", mutate: func(_ *unstructured.Unstructured, _ *corev1.Namespace, _ *corev1.ConfigMap, approval *PivotParentGrant) {
			approval.NotAfter = now.Add(-time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := parent.DeepCopy()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace, UID: "namespace", Labels: map[string]string{ProtectedNamespaceLabel: "true"}}}
			system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "target"}}
			slot := pivotAdmissionSlot(authority, "stage-parents")
			approved := grant
			if tc.mutate != nil {
				tc.mutate(request, ns, slot, &approved)
			}
			cm := pivotAdmissionGrant(t, namespace, PivotParentGrantName(authority.RunID), PivotParentGrantKey, approved)
			reader := fake.NewClientBuilder().WithObjects(ns, system, slot, cm).Build()
			handler := &pivotMachineAdmission{target: reader}
			admissionRequest := &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Namespace: namespace, Name: parentName,
				Object: runtime.RawExtension{Raw: pivotAdmissionBytes(t, request)}}}
			if decision := handler.parentCreate(context.Background(), admissionRequest, kind, reg); decision.Allowed != (tc.mutate == nil) {
				t.Fatalf("unexpected parent admission decision: %s", decision.Reason)
			}
		})
	}
}

func TestPivotMachineAdmissionBindsTheLiveExistingNode(t *testing.T) {
	const namespace, clusterName, provider = "example", "original", "byoh://worker/id"
	const cpVersion = "controlplane.cluster.x-k8s.io/v1beta2"
	authority := testPivotAuthority()
	now := time.Now()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, coordinationv1.AddToScheme, capi.AddToScheme, infrav1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	machine := &capi.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: namespace,
		Labels: map[string]string{capi.ClusterNameLabel: clusterName}, Annotations: map[string]string{infrav1.AdoptedNodeUID: "node"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: cpVersion, Kind: "KubeadmControlPlane", Name: "control", UID: "control", Controller: ptr.To(true)}}},
		Spec: capi.MachineSpec{ClusterName: clusterName, ProviderID: provider,
			InfrastructureRef: capi.ContractVersionedObjectReference{APIGroup: infrav1.GroupVersion.Group, Kind: "ByoMachine", Name: "infra"},
			Bootstrap: capi.Bootstrap{DataSecretName: ptr.To("historical-data"), ConfigRef: capi.ContractVersionedObjectReference{
				APIGroup: pivotBootstrapGroup, Kind: pivotBootstrapKind, Name: "worker-config"}}}}
	digest, err := PivotMachineProjectionDigest(machine)
	if err != nil {
		t.Fatal(err)
	}
	machineOwner := metav1.OwnerReference{APIVersion: capi.GroupVersion.String(), Kind: "Machine", Name: machine.Name, UID: "target-machine",
		Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(true)}
	bootstrap := pivotBootstrapObject()
	bootstrap.SetName("worker-config")
	bootstrap.SetNamespace(namespace)
	bootstrap.SetLabels(map[string]string{capi.ClusterNameLabel: clusterName})
	bootstrap.SetAnnotations(map[string]string{capi.PausedAnnotation: "", PivotBootstrapMachineAnnotation: machine.Name})
	bootstrap.SetOwnerReferences([]metav1.OwnerReference{machineOwner})
	bootstrap.Object["spec"] = map[string]any{"format": "cloud-config"}
	bootstrapDigest, err := PivotBootstrapProjectionDigest(bootstrap)
	if err != nil {
		t.Fatal(err)
	}
	infra := &infrav1.ByoMachine{ObjectMeta: metav1.ObjectMeta{Name: "infra", Namespace: namespace,
		OwnerReferences: []metav1.OwnerReference{machineOwner}, Labels: map[string]string{capi.ClusterNameLabel: clusterName}},
		Spec: infrav1.ByoMachineSpec{ProviderID: provider}}
	infraDigest, err := PivotInfrastructureProjectionDigest(infra)
	if err != nil {
		t.Fatal(err)
	}
	grant := PivotMachineGrant{PivotAuthority: authority, PivotGrantValidity: PivotGrantValidity{now.Add(-time.Minute), now.Add(time.Minute)},
		Namespace: namespace, NamespaceUID: "namespace", ClusterUID: "cluster", MachineName: machine.Name, MachineSHA256: digest,
		InfrastructureSHA256: infraDigest, BootstrapName: "worker-config", BootstrapSHA256: bootstrapDigest,
		NodeName: "worker", NodeUID: "node", NodeMachineID: "machine-id", Role: "control-plane"}
	for _, tc := range []struct {
		name   string
		mutate func(*capi.Machine, *corev1.Node, *corev1.ConfigMap, *PivotMachineGrant)
	}{
		{name: "approved Machine with live original Node"},
		{name: "fresh bootstrap instead of historical data", mutate: func(m *capi.Machine, _ *corev1.Node, _ *corev1.ConfigMap, _ *PivotMachineGrant) {
			m.Spec.Bootstrap.DataSecretName = nil
		}},
		{name: "requested Machine changed", mutate: func(m *capi.Machine, _ *corev1.Node, _ *corev1.ConfigMap, _ *PivotMachineGrant) {
			m.Labels["unrelated"] = "changed"
		}},
		{name: "sealed Node UID changed", mutate: func(_ *capi.Machine, _ *corev1.Node, _ *corev1.ConfigMap, approval *PivotMachineGrant) {
			approval.NodeUID = "replacement-node"
		}},
		{name: "live Node UID changed", mutate: func(_ *capi.Machine, node *corev1.Node, _ *corev1.ConfigMap, _ *PivotMachineGrant) {
			node.UID = "replacement-node"
		}},
		{name: "workload fence changed", mutate: func(_ *capi.Machine, _ *corev1.Node, slot *corev1.ConfigMap, _ *PivotMachineGrant) {
			slot.Data["sourceFenceSHA256"] = strings.Repeat("f", 64)
		}},
		{name: "bootstrap name changed in approval", mutate: func(_ *capi.Machine, _ *corev1.Node, _ *corev1.ConfigMap, approval *PivotMachineGrant) {
			approval.BootstrapName = "other"
		}},
		{name: "immutable grant expired", mutate: func(_ *capi.Machine, _ *corev1.Node, _ *corev1.ConfigMap, approval *PivotMachineGrant) {
			approval.NotAfter = now.Add(-time.Second)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := machine.DeepCopy()
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace, UID: "namespace", Labels: map[string]string{ProtectedNamespaceLabel: "true"}}}
			system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "target"}}
			workload := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "workload"}}
			cluster := &capi.Cluster{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: namespace, UID: "cluster"},
				Spec: capi.ClusterSpec{Topology: capi.Topology{Version: "v1.36.6"}, ControlPlaneRef: capi.ContractVersionedObjectReference{
					APIGroup: controlPlaneAPIGroup, Kind: "KubeadmControlPlane", Name: "control"}}}
			control := &unstructured.Unstructured{}
			control.SetAPIVersion(cpVersion)
			control.SetKind("KubeadmControlPlane")
			control.SetName("control")
			control.SetNamespace(namespace)
			control.SetUID("control")
			control.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: capi.GroupVersion.String(), Kind: "Cluster", Name: clusterName, UID: "cluster"}})
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "node"}, Spec: corev1.NodeSpec{ProviderID: provider},
				Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{MachineID: "machine-id"},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
			lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-node-lease", Name: "worker",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: "worker", UID: "node"}}},
				Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To("worker"), RenewTime: ptr.To(metav1.NewMicroTime(now)), LeaseDurationSeconds: ptr.To(int32(60))}}
			slot := pivotAdmissionSlot(authority, "admit")
			approved := grant
			if tc.mutate != nil {
				tc.mutate(request, node, slot, &approved)
			}
			cm := pivotAdmissionGrant(t, namespace, PivotGrantName(authority.RunID, machine.Name), PivotGrantKey, approved)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, system, slot, cm, cluster, control).Build()
			live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(workload, node, lease).Build()
			handler := &pivotMachineAdmission{target: reader, workload: func(_ context.Context, key client.ObjectKey) (client.Reader, error) {
				if key != client.ObjectKeyFromObject(cluster) {
					t.Fatalf("wrong verified workload scope: %v", key)
				}
				return live, nil
			}}
			admissionRequest := &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Namespace: namespace, Name: machine.Name,
				Object: runtime.RawExtension{Raw: pivotAdmissionBytes(t, request)}}}
			reg := NamespaceRegistration{Protected: true, ClusterName: clusterName, ClusterUID: "cluster"}
			if decision := handler.machineCreate(context.Background(), admissionRequest, reg); decision.Allowed != (tc.mutate == nil) {
				t.Fatalf("unexpected protected Machine admission decision: %s", decision.Reason)
			}
			if tc.mutate == nil {
				assertPivotMachineDependents(t, handler, reader, request, bootstrap, infra, machineOwner, reg)
			}
		})
	}
}

func assertPivotMachineDependents(t *testing.T, handler *pivotMachineAdmission, target client.Client, machine *capi.Machine,
	bootstrap *unstructured.Unstructured, infra *infrav1.ByoMachine, owner metav1.OwnerReference, reg NamespaceRegistration,
) {
	t.Helper()
	ctx := context.Background()
	machine.SetUID(owner.UID)
	if err := target.Create(ctx, machine); err != nil {
		t.Fatal(err)
	}
	bootstrapReq := &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Namespace: bootstrap.GetNamespace(), Name: bootstrap.GetName()}}
	if d := handler.bootstrapCreate(ctx, bootstrapReq, bootstrap, reg); !d.Allowed {
		t.Fatalf("approved historical bootstrap denied: %s", d.Reason)
	}
	changed := bootstrap.DeepCopy()
	annotations := changed.GetAnnotations()
	delete(annotations, capi.PausedAnnotation)
	changed.SetAnnotations(annotations)
	if d := handler.bootstrapCreate(ctx, bootstrapReq, changed, reg); d.Allowed {
		t.Fatal("an adopted bootstrap configuration was admitted without its pause")
	}
	bootstrap.SetUID("target-bootstrap")
	if err := target.Create(ctx, bootstrap); err != nil {
		t.Fatal(err)
	}
	infraReq := &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Namespace: infra.Namespace, Name: infra.Name,
		Object: runtime.RawExtension{Raw: pivotAdmissionBytes(t, infra)}}}
	if d := handler.infrastructureCreate(ctx, infraReq, reg); !d.Allowed {
		t.Fatalf("approved infrastructure denied: %s", d.Reason)
	}
	changedInfra := infra.DeepCopy()
	changedInfra.OwnerReferences[0].UID = "different-machine"
	infraReq.Object.Raw = pivotAdmissionBytes(t, changedInfra)
	if d := handler.infrastructureCreate(ctx, infraReq, reg); d.Allowed {
		t.Fatal("infrastructure admitted under a different Machine UID")
	}
}
