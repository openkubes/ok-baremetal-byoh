// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"encoding/json"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestHistoricalBootstrapProjectionSealsPausedConfig(t *testing.T) {
	config := pivotBootstrapObject()
	config.SetName("original-config")
	config.SetNamespace("workload")
	config.SetAnnotations(map[string]string{clusterv1.PausedAnnotation: "", PivotBootstrapMachineAnnotation: "original"})
	config.Object["spec"] = map[string]any{"format": "cloud-config"}
	digest, err := PivotBootstrapProjectionDigest(config)
	if err != nil {
		t.Fatal(err)
	}
	config.SetOwnerReferences([]metav1.OwnerReference{{Kind: "Machine", Name: "original", UID: "target-machine"}})
	restored, err := PivotBootstrapProjectionDigest(config)
	if err != nil || restored != digest {
		t.Fatal("remapping the owner changed the approved historical projection")
	}
	config.SetAnnotations(map[string]string{PivotBootstrapMachineAnnotation: "original"})
	unpaused, err := PivotBootstrapProjectionDigest(config)
	if err != nil || unpaused == digest {
		t.Fatal("the projection failed to bind the paused annotation")
	}
}

func TestHistoricalBootstrapStatusCannotPublishBootstrapData(t *testing.T) {
	historical := pivotBootstrapObject()
	historical.SetAnnotations(map[string]string{clusterv1.PausedAnnotation: "", PivotBootstrapMachineAnnotation: "original"})
	paused := historical.DeepCopy()
	paused.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": clusterv1.PausedCondition, "status": "True", "reason": clusterv1.PausedReason},
	}}
	if !pausedBootstrapStatus(historical.DeepCopy(), paused.DeepCopy()) {
		t.Fatal("the native paused condition was denied")
	}
	cases := map[string]func(*unstructured.Unstructured){
		"fresh data": func(config *unstructured.Unstructured) {
			config.Object["status"].(map[string]any)["dataSecretName"] = "new-bootstrap-data"
		},
		"fresh data readiness": func(config *unstructured.Unstructured) {
			config.Object["status"].(map[string]any)["initialization"] = map[string]any{"dataSecretCreated": true}
		},
		"unpause": func(config *unstructured.Unstructured) {
			config.SetAnnotations(map[string]string{PivotBootstrapMachineAnnotation: "original"})
		},
		"spec change via status": func(config *unstructured.Unstructured) {
			config.Object["spec"] = map[string]any{"format": "ignition"}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			next := paused.DeepCopy()
			change(next)
			if pausedBootstrapStatus(historical.DeepCopy(), next) {
				t.Fatal("accepted a change beyond the native paused condition")
			}
		})
	}
}

func TestActiveProtectedTransferRejectsUnmarkedBootstrapCreate(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	slot := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation", UID: "original-slot"},
		Data:       map[string]string{"phase": "active", "operation": "protected-pivot"},
	}
	target := fake.NewClientBuilder().WithScheme(scheme).WithObjects(slot).Build()
	guard := &ByoMachineAdmissionHandler{pivot: &pivotMachineAdmission{target: target}}
	object := pivotBootstrapObject()
	object.SetName("fresh-config")
	payload, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	req := &admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Resource:  metav1.GroupVersionResource{Group: pivotBootstrapGroup, Version: "v1beta2", Resource: "kubeadmconfigs"},
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: payload},
	}}
	if decision, handled := guard.pivotBootstrap(ctx, req, NamespaceRegistration{}); !handled || decision.Allowed {
		t.Fatal("fresh bootstrap bypassed the active protected transfer")
	}
	stored := &corev1.ConfigMap{}
	if err := target.Get(ctx, client.ObjectKeyFromObject(slot), stored); err != nil {
		t.Fatal(err)
	}
	stored.Data = map[string]string{"phase": "idle"}
	if err := target.Update(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if _, handled := guard.pivotBootstrap(ctx, req, NamespaceRegistration{}); handled {
		t.Fatal("idle availability must continue through the existing prerequisite policy")
	}
}
