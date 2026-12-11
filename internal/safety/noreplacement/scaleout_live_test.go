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
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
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
				Spec: clusterv1.ClusterSpec{ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "192.0.2.17", Port: 6443}, Topology: clusterv1.Topology{Workers: clusterv1.WorkersTopology{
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
		checkExpiry := func(name string, delayed client.ObjectKey, resource string, evaluate func() Decision) {
			t.Helper()
			if result := evaluate(); !result.Allowed {
				t.Fatalf("%s control rejected: %s", name, result.Reason)
			}
			current, hit := g.NotBefore, false
			handler.clock = func() time.Time { return current }
			handler.reader = expiryRead{Reader: r, after: func(key client.ObjectKey, object client.Object) {
				kind := object.GetObjectKind().GroupVersionKind().Kind
				if _, byomachine := object.(*infrav1.ByoMachine); byomachine {
					kind = "ByoMachine"
				}
				if key == delayed && (resource == "" || kind == resource) {
					hit = true
					current = g.NotAfter
				}
			}}
			result := evaluate()
			handler.reader, handler.clock = r, nil
			expired := strings.Contains(result.Reason, "expired") ||
				result.Reason == "scale-out grant, original scope or ready baseline is invalid"
			if !hit || result.Allowed || !expired {
				t.Fatalf("%s: last read reached=%v, got %+v", name, hit, result)
			}
		}
		for _, track := range []string{"deployment", "set"} {
			obj := fixture[track]
			var kind, resource string
			switch obj.(type) {
			case *clusterv1.MachineDeployment:
				kind, resource = "MachineDeployment", "machinedeployments"
			case *clusterv1.MachineSet:
				kind, resource = "MachineSet", "machinesets"
			}
			target, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
			if err != nil {
				t.Fatal(err)
			}
			newReplicas := &unstructured.Unstructured{Object: target}
			newReplicas.SetGroupVersionKind(clusterv1.GroupVersion.WithKind(kind))
			oldReplicas := newReplicas.DeepCopy()
			if err := unstructured.SetNestedField(oldReplicas.Object, int64(g.Current), "spec", "replicas"); err != nil {
				t.Fatal(err)
			}
			replicaRequest := request(newReplicas, clusterAPIGroup, capiVersion, resource)
			replicaRequest.Name, replicaRequest.Operation = obj.GetName(), admissionv1.Update
			checkExpiry(kind+" replicas", client.ObjectKeyFromObject(fixture["cluster"]), "",
				func() Decision { return handler.replicas(ctx, &replicaRequest, reg, oldReplicas, newReplicas) })
			for _, tc := range []struct {
				name        string
				dryRun      bool
				markerValue string
				change      func(*unstructured.Unstructured)
				otherActor  bool
				allow       bool
			}{
				{name: "native topology probe", dryRun: true, allow: kind == "MachineDeployment"},
				{name: "persisted write"},
				{name: "other principal", dryRun: true, otherActor: true},
				{name: "unexpected marker value", dryRun: true, markerValue: "unexpected"},
				{name: "other annotation", dryRun: true, change: func(obj *unstructured.Unstructured) {
					annotations := obj.GetAnnotations()
					annotations["example.org/other"] = "changed"
					obj.SetAnnotations(annotations)
				}},
				{name: "changed ownership", dryRun: true, change: func(obj *unstructured.Unstructured) {
					obj.SetOwnerReferences(nil)
				}},
				{name: "changed UID", dryRun: true, change: func(obj *unstructured.Unstructured) {
					obj.SetUID("replacement")
				}},
			} {
				t.Run(kind+"/"+tc.name, func(t *testing.T) {
					req := replicaRequest
					req.DryRun = &tc.dryRun
					if tc.otherActor {
						req.UserInfo.Username = "unrelated-operator"
					}
					next := newReplicas.DeepCopy()
					next.SetAnnotations(map[string]string{clusterv1.TopologyDryRunAnnotation: tc.markerValue})
					if tc.change != nil {
						tc.change(next)
					}
					if decision := handler.replicas(ctx, &req, reg, oldReplicas, next); decision.Allowed != tc.allow {
						t.Fatalf("got %+v, want allowed=%v", decision, tc.allow)
					}
					if _, present := next.GetAnnotations()[clusterv1.TopologyDryRunAnnotation]; !present {
						t.Fatal("admission modified the request object")
					}
				})
			}
		}
		for _, kind := range []string{"KubeadmConfig", "ByoMachine"} {
			obj := fixture[kind]
			gvk := obj.GetObjectKind().GroupVersionKind()
			req := request(obj, gvk.Group, gvk.Version, strings.ToLower(kind)+"s")
			if result := handler.cloneCreate(ctx, &req, reg); !result.Allowed || w.calls != 0 {
				t.Fatalf("native clone CREATE was denied or spent authority: %s", result.Reason)
			}
			checkExpiry(kind+" CREATE", client.ObjectKey{Namespace: ns, Name: "template"}, kind+"Template",
				func() Decision { return handler.cloneCreate(ctx, &req, reg) })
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
		checkExpiry("Machine dryRun CREATE", client.ObjectKey{Namespace: ns, Name: worker}, "ByoMachine",
			func() Decision { return handler.machineCreate(ctx, &req, reg) })
		if w.calls != 0 {
			t.Fatal("late expiry before CREATE attempted to claim a grant")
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

		// Record exactly the admitted Machine and its original owned clones.
		machine.ResourceVersion = ""
		if err := r.Create(ctx, machine); err != nil {
			t.Fatal(err)
		}
		type objectKey = client.ObjectKey
		for _, kind := range []string{"KubeadmConfig", "ByoMachine"} {
			obj := fixture[kind]
			if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
				t.Fatal(err)
			}
			obj.SetOwnerReferences(owner("Machine", machine.Name, machine.UID))
			if err := r.Update(ctx, obj); err != nil {
				t.Fatal(err)
			}
		}
		bootstrapConfig := fixture["KubeadmConfig"].(*unstructured.Unstructured)
		nextConfig := bootstrapConfig.DeepCopy()
		discovery := map[string]any{"apiServerEndpoint": "192.0.2.17:6443",
			"token": "abcdef.0123456789abcdef", "caCertHashes": []any{"sha256:" + strings.Repeat("a", 64)}}
		if err := unstructured.SetNestedMap(nextConfig.Object, discovery, "spec", "joinConfiguration", "discovery", "bootstrapToken"); err != nil {
			t.Fatal(err)
		}
		update := func(old, next client.Object, user string) admission.Request {
			t.Helper()
			req := request(next, "", "", "")
			req.Name = old.GetName()
			req.Operation, req.UserInfo.Username = admissionv1.Update, user
			var err error
			req.OldObject.Raw, err = json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			return req
		}
		handler.bootstrapUser, handler.byohUser = "fixture-bootstrap", "fixture-byoh"
		discover := update(bootstrapConfig, nextConfig, handler.bootstrapUser)
		checkExpiry("native discovery", objectKey{Namespace: ns, Name: worker}, "KubeadmConfig",
			func() Decision { return handler.bootstrapDiscovery(ctx, &discover, reg) })
		discover.UserInfo.Username = capiUser
		if handler.bootstrapDiscovery(ctx, &discover, reg).Allowed {
			t.Fatal("discovery was admitted for the core controller identity")
		}
		for _, invalid := range []struct {
			path  []string
			value any
		}{
			{[]string{"spec", "joinConfiguration", "discovery", "bootstrapToken", "apiServerEndpoint"}, "192.0.2.18:6443"},
			{[]string{"spec", "joinConfiguration", "discovery", "bootstrapToken", "unsafeSkipCAVerification"}, true},
			{[]string{"spec", "joinConfiguration", "discovery", "bootstrapToken", "caCertHashes"}, []any{}},
			{[]string{"spec", "joinConfiguration", "discovery", "file"}, map[string]any{"kubeConfigPath": "/fixture"}},
			{[]string{"spec", "postKubeadmCommands"}, []any{"echo unexpected"}},
		} {
			change := nextConfig.DeepCopy()
			if err := unstructured.SetNestedField(change.Object, invalid.value, invalid.path...); err != nil {
				t.Fatal(err)
			}
			if decision := verifyScaleDiscovery(bootstrapConfig, change, "192.0.2.17:6443"); decision.Allowed {
				t.Fatalf("native bootstrap widened %v", invalid.path)
			}
		}

		if err := r.Update(ctx, nextConfig); err != nil {
			t.Fatal(err)
		}
		published := nextConfig.DeepCopy()
		if err := unstructured.SetNestedField(published.Object, worker, "status", "dataSecretName"); err != nil {
			t.Fatal(err)
		}
		publish := update(nextConfig, published, handler.bootstrapUser)
		checkExpiry("native bootstrap status publication", client.ObjectKeyFromObject(nextConfig), "KubeadmConfig",
			func() Decision { return handler.bootstrapPublished(ctx, &publish, reg) })
		if err := r.Update(ctx, published); err != nil {
			t.Fatal(err)
		}
		updatedMachine := machine.DeepCopy()
		updatedMachine.Spec.Bootstrap.DataSecretName = ptr.To(worker)
		machineRequest := update(machine, updatedMachine, capiUser)
		checkExpiry("Machine bootstrap reference", client.ObjectKeyFromObject(machine), "ByoMachine",
			func() Decision { return handler.machineJoin(ctx, &machineRequest, reg, machine, updatedMachine) })
		machine = updatedMachine
		if err := r.Update(ctx, machine); err != nil {
			t.Fatal(err)
		}
		liveHost := &infrav1.ByoHost{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(fixture["host"]), liveHost); err != nil {
			t.Fatal(err)
		}
		nextHost := liveHost.DeepCopy()
		nextHost.Spec.ByoMachineRef = &infrav1.ByoMachineReference{Name: worker, UID: fixture["ByoMachine"].GetUID()}
		nextHost.Spec.BootstrapSecret = &corev1.ObjectReference{Kind: "Secret", Namespace: ns, Name: worker}
		hostRequest := update(liveHost, nextHost, handler.byohUser)
		checkExpiry("host attachment", objectKey{Namespace: ns, Name: worker}, "KubeadmConfig",
			func() Decision { return handler.hostJoin(ctx, &hostRequest, reg, liveHost, nextHost) })
		if err := r.Update(ctx, nextHost); err != nil {
			t.Fatal(err)
		}
		installed := nextHost.DeepCopy()
		installed.Spec.InstallationSecret = &corev1.ObjectReference{Kind: "Secret", Namespace: ns, Name: worker + "-installation"}
		infraMachine := &infrav1.ByoMachine{}
		if err := r.Get(ctx, objectKey{Namespace: ns, Name: worker}, infraMachine); err != nil {
			t.Fatal(err)
		}
		infraMachine.Spec.InstallerRef = &corev1.ObjectReference{Kind: "K8sInstallerConfigTemplate", Name: "install",
			APIVersion: infrav1.GroupVersion.String(), Namespace: ns}
		if err := r.Update(ctx, infraMachine); err != nil {
			t.Fatal(err)
		}
		installer := scaleObject(infrav1.GroupVersion.Group, infrav1.GroupVersion.Version, "K8sInstallerConfig")
		installer.SetNamespace(ns)
		installer.SetName(worker)
		installer.SetUID("installer")
		installer.SetOwnerReferences([]metav1.OwnerReference{{Kind: "ByoMachine", APIVersion: infrav1.GroupVersion.String(),
			Name: worker, UID: infraMachine.UID, Controller: &yes}})
		installer.SetLabels(map[string]string{clusterv1.ClusterNameLabel: clusterName})
		installer.SetAnnotations(map[string]string{infrav1.K8sVersionAnnotation: machine.Spec.Version})
		installSpec := map[string]any{"containerdVersion": "2.4.2"}
		installer.Object["spec"] = installSpec
		template := scaleObject(infrav1.GroupVersion.Group, infrav1.GroupVersion.Version, "K8sInstallerConfigTemplate")
		template.SetNamespace(ns)
		template.SetName("install")
		template.Object["spec"] = map[string]any{"template": map[string]any{"spec": installSpec}}
		if err := r.Create(ctx, template); err != nil {
			t.Fatal(err)
		}
		installerRequest := request(installer, infrav1.GroupVersion.Group, infrav1.GroupVersion.Version, "k8sinstallerconfigs")
		installerRequest.UserInfo.Username = handler.byohUser
		checkExpiry("installer CREATE", client.ObjectKeyFromObject(template), "K8sInstallerConfigTemplate",
			func() Decision { return handler.installerCreate(ctx, &installerRequest, reg) })
		installer.Object["status"] = map[string]any{"ready": true, "installationSecret": map[string]any{"kind": "Secret", "namespace": ns, "name": worker + "-installation"}}
		if err := r.Create(ctx, installer); err != nil {
			t.Fatal(err)
		}
		finalized := installer.DeepCopy()
		finalized.SetFinalizers([]string{infrav1.K8sInstallerConfigFinalizer})
		finalizerRequest := update(installer, finalized, handler.byohUser)
		checkExpiry("installer finalizer", client.ObjectKeyFromObject(installer), "",
			func() Decision { return handler.installerUpdate(ctx, &finalizerRequest, reg) })
		hostRequest = update(nextHost, installed, handler.byohUser)
		checkExpiry("host installation reference", client.ObjectKeyFromObject(installer), "",
			func() Decision { return handler.hostJoin(ctx, &hostRequest, reg, nextHost, installed) })
		unstructured.RemoveNestedField(installer.Object, "status", "installationSecret", "kind")
		if err := r.Update(ctx, installer); err != nil {
			t.Fatal(err)
		}
		nativeInstall := installed.DeepCopy()
		nativeInstall.Spec.InstallationSecret.Kind = ""
		for _, tc := range []struct {
			ref   *corev1.ObjectReference
			allow bool
		}{
			{ref: nativeInstall.Spec.InstallationSecret, allow: true},
			{ref: installed.Spec.InstallationSecret},
			{ref: &corev1.ObjectReference{Namespace: ns, Name: "unrelated-installation"}},
			{ref: &corev1.ObjectReference{Namespace: "sibling", Name: worker + "-installation"}},
		} {
			candidate := nativeInstall.DeepCopy()
			candidate.Spec.InstallationSecret = tc.ref
			req := update(nextHost, candidate, handler.byohUser)
			if decision := handler.hostJoin(ctx, &req, reg, nextHost, candidate); decision.Allowed != tc.allow {
				t.Fatalf("installation ref %+v: got %+v, want allowed=%v", tc.ref, decision, tc.allow)
			}
		}
	})

}

type expiryRead struct {
	client.Reader
	after func(client.ObjectKey, client.Object)
}

func (r expiryRead) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	err := r.Reader.Get(ctx, key, obj, opts...)
	if err == nil {
		r.after(key, obj)
	}
	return err
}
