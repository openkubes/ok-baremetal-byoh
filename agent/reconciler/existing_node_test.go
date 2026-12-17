// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"errors"
	"testing"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestExistingNodeAgentVerifiesTheSealedHost(t *testing.T) {
	approved := &infrav1.ExistingNodePlacement{NodeUID: "original-node", ProviderID: "byoh://worker/id", NodeMachineID: "original-machine"}
	ready := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "original-node"},
		Spec: corev1.NodeSpec{ProviderID: approved.ProviderID}, Status: corev1.NodeStatus{
			NodeInfo:   corev1.NodeSystemInfo{MachineID: approved.NodeMachineID},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		}}
	for _, tt := range []struct {
		name   string
		mutate func(*corev1.Node)
	}{
		{name: "original Ready Node"},
		{name: "same name with a new Node UID", mutate: func(node *corev1.Node) { node.UID = "different" }},
		{name: "provider ID changed", mutate: func(node *corev1.Node) { node.Spec.ProviderID += "-different" }},
		{name: "machine ID changed", mutate: func(node *corev1.Node) { node.Status.NodeInfo.MachineID += "-different" }},
		{name: "Node is deleting", mutate: func(node *corev1.Node) { node.DeletionTimestamp = ptr.To(metav1.Now()) }},
		{name: "Node is not Ready", mutate: func(node *corev1.Node) { node.Status.Conditions[0].Status = corev1.ConditionFalse }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			node := ready.DeepCopy()
			if tt.mutate != nil {
				tt.mutate(node)
			}
			err := verifyApprovedLocalNode(approved, "original-machine\n", func() (*corev1.Node, error) { return node, nil })
			if (err == nil) != (tt.mutate == nil) {
				t.Fatalf("unexpected local Node decision: %v", err)
			}
		})
	}
	if err := verifyApprovedLocalNode(approved, "different-machine", func() (*corev1.Node, error) {
		t.Fatal("a local machine ID mismatch must stop before calling the workload API")
		return nil, nil
	}); err == nil {
		t.Fatal("accepted a reinstalled or substituted host")
	}
	apiError := errors.New("local kubelet authentication failed")
	if err := verifyApprovedLocalNode(approved, approved.NodeMachineID, func() (*corev1.Node, error) {
		return nil, apiError
	}); !errors.Is(err, apiError) {
		t.Fatalf("the local kubelet read failure was not preserved: %v", err)
	}
}
