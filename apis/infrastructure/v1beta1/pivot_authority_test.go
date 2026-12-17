// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func pivotTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func TestVerifyLiveExistingNodeRequiresEveryIdentityAndLeaseField(t *testing.T) {
	const name, providerID, machineID = "worker", "byoh://worker/id", "original-machine"
	now := time.Now()
	scheme := pivotTestScheme(t)
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Namespace, *corev1.Node, *coordinationv1.Lease)
	}{
		{name: "original live identity"},
		{name: "workload replaced", mutate: func(ns *corev1.Namespace, _ *corev1.Node, _ *coordinationv1.Lease) { ns.UID = "different" }},
		{name: "workload deleting", mutate: func(ns *corev1.Namespace, _ *corev1.Node, _ *coordinationv1.Lease) {
			ns.DeletionTimestamp, ns.Finalizers = ptr.To(metav1.NewTime(now)), []string{"test.example/hold"}
		}},
		{name: "same-name Node replaced", mutate: func(_ *corev1.Namespace, node *corev1.Node, _ *coordinationv1.Lease) { node.UID = "different" }},
		{name: "Node deleting", mutate: func(_ *corev1.Namespace, node *corev1.Node, _ *coordinationv1.Lease) {
			node.DeletionTimestamp, node.Finalizers = ptr.To(metav1.NewTime(now)), []string{"test.example/hold"}
		}},
		{name: "provider changed", mutate: func(_ *corev1.Namespace, node *corev1.Node, _ *coordinationv1.Lease) {
			node.Spec.ProviderID += "-different"
		}},
		{name: "machine changed", mutate: func(_ *corev1.Namespace, node *corev1.Node, _ *coordinationv1.Lease) {
			node.Status.NodeInfo.MachineID += "-different"
		}},
		{name: "Node not Ready", mutate: func(_ *corev1.Namespace, node *corev1.Node, _ *coordinationv1.Lease) {
			node.Status.Conditions[0].Status = corev1.ConditionFalse
		}},
		{name: "Lease deleting", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.DeletionTimestamp, lease.Finalizers = ptr.To(metav1.NewTime(now)), []string{"test.example/hold"}
		}},
		{name: "unknown Lease holder", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.Spec.HolderIdentity = nil
		}},
		{name: "wrong Lease holder", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.Spec.HolderIdentity = ptr.To("other")
		}},
		{name: "no renewal", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) { lease.Spec.RenewTime = nil }},
		{name: "no duration", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.Spec.LeaseDurationSeconds = nil
		}},
		{name: "invalid duration", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.Spec.LeaseDurationSeconds = ptr.To(int32(0))
		}},
		{name: "old Node's Lease", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.OwnerReferences[0].UID = "old-node"
		}},
		{name: "wrong Lease owner API", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.OwnerReferences[0].APIVersion = "apps/v1"
		}},
		{name: "wrong Lease owner kind", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.OwnerReferences[0].Kind = "Pod"
		}},
		{name: "wrong Lease owner name", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.OwnerReferences[0].Name = "other"
		}},
		{name: "expired Lease", mutate: func(_ *corev1.Namespace, _ *corev1.Node, lease *coordinationv1.Lease) {
			lease.Spec.RenewTime = ptr.To(metav1.NewMicroTime(now.Add(-2 * time.Minute)))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "workload"}}
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "node"}, Spec: corev1.NodeSpec{ProviderID: providerID},
				Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{MachineID: machineID},
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
			lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-node-lease",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: name, UID: "node"}}},
				Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr.To(name), RenewTime: ptr.To(metav1.NewMicroTime(now)),
					LeaseDurationSeconds: ptr.To(int32(60))}}
			if tc.mutate != nil {
				tc.mutate(ns, node, lease)
			}
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, node, lease).Build()
			err := VerifyLiveExistingNode(context.Background(), reader, "workload", name, "node", providerID, machineID)
			if (err == nil) != (tc.mutate == nil) {
				t.Fatalf("unexpected live Node decision: %v", err)
			}
		})
	}
}

func TestVerifyPivotTargetSlotRequiresEveryBoundField(t *testing.T) {
	authority := PivotAuthority{SourceManagementUID: "source", TargetManagementUID: "target", WorkloadUID: "workload", SlotUID: "original-slot",
		RunID: strings.Repeat("a", 32), Epoch: "4", PlanSHA256: strings.Repeat("b", 64), SourceFenceSHA256: strings.Repeat("c", 64)}
	const stage = "reattach"
	scheme := pivotTestScheme(t)
	newObjects := func() (*corev1.Namespace, *corev1.ConfigMap) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "target"}}
		slot := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "lifecycle-operation", Namespace: "okx-lifecycle-system", UID: "original-slot"},
			Data: map[string]string{"managementUID": "target", "phase": "active", "operation": "protected-pivot",
				"runID": authority.RunID, "epoch": authority.Epoch, "planSHA256": authority.PlanSHA256, "stage": stage,
				"sourceManagementUID": authority.SourceManagementUID, "sourceFenceSHA256": authority.SourceFenceSHA256}}
		return ns, slot
	}
	verify := func(ns *corev1.Namespace, slot *corev1.ConfigMap) error {
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(ns, slot).Build()
		return VerifyPivotTargetSlot(context.Background(), reader, authority, stage)
	}
	ns, slot := newObjects()
	if err := verify(ns, slot); err != nil {
		t.Fatalf("original slot denied: %v", err)
	}
	for field := range slot.Data {
		t.Run(field, func(t *testing.T) {
			ns, slot := newObjects()
			slot.Data[field] = "different"
			if err := verify(ns, slot); err == nil {
				t.Fatal("accepted changed target slot data")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*corev1.Namespace, *corev1.ConfigMap)
	}{
		{"same-name slot replaced", func(_ *corev1.Namespace, slot *corev1.ConfigMap) { slot.UID = "different-slot" }},
		{"management API replaced", func(ns *corev1.Namespace, _ *corev1.ConfigMap) { ns.UID = "different-target" }},
		{"management scope deleting", func(ns *corev1.Namespace, _ *corev1.ConfigMap) {
			ns.DeletionTimestamp, ns.Finalizers = ptr.To(metav1.Now()), []string{"test.example/hold"}
		}},
		{"slot deleting", func(_ *corev1.Namespace, slot *corev1.ConfigMap) {
			slot.DeletionTimestamp, slot.Finalizers = ptr.To(metav1.Now()), []string{"test.example/hold"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns, slot := newObjects()
			tc.mutate(ns, slot)
			if err := verify(ns, slot); err == nil {
				t.Fatal("accepted a changed authority identity")
			}
		})
	}
}
