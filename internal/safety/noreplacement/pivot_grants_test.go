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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func testPivotAuthority() infrav1.PivotAuthority {
	return infrav1.PivotAuthority{
		SourceManagementUID: "source", TargetManagementUID: "target", WorkloadUID: "workload", SlotUID: "slot",
		RunID: strings.Repeat("a", 32), Epoch: "4", PlanSHA256: strings.Repeat("b", 64), SourceFenceSHA256: strings.Repeat("c", 64),
	}
}

func TestDisabledPivotGuardDoesNotAdmitExistingNodeAttachment(t *testing.T) {
	const namespace = "example"
	handler := &ByoMachineAdmissionHandler{
		registrations: map[string]NamespaceRegistration{namespace: {Protected: true, ClusterName: "original", ClusterUID: "cluster"}},
		lookup:        func(context.Context, string, string) (string, error) { return "cluster", nil },
	}
	for _, tt := range []struct {
		name         string
		oldPlacement bool
		newPlacement bool
		allow        bool
	}{
		{name: "ordinary attachment", allow: true},
		{name: "previously planned adoption", oldPlacement: true, newPlacement: true},
		{name: "placement introduced with the attachment", newPlacement: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			old := &infrav1.ByoHost{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: namespace}}
			next := old.DeepCopy()
			next.Spec.ByoMachineRef = &infrav1.ByoMachineReference{Name: "worker-machine", UID: "machine"}
			if tt.oldPlacement {
				old.Annotations = map[string]string{infrav1.PlacementAuthorization: `{"adoption":{}}`}
			}
			if tt.newPlacement {
				next.Annotations = map[string]string{infrav1.PlacementAuthorization: `{"adoption":{}}`}
			}
			before, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(next)
			if err != nil {
				t.Fatal(err)
			}
			request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{Operation: admissionv1.Update,
				Name: old.Name, Namespace: namespace, Resource: metav1.GroupVersionResource{
					Group: infrav1.GroupVersion.Group, Version: infrav1.GroupVersion.Version, Resource: "byohosts"},
				OldObject: runtime.RawExtension{Raw: before}, Object: runtime.RawExtension{Raw: after}}}
			if response := handler.Handle(context.Background(), request); response.Allowed != tt.allow {
				t.Fatalf("unexpected disabled Pivot decision: %v", response.Result)
			}
		})
	}
}

func TestPivotGrantConfigMapsRequireBoundedIndependentApproval(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	valid := PivotGrantValidity{NotBefore: now.Add(-time.Minute), NotAfter: now.Add(29 * time.Minute)}
	authority := testPivotAuthority()
	const namespace = "example"
	for _, kind := range []struct {
		key      string
		name     string
		grant    func(PivotGrantValidity) any
		evaluate func(Operation, GrantActor, bool, string, string, *corev1.ConfigMap, time.Time) Decision
	}{
		{PivotGrantKey, PivotGrantName(authority.RunID, "worker"), func(window PivotGrantValidity) any {
			return PivotMachineGrant{
				PivotAuthority: authority, PivotGrantValidity: window, Namespace: namespace, NamespaceUID: "namespace", ClusterUID: "cluster",
				MachineName: "worker", MachineSHA256: strings.Repeat("d", 64), InfrastructureSHA256: strings.Repeat("e", 64),
				BootstrapName: "worker-config", BootstrapSHA256: strings.Repeat("f", 64), NodeName: "worker", NodeUID: "node",
				NodeMachineID: "machine-id", Role: "worker",
			}
		}, evaluatePivotGrant},
		{PivotParentGrantKey, PivotParentGrantName(authority.RunID), func(window PivotGrantValidity) any {
			return PivotParentGrant{PivotAuthority: authority, PivotGrantValidity: window, Namespace: namespace,
				NamespaceUID: "namespace", ClusterUID: "cluster", Parents: map[string]string{"MachineDeployment/workers": strings.Repeat("d", 64)}}
		}, evaluatePivotParentGrant},
	} {
		t.Run(kind.key, func(t *testing.T) {
			immutable := true
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: kind.name, Namespace: namespace,
				Labels: map[string]string{GrantLabel: labelValueTrue}}, Immutable: &immutable}
			setWindow := func(window PivotGrantValidity) {
				t.Helper()
				raw, err := json.Marshal(kind.grant(window))
				if err != nil {
					t.Fatal(err)
				}
				cm.Data = map[string]string{kind.key: string(raw)}
			}
			setWindow(valid)
			if d := kind.evaluate(Create, ActorApprover, true, namespace, kind.name, cm, now); !d.Allowed {
				t.Fatalf("valid independent approval refused: %s", d.Reason)
			}
			for _, tc := range []struct {
				name   string
				window PivotGrantValidity
			}{
				{"missing window", PivotGrantValidity{}},
				{"missing bound", PivotGrantValidity{NotBefore: valid.NotBefore}},
				{"expired at boundary", PivotGrantValidity{NotBefore: valid.NotBefore, NotAfter: now}},
				{"not yet valid", PivotGrantValidity{NotBefore: now.Add(time.Second), NotAfter: valid.NotAfter}},
				{"longer than maximum", PivotGrantValidity{NotBefore: valid.NotBefore, NotAfter: valid.NotAfter.Add(time.Nanosecond)}},
				{"inverted bounds", PivotGrantValidity{NotBefore: now.Add(time.Second), NotAfter: now}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					setWindow(tc.window)
					if d := kind.evaluate(Create, ActorApprover, true, namespace, kind.name, cm, now); d.Allowed {
						t.Fatal("accepted approval outside the valid window")
					}
				})
			}
			setWindow(valid)
			for _, tc := range []struct {
				name    string
				op      Operation
				actor   GrantActor
				enabled bool
			}{
				{"self-approval", Create, ActorOther, true},
				{"initiator approval", Create, ActorInitiator, true},
				{"replace existing approval", Update, ActorApprover, true},
				{"remove existing approval", Delete, ActorApprover, true},
				{"disabled", Create, ActorApprover, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					if d := kind.evaluate(tc.op, tc.actor, tc.enabled, namespace, kind.name, cm, now); d.Allowed {
						t.Fatal("accepted unauthorized approval operation")
					}
				})
			}
			cm.Immutable = nil
			if d := kind.evaluate(Create, ActorApprover, true, namespace, kind.name, cm, now); d.Allowed {
				t.Fatal("accepted a mutable approval")
			}
		})
	}
}
