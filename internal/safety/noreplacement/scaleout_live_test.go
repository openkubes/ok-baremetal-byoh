// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package noreplacement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authnv1 "k8s.io/api/authentication/v1"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestScaleOutLiveScope(t *testing.T) {
	g, expected, now, grant := scaleOutFixture(t)
	const clusterName = "cluster-a"
	ns := grant.Namespace
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, clusterv1.AddToScheme, infrav1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	yes := true
	owner := func(kind, name string, uid types.UID) []metav1.OwnerReference {
		return []metav1.OwnerReference{{APIVersion: clusterv1.GroupVersion.String(), Kind: kind, Name: name, UID: uid, Controller: &yes}}
	}
	reg := NamespaceRegistration{ClusterUID: string(g.ClusterUID), ClusterName: clusterName, Protected: true}
	makeObjects := func() (map[string]client.Object, error) {
		placement := infrav1.Placement{HostUID: string(g.HostUID), NamespaceUID: string(g.NamespaceUID),
			ClusterUID: string(g.ClusterUID), Role: "worker", Generation: g.Generation}
		raw, err := json.Marshal(placement)
		if err != nil {
			return nil, err
		}
		assetName := sha256.Sum256([]byte("asset-id"))
		return map[string]client.Object{
			"grant":      grant.DeepCopy(),
			"management": &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: g.ManagementUID}},
			"namespace": &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, UID: g.NamespaceUID,
				Labels: map[string]string{ProtectedNamespaceLabel: "true", infrav1.PlacementMode: "true"}}},
			"slot": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: scaleOutSystemNamespace, Name: "lifecycle-operation", UID: g.SlotUID},
				Data: map[string]string{"phase": "active", "operation": "protected-scale", "runID": g.OperationID,
					"managementUID": string(g.ManagementUID), "planSHA256": g.PlanSHA256}},
			"authority": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: scaleOutSystemNamespace, Name: "reservation-authority", UID: "authority"},
				Immutable: &yes, Data: map[string]string{"managementUID": string(g.ManagementUID), "authoritySHA256": strings.Repeat("a", 64)}},
			"reservation": &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: scaleOutSystemNamespace, Name: "asset-" + hex.EncodeToString(assetName[:]), UID: g.ReservationUID},
				Immutable: &yes, Data: map[string]string{"managementUID": string(g.ManagementUID), "namespaceUID": string(g.NamespaceUID),
					"clusterUID": string(g.ClusterUID), "authorityUID": "authority", "assetID": "asset-id", "authoritySHA256": strings.Repeat("a", 64),
					"assetBinding": `{"machineID":"` + strings.Repeat("a", 32) + `","sshFingerprint":"SHA256:` + strings.Repeat("a", 43) + `"}`}},
			"cluster": &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: clusterName, UID: g.ClusterUID,
				Labels: map[string]string{"ok-lab.kubernauts.io/provision-run": g.Generation}},
				Spec: clusterv1.ClusterSpec{Topology: clusterv1.Topology{Workers: clusterv1.WorkersTopology{
					MachineDeployments: []clusterv1.MachineDeploymentTopology{{Name: "workers", Replicas: &g.Target}},
				}}}},
			"deployment": &clusterv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "worker-deployment", UID: g.DeploymentUID,
				Labels: map[string]string{clusterv1.ClusterTopologyMachineDeploymentNameLabel: "workers"}, OwnerReferences: owner("Cluster", clusterName, g.ClusterUID)},
				Spec: clusterv1.MachineDeploymentSpec{ClusterName: clusterName, Replicas: &g.Target}},
			"set": &clusterv1.MachineSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "worker-set", UID: g.SetUID,
				OwnerReferences: owner("MachineDeployment", "worker-deployment", g.DeploymentUID)},
				Spec: clusterv1.MachineSetSpec{ClusterName: clusterName, Replicas: &g.Target}},
			"machine": &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "original-machine", UID: g.BaselineMachines[0],
				Generation: 2, OwnerReferences: owner("MachineSet", "worker-set", g.SetUID)},
				Status: clusterv1.MachineStatus{NodeRef: clusterv1.MachineNodeReference{Name: "original-node"},
					Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 2}}}},
			"host": &infrav1.ByoHost{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: g.HostName, UID: g.HostUID,
				Labels:      map[string]string{infrav1.PlacementGeneration: g.Generation, infrav1.PlacementRole: "worker"},
				Annotations: map[string]string{infrav1.PlacementAuthorization: string(raw)}}},
		}, nil
	}
	for name, tc := range map[string]struct {
		change func(map[string]client.Object)
		allow  bool
	}{
		"original live scope": {allow: true},
		"changed plan": {change: func(o map[string]client.Object) {
			o["slot"].(*corev1.ConfigMap).Data["planSHA256"] = strings.Repeat("f", 64)
		}},
		"indeterminate slot": {change: func(o map[string]client.Object) {
			o["slot"].(*corev1.ConfigMap).Data["phase"] = "indeterminate"
		}},
		"same-name replacement namespace": {change: func(o map[string]client.Object) { o["namespace"].SetUID("foreign") }},
		"sibling reservation": {change: func(o map[string]client.Object) {
			o["reservation"].(*corev1.ConfigMap).Data["clusterUID"] = "sibling"
		}},
		"same-name replacement host":    {change: func(o map[string]client.Object) { o["host"].SetUID("different") }},
		"same-name replacement Machine": {change: func(o map[string]client.Object) { o["machine"].SetUID("different") }},
		"stale Ready condition":         {change: func(o map[string]client.Object) { o["machine"].SetGeneration(3) }},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, err := makeObjects()
			if err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				tc.change(fixture)
			}
			objects := make([]client.Object, 0, len(fixture))
			for _, object := range fixture {
				objects = append(objects, object)
			}
			r := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			live, err := readScaleOutLive(context.Background(), r, ns, reg, now, false)
			if tc.allow {
				if err != nil || live.scope != expected {
					t.Fatalf("authorized scope failed: %v", err)
				}
			} else if err == nil {
				t.Fatal("scope drift was accepted")
			}
		})
	}
	t.Run("native prerequisites and single claim", func(t *testing.T) {
		ctx := context.Background()
		fixture, err := makeObjects()
		if err != nil {
			t.Fatal(err)
		}
		cm := fixture["grant"].(*corev1.ConfigMap)
		g.NotBefore = time.Now().Add(-time.Minute).UTC()
		g.NotAfter = g.NotBefore.Add(5 * time.Minute)
		raw, err := json.Marshal(g)
		if err != nil {
			t.Fatal(err)
		}
		cm.Data[ScaleOutGrantKey] = string(raw)
		set := fixture["set"].(*clusterv1.MachineSet)
		const worker = "worker-set-success"
		clone := func(group, version, kind, templateKind string) clusterv1.ContractVersionedObjectReference {
			template := scaleObject(group, version, templateKind)
			template.SetNamespace(ns)
			template.SetName("template")
			template.SetUID(types.UID(templateKind + "-uid"))
			spec := map[string]any{"postKubeadmCommands": []any{"echo fixture"}}
			if kind == "ByoMachine" {
				spec = map[string]any{"selector": map[string]any{"matchLabels": map[string]any{infrav1.PlacementGeneration: g.Generation, infrav1.PlacementRole: "worker"}}}
			}
			template.Object["spec"] = map[string]any{"template": map[string]any{"spec": spec}}
			fixture[templateKind] = template
			u := scaleObject(group, version, kind)
			u.SetNamespace(ns)
			u.SetName(worker)
			u.SetUID(types.UID(kind + "-uid"))
			u.SetResourceVersion("4")
			u.SetLabels(map[string]string{clusterv1.ClusterNameLabel: clusterName})
			u.SetAnnotations(map[string]string{clusterv1.TemplateClonedFromNameAnnotation: template.GetName(),
				"cluster.x-k8s.io/cloned-from-groupkind": templateKind + "." + group})
			weak := owner("MachineSet", set.Name, set.UID)
			weak[0].Controller = nil
			u.SetOwnerReferences(weak)
			u.Object["spec"] = spec
			fixture[kind] = u
			return clusterv1.ContractVersionedObjectReference{APIGroup: group, Kind: kind, Name: worker}
		}
		bootstrap := clone("bootstrap.cluster.x-k8s.io", "v1beta2", "KubeadmConfig", "KubeadmConfigTemplate")
		infra := clone("infrastructure.cluster.x-k8s.io", "v1beta1", "ByoMachine", "ByoMachineTemplate")
		set.Spec.Template.Spec.Bootstrap.ConfigRef = bootstrap
		set.Spec.Template.Spec.Bootstrap.ConfigRef.Kind = "KubeadmConfigTemplate"
		set.Spec.Template.Spec.Bootstrap.ConfigRef.Name = "template"
		set.Spec.Template.Spec.InfrastructureRef = infra
		set.Spec.Template.Spec.InfrastructureRef.Kind = "ByoMachineTemplate"
		set.Spec.Template.Spec.InfrastructureRef.Name = "template"
		objects := make([]client.Object, 0, len(fixture))
		for _, object := range fixture {
			objects = append(objects, object)
		}
		r := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
		w := &scaleClaimWriter{saved: cm.DeepCopy()}
		const capiUser = "system:serviceaccount:capi-system:capi-manager"
		handler := scaleOutAdmission{reader: r, claimWriter: w, capiUser: capiUser}
		request := func(object client.Object, group, version, resource string) admission.Request {
			t.Helper()
			encoded, err := json.Marshal(object)
			if err != nil {
				t.Fatal(err)
			}
			return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
				Name: worker, Namespace: ns, UID: "original-admission", Operation: admissionv1.Create,
				UserInfo: authnv1.UserInfo{Username: capiUser}, Object: runtime.RawExtension{Raw: encoded},
				Resource: metav1.GroupVersionResource{Group: group, Version: version, Resource: resource},
			}}
		}
		for _, kind := range []string{"KubeadmConfig", "ByoMachine"} {
			obj := fixture[kind]
			gvk := obj.GetObjectKind().GroupVersionKind()
			req := request(obj, gvk.Group, gvk.Version, strings.ToLower(kind)+"s")
			if result := handler.cloneCreate(ctx, &req, reg); !result.Allowed || w.calls != 0 {
				t.Fatalf("native clone CREATE was denied or spent authority: %s", result.Reason)
			}
		}
		machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: worker, UID: "new-machine",
			OwnerReferences: owner("MachineSet", set.Name, set.UID)},
			Spec: clusterv1.MachineSpec{ClusterName: clusterName, Bootstrap: clusterv1.Bootstrap{ConfigRef: bootstrap}, InfrastructureRef: infra},
		}
		req := request(machine, clusterAPIGroup, capiVersion, "machines")
		req.DryRun = &yes
		if result := handler.machineCreate(ctx, &req, reg); !result.Allowed || w.calls != 0 {
			t.Fatalf("dry run wrote or was denied: %s", result.Reason)
		}
		req.DryRun = nil
		if result := handler.machineCreate(ctx, &req, reg); !result.Allowed || w.calls != 1 {
			t.Fatalf("real CREATE did not consume exactly one claim: %s", result.Reason)
		}
		actual := &corev1.ConfigMap{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(cm), actual); err != nil {
			t.Fatal(err)
		}
		actual.Data = w.saved.Data
		if err := r.Update(ctx, actual); err != nil {
			t.Fatal(err)
		}
		prerequisite := request(fixture["ByoMachine"], "infrastructure.cluster.x-k8s.io", "v1beta1", "byomachines")
		if result := handler.cloneCreate(ctx, &prerequisite, reg); result.Allowed || w.calls != 1 {
			t.Fatal("a consumed grant allowed a subsequent clone")
		}
		prerequisite.Operation = admissionv1.Delete
		if result := handler.cloneCreate(ctx, &prerequisite, reg); result.Allowed || w.calls != 1 {
			t.Fatal("native prerequisite DELETE entered the create exception")
		}
		req.UID = "different-admission"
		if result := handler.machineCreate(ctx, &req, reg); result.Allowed || w.calls != 1 {
			t.Fatal("foreign retry reused the grant")
		}
	})

}
