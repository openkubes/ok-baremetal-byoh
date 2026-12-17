// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package v1beta1

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAdoptedHostResetRequiresOriginalDestroySlot(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: "target-api"}}
	slot := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "okx-lifecycle-system", Name: "lifecycle-operation", UID: "original-slot"},
		Data: map[string]string{"managementUID": "target-api", "phase": "active", "operation": "destroy",
			"epoch": "3", "runID": strings.Repeat("a", 32), "planSHA256": strings.Repeat("b", 64)},
	}
	authority := PivotAuthority{SourceManagementUID: "source-api", TargetManagementUID: "target-api", WorkloadUID: "workload-api",
		SlotUID: "original-slot", RunID: strings.Repeat("d", 32), Epoch: "2", PlanSHA256: strings.Repeat("e", 64), SourceFenceSHA256: strings.Repeat("f", 64)}
	for _, test := range []struct {
		name   string
		change func(*corev1.ConfigMap)
	}{
		{name: "active pivot", change: func(cm *corev1.ConfigMap) { cm.Data["operation"] = "protected-pivot" }},
		{name: "idle slot", change: func(cm *corev1.ConfigMap) { cm.Data["phase"] = "idle" }},
		{name: "recreated slot", change: func(cm *corev1.ConfigMap) { cm.UID = "replacement-slot" }},
		{name: "wrong management identity", change: func(cm *corev1.ConfigMap) { cm.Data["managementUID"] = "source-api" }},
		{name: "malformed destroy", change: func(cm *corev1.ConfigMap) { delete(cm.Data, "planSHA256") }},
		{name: "explicit destroy on original slot"},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := slot.DeepCopy()
			if test.change != nil {
				test.change(current)
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, current).Build()
			if err := verifyAdoptedHostDestroy(context.Background(), api, authority); (err != nil) != (test.change != nil) {
				t.Fatalf("unexpected adopted-host destroy authorization: %v", err)
			}
		})
	}
}

func TestPivotSlotBindsTargetIdentityAndEpoch(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	authority := PivotAuthority{SourceManagementUID: "source-api", TargetManagementUID: "target-api", WorkloadUID: "workload-api",
		SlotUID: "target-slot", RunID: strings.Repeat("a", 32), Epoch: "2", PlanSHA256: strings.Repeat("b", 64), SourceFenceSHA256: strings.Repeat("c", 64)}
	for _, test := range []struct {
		name        string
		liveTarget  string
		liveEpoch   string
		grantTarget string
		grantEpoch  string
		wantAllowed bool
	}{
		{name: "exact active operation", liveTarget: "target-api", liveEpoch: "2", grantTarget: "target-api", grantEpoch: "2", wantAllowed: true},
		{name: "prior epoch", liveTarget: "target-api", liveEpoch: "1", grantTarget: "target-api", grantEpoch: "2"},
		{name: "future epoch", liveTarget: "target-api", liveEpoch: "3", grantTarget: "target-api", grantEpoch: "2"},
		{name: "missing epoch", liveTarget: "target-api", liveEpoch: "", grantTarget: "target-api", grantEpoch: ""},
		{name: "noncanonical epoch", liveTarget: "target-api", liveEpoch: "02", grantTarget: "target-api", grantEpoch: "02"},
		{name: "substituted target and slot management identity", liveTarget: "other-api", liveEpoch: "2", grantTarget: "target-api", grantEpoch: "2"},
		{name: "source cannot be the target", liveTarget: "source-api", liveEpoch: "2", grantTarget: "source-api", grantEpoch: "2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			grant := authority
			grant.TargetManagementUID = test.grantTarget
			grant.Epoch = test.grantEpoch
			system := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(test.liveTarget)}}
			slot := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: "okx-lifecycle-system", Name: "lifecycle-operation", UID: types.UID(grant.SlotUID)},
				Data: map[string]string{"managementUID": test.liveTarget, "phase": "active", "operation": "protected-pivot", "stage": "admit",
					"epoch": test.liveEpoch, "runID": grant.RunID, "planSHA256": grant.PlanSHA256,
					"sourceManagementUID": grant.SourceManagementUID, "sourceFenceSHA256": grant.SourceFenceSHA256},
			}
			api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(system, slot).Build()
			if err := VerifyPivotTargetSlot(context.Background(), api, grant, "admit"); (err == nil) != test.wantAllowed {
				t.Fatalf("unexpected target slot authority: %v", err)
			}
		})
	}
}
