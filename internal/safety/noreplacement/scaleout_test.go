package noreplacement

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func scaleOutFixture(t *testing.T) (ScaleOutGrant, ScaleOutScope, time.Time, *corev1.ConfigMap) {
	t.Helper()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	g := ScaleOutGrant{
		PlanSHA256: strings.Repeat("d", 64), OperationID: strings.Repeat("a", 32), ManagementUID: "management", NamespaceUID: "namespace",
		ClusterUID: "cluster", DeploymentUID: "deployment", SetUID: "set", SlotUID: "slot",
		ReservationUID: "reservation", HostName: "worker", HostUID: "host", Generation: strings.Repeat("b", 32),
		Current: 1, Target: 2, BaselineMachines: []types.UID{"existing-machine"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Minute),
	}
	scope := ScaleOutScope{
		OperationID: g.OperationID, ManagementUID: g.ManagementUID, NamespaceUID: g.NamespaceUID,
		ClusterUID: g.ClusterUID, DeploymentUID: g.DeploymentUID, SetUID: g.SetUID, SlotUID: g.SlotUID,
		ReservationUID: g.ReservationUID, HostName: g.HostName, HostUID: g.HostUID, Generation: g.Generation,
	}
	raw, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	return g, scope, now, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: scaleOutGrantPrefix + g.OperationID, Labels: map[string]string{GrantLabel: "true"}, Namespace: "example-a", UID: "grant", ResourceVersion: "1"},
		Data:       map[string]string{ScaleOutGrantKey: string(raw)},
	}
}

func TestScaleOutGrantSchema(t *testing.T) {
	_, _, _, original := scaleOutFixture(t)
	raw := original.Data[ScaleOutGrantKey]
	if _, err := ParseScaleOutGrant(raw); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"duplicate":  strings.Replace(raw, `"hostUID":"host"`, `"hostUID":"host","hostUID":"other"`, 1),
		"alias":      strings.Replace(raw, `"hostUID":`, `"HostUID":`, 1),
		"otherShape": raw + " {}",
		"downscale":  strings.Replace(raw, `"targetReplicas":2`, `"targetReplicas":0`, 1),
		"multiAdd":   strings.Replace(raw, `"targetReplicas":2`, `"targetReplicas":3`, 1),
		"noBaseline": strings.Replace(raw, `["existing-machine"]`, "[]", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseScaleOutGrant(content); err == nil {
				t.Fatal("invalid grant accepted")
			}
		})
	}
}

type scaleClaimWriter struct {
	client.Writer
	sync.Mutex
	saved *corev1.ConfigMap
	calls int
}

func (w *scaleClaimWriter) Patch(_ context.Context, object client.Object, patch client.Patch, _ ...client.PatchOption) error {
	w.Lock()
	defer w.Unlock()
	w.calls++
	data, err := patch.Data(object)
	if err != nil {
		return err
	}
	var operations []struct {
		Op    string          `json:"op"`
		Path  string          `json:"path"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(data, &operations); err != nil {
		return err
	}
	if len(operations) != 4 ||
		operations[0].Op != "test" || operations[0].Path != "/metadata/uid" ||
		operations[1].Op != "test" || operations[1].Path != "/metadata/resourceVersion" ||
		operations[2].Op != "test" || operations[2].Path != "/data" ||
		operations[3].Op != "add" || operations[3].Path != "/data/claim" {
		return errors.New("patch bypassed the expected admission fence")
	}
	if string(operations[0].Value) != `"`+string(w.saved.UID)+`"` ||
		string(operations[1].Value) != `"`+w.saved.ResourceVersion+`"` {
		return errors.New("precondition failed")
	}
	var prior map[string]string
	if err := json.Unmarshal(operations[2].Value, &prior); err != nil {
		return err
	}
	if !reflect.DeepEqual(prior, w.saved.Data) {
		return errors.New("original grant data changed")
	}
	var claim string
	if err := json.Unmarshal(operations[3].Value, &claim); err != nil {
		return err
	}
	w.saved.ResourceVersion = "2"
	w.saved.Data[GrantClaimKey] = claim
	w.saved.DeepCopyInto(object.(*corev1.ConfigMap))
	return nil
}

func testScaleClaim(name string) ScaleOutClaim {
	return ScaleOutClaim{
		Name: name, MachineUID: types.UID(name + "-uid"), AdmissionUID: "admission",
		BootstrapUID: "bootstrap", InfraUID: "infra", RequestSHA256: strings.Repeat("c", 64),
	}
}

func TestScaleOutClaimIsRequestBoundAndSingleUse(t *testing.T) {
	g, scope, now, original := scaleOutFixture(t)
	writer := &scaleClaimWriter{saved: original.DeepCopy()}
	ctx := context.Background()
	if err := ClaimScaleOutMachine(ctx, writer, original, scope, "example-a", testScaleClaim("worker-test"), true, now); err != nil || writer.calls != 0 {
		t.Fatalf("dry run wrote or failed: %v", err)
	}
	wrong := scope
	wrong.HostUID = "replacement"
	wrongScope := []ScaleOutScope{wrong}
	wrong = scope
	wrong.OperationID = strings.Repeat("c", 32)
	wrongScope = append(wrongScope, wrong)
	wrong = scope
	wrong.ReservationUID = "other"
	wrongScope = append(wrongScope, wrong)
	for _, bad := range wrongScope {
		if err := ClaimScaleOutMachine(ctx, writer, original, bad, "example-a", testScaleClaim("worker-test"), false, now); err == nil || writer.calls != 0 {
			t.Fatal("scope drift reached the writer")
		}
	}
	if err := ClaimScaleOutMachine(ctx, writer, original, scope, "example-a", testScaleClaim("worker-test"), false, g.NotAfter); err == nil || writer.calls != 0 {
		t.Fatal("expiry reached the writer")
	}
	if err := ClaimScaleOutMachine(ctx, writer, original, scope, "sibling", testScaleClaim("worker-test"), false, now); err == nil || writer.calls != 0 {
		t.Fatal("foreign namespace reached the writer")
	}
	for _, drift := range []func(*corev1.ConfigMap){
		func(cm *corev1.ConfigMap) { cm.UID = "replacement-grant" },
		func(cm *corev1.ConfigMap) { cm.ResourceVersion = "advanced" },
		func(cm *corev1.ConfigMap) { cm.Data[GrantClaimKey] = "changed" },
	} {
		stale := &scaleClaimWriter{saved: original.DeepCopy()}
		drift(stale.saved)
		if err := ClaimScaleOutMachine(ctx, stale, original, scope, original.Namespace, testScaleClaim("worker-test"), false, now); err == nil {
			t.Fatal("drifted grant accepted original CAS")
		}
	}

	results := make(chan error, 2)
	for _, name := range []string{"worker-one", "worker-two"} {
		go func(name string) {
			results <- ClaimScaleOutMachine(ctx, writer, original, scope, "example-a", testScaleClaim(name), false, now)
		}(name)
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("exactly one authorization must win: %v / %v", first, second)
	}
	var winner ScaleOutClaim
	if err := json.Unmarshal([]byte(writer.saved.Data[GrantClaimKey]), &winner); err != nil {
		t.Fatal(err)
	}
	if err := ClaimScaleOutMachine(ctx, writer, writer.saved, scope, "example-a", winner, false, now); err != nil || writer.calls != 2 {
		t.Fatalf("exact-request replay failed or wrote again: %v", err)
	}
	for _, change := range []func(*ScaleOutClaim){
		func(c *ScaleOutClaim) { c.MachineUID = "same-name-replacement" },
		func(c *ScaleOutClaim) { c.AdmissionUID = "fresh-request" },
		func(c *ScaleOutClaim) { c.BootstrapUID = "new-bootstrap" },
		func(c *ScaleOutClaim) { c.InfraUID = "new-infra" },
		func(c *ScaleOutClaim) { c.RequestSHA256 = strings.Repeat("d", 64) },
	} {
		drift := winner
		change(&drift)
		if err := ClaimScaleOutMachine(ctx, writer, writer.saved, scope, "example-a", drift, false, now); err == nil || writer.calls != 2 {
			t.Fatal("same-name drift reached the writer or was allowed")
		}
	}
	if err := ClaimScaleOutMachine(ctx, writer, writer.saved, scope, "example-a", testScaleClaim("worker-three"), false, now); err == nil {
		t.Fatal("an occupied grant allowed a second identity")
	}
}

func TestScaleOutGrantActorAndSchemaIsolation(t *testing.T) {
	g, _, now, grant := scaleOutFixture(t)
	claimed := grant.DeepCopy()
	raw, err := json.Marshal(testScaleClaim("worker-one"))
	if err != nil {
		t.Fatal(err)
	}
	claimed.Data[GrantClaimKey] = string(raw)
	if !evaluateScaleOutConfigMap(Create, ActorApprover, false, nil, grant, now).Allowed ||
		!evaluateScaleOutConfigMap(Update, ActorOther, true, grant, claimed, now).Allowed {
		t.Fatal("expected approver create and Guard claim to be allowed")
	}
	drift := claimed.DeepCopy()
	drift.Labels = nil
	changedScope := claimed.DeepCopy()
	changedScope.Data[ScaleOutGrantKey] = strings.Replace(grant.Data[ScaleOutGrantKey], `"hostUID":"host"`, `"hostUID":"other"`, 1)
	extra := claimed.DeepCopy()
	extra.Data["unexpected"] = "value"
	ambiguous := claimed.DeepCopy()
	ambiguous.Data[GrantClaimKey] = strings.TrimSuffix(string(raw), "}") + `,"name":"worker-one"}`

	for _, d := range []Decision{
		evaluateScaleOutConfigMap(Create, ActorInitiator, false, nil, grant, now),
		evaluateScaleOutConfigMap(Create, ActorApprover, true, nil, grant, now),
		evaluateScaleOutConfigMap(Update, ActorApprover, true, grant, claimed, now),
		evaluateScaleOutConfigMap(Create, ActorApprover, false, nil, claimed, now),
		evaluateScaleOutConfigMap(Update, ActorInitiator, false, grant, claimed, now),
		evaluateScaleOutConfigMap(Update, ActorOther, true, claimed, claimed, now),
		evaluateScaleOutConfigMap(Update, ActorOther, true, grant, drift, now),
		evaluateScaleOutConfigMap(Update, ActorOther, true, grant, changedScope, now),
		evaluateScaleOutConfigMap(Update, ActorOther, true, grant, extra, now),
		evaluateScaleOutConfigMap(Update, ActorOther, true, grant, ambiguous, now),
		evaluateScaleOutConfigMap(Update, ActorOther, true, grant, claimed, g.NotAfter),
		evaluateScaleOutConfigMap(Delete, ActorApprover, false, claimed, nil, now),
		GuardGrantConfigMap(Create, ActorApprover, nil, grant),
	} {
		if d.Allowed {
			t.Fatal("unapproved grant operation succeeded")
		}
	}
}

func TestScaleOutClaimAdmissionSeparatesGuardFromApprover(t *testing.T) {
	g, _, _, original := scaleOutFixture(t)
	g.NotBefore = time.Now().Add(-time.Minute).UTC()
	g.NotAfter = g.NotBefore.Add(5 * time.Minute)
	raw := func(value any) []byte {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	original.Data[ScaleOutGrantKey] = string(raw(g))
	claimed := original.DeepCopy()
	claimed.Data[GrantClaimKey] = string(raw(testScaleClaim("worker-one")))
	const writer = "system:serviceaccount:guard:standalone"
	h := NewGrantConfigMapAdmissionHandler(GuardActors{Approvers: map[string]struct{}{"approver": {}}})
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Name: original.Name, Namespace: original.Namespace, Operation: admissionv1.Update,
		UserInfo: authnv1.UserInfo{Username: writer}, Object: runtime.RawExtension{Raw: raw(claimed)},
		OldObject: runtime.RawExtension{Raw: raw(original)},
	}}
	if h.Handle(context.Background(), req).Allowed {
		t.Fatal("a default deployment admitted a scale-out grant claim")
	}
	h.scaleOutClaimUser = writer
	if !h.Handle(context.Background(), req).Allowed {
		t.Fatal("the independently authorized Guard claim was denied")
	}
	req.UserInfo.Username = "approver"
	if h.Handle(context.Background(), req).Allowed {
		t.Fatal("the grant approver was allowed to spend the grant")
	}
	req.UserInfo.Username = writer
	req.Operation = admissionv1.Create
	req.OldObject = runtime.RawExtension{}
	req.Object.Raw = raw(original)
	if h.Handle(context.Background(), req).Allowed {
		t.Fatal("the claim writer was allowed to issue the grant")
	}
}

func TestScaleOutClaimUsesAdmittedMachineAndLiveClones(t *testing.T) {
	_, scope, _, grant := scaleOutFixture(t)
	const machineName = "workers-xyz"
	set := &clusterv1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{Name: "workers", Namespace: grant.Namespace, UID: scope.SetUID},
		Spec:       clusterv1.MachineSetSpec{ClusterName: "cluster-a"},
	}
	owner := metav1.OwnerReference{Kind: "MachineSet", APIVersion: clusterv1.GroupVersion.String(), Name: set.Name, UID: set.UID}
	clone := func(group, kind string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(group + "/v1beta1")
		u.SetKind(kind)
		u.SetName(machineName)
		u.SetNamespace(grant.Namespace)
		u.SetUID(types.UID(kind + "-uid"))
		u.SetResourceVersion("4")
		u.SetOwnerReferences([]metav1.OwnerReference{owner})
		return u
	}
	bootstrap := clone("bootstrap.cluster.x-k8s.io", "KubeadmConfig")
	infra := clone("infrastructure.cluster.x-k8s.io", "ByoMachine")
	ref := func(u *unstructured.Unstructured) clusterv1.ContractVersionedObjectReference {
		return clusterv1.ContractVersionedObjectReference{APIGroup: u.GroupVersionKind().Group, Kind: u.GetKind(), Name: u.GetName()}
	}
	isController := true
	owner.Controller = &isController
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: machineName, Namespace: grant.Namespace, UID: "machine-uid", OwnerReferences: []metav1.OwnerReference{owner}},
		Spec: clusterv1.MachineSpec{
			ClusterName: set.Spec.ClusterName, Bootstrap: clusterv1.Bootstrap{ConfigRef: ref(bootstrap)}, InfrastructureRef: ref(infra),
		},
	}
	raw, err := json.Marshal(machine)
	if err != nil {
		t.Fatal(err)
	}
	const native = "system:serviceaccount:capi-system:capi-manager"
	req := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create, Namespace: grant.Namespace, Name: machineName, UID: "admission-uid",
		Resource: metav1.GroupVersionResource{Group: clusterAPIGroup, Version: capiVersion, Resource: "machines"},
		UserInfo: authnv1.UserInfo{Username: native}, Object: runtime.RawExtension{Raw: raw},
	}}
	claim, err := ScaleOutClaimForMachine(req, native, scope, set, bootstrap, infra)
	if err != nil || claim.MachineUID != machine.UID || claim.AdmissionUID != req.UID || claim.BootstrapUID != bootstrap.GetUID() || claim.InfraUID != infra.GetUID() {
		t.Fatalf("admission identities were not bound: %v", err)
	}
	for _, tc := range []struct {
		template *int32
		machine  int32
		allow    bool
	}{
		{machine: 10, allow: true},
		{machine: 11},
		{template: ptr.To(int32(15)), machine: 10},
		{template: ptr.To(int32(15)), machine: 15, allow: true},
	} {
		candidate := machine.DeepCopy()
		candidate.Spec.Deletion.NodeDeletionTimeoutSeconds = &tc.machine
		template := set.DeepCopy()
		template.Spec.Template.Spec.Deletion.NodeDeletionTimeoutSeconds = tc.template
		update := req
		update.Object.Raw, err = json.Marshal(candidate)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ScaleOutClaimForMachine(update, native, scope, template, bootstrap, infra); (err == nil) != tc.allow {
			t.Fatalf("template timeout %v, admitted timeout %d: %v", tc.template, tc.machine, err)
		}
	}
	joined := machine.DeepCopy()
	secret := "verified-bootstrap"
	joined.Spec.Bootstrap.DataSecretName = &secret
	joined.Spec.ProviderID = "byoh://worker/id"
	if d := verifyScaleOutMachineJoin(claim, machine, joined, &secret, joined.Spec.ProviderID); !d.Allowed {
		t.Fatalf("verified native join fields were rejected: %s", d.Reason)
	}
	stolen := joined.DeepCopy()
	stolen.Spec.ProviderID = "byoh://sibling/id"
	replacement := machine.DeepCopy()
	replacement.UID = "replacement"
	if verifyScaleOutMachineJoin(claim, machine, stolen, &secret, joined.Spec.ProviderID).Allowed ||
		verifyScaleOutMachineJoin(claim, replacement, joined, &secret, joined.Spec.ProviderID).Allowed {
		t.Fatal("foreign provider identity or replacement Machine reached the join exception")
	}
	for _, old := range []*unstructured.Unstructured{bootstrap, infra} {
		next := old.DeepCopy()
		next.SetOwnerReferences([]metav1.OwnerReference{{
			APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine", Name: machine.Name, UID: machine.UID,
			Controller: &isController, BlockOwnerDeletion: &isController,
		}})
		if d := verifyScaleOutCloneOwner(claim, set, machine, old, next); !d.Allowed {
			t.Fatalf("native %s owner handoff was denied: %s", old.GetKind(), d.Reason)
		}
		next.Object["spec"] = map[string]any{"unexpected": "change"}
		if verifyScaleOutCloneOwner(claim, set, machine, old, next).Allowed {
			t.Fatal("owner handoff allowed clone spec drift")
		}
	}

	for name, change := range map[string]func(*admission.Request, *unstructured.Unstructured){
		"wrong actor":          func(r *admission.Request, _ *unstructured.Unstructured) { r.UserInfo.Username = "operator" },
		"missing admission ID": func(r *admission.Request, _ *unstructured.Unstructured) { r.UID = "" },
		"prior object":         func(r *admission.Request, _ *unstructured.Unstructured) { r.OldObject = r.Object },
		"missing clone UID":    func(_ *admission.Request, b *unstructured.Unstructured) { b.SetUID("") },
		"wrong clone name":     func(_ *admission.Request, b *unstructured.Unstructured) { b.SetName("sibling-clone") },
		"wrong clone owner": func(_ *admission.Request, b *unstructured.Unstructured) {
			old := b.GetOwnerReferences()
			old[0].UID = "sibling-set"
			b.SetOwnerReferences(old)
		},
		"deleting clone": func(_ *admission.Request, b *unstructured.Unstructured) {
			ts := metav1.Now()
			b.SetDeletionTimestamp(&ts)
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad, clone := req, bootstrap.DeepCopy()
			change(&bad, clone)
			if _, err := ScaleOutClaimForMachine(bad, native, scope, set, clone, infra); err == nil {
				t.Fatal("invalid admission request was accepted")
			}
		})
	}
}

func TestScaleOutReplicasOnlyAllowsExactWorkerIncrease(t *testing.T) {
	grant, scope, now, _ := scaleOutFixture(t)
	for _, kind := range []TargetKind{TargetMachineDeployment, TargetMachineSet} {
		t.Run(string(kind), func(t *testing.T) {
			uid := grant.DeploymentUID
			if kind == TargetMachineSet {
				uid = grant.SetUID
			}
			old := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": clusterAPIGroup + "/" + capiVersion,
				"kind":       string(kind),
				"metadata":   map[string]any{"name": "workers", "namespace": "a", "uid": string(uid)},
				"spec":       map[string]any{"replicas": int64(1), "template": map[string]any{"pinned": true}},
			}}
			next := old.DeepCopy()
			next.Object["spec"].(map[string]any)["replicas"] = int64(2)
			if !VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, old, next, now).Allowed {
				t.Fatal("exact worker increase was denied")
			}
			oldBookkeeping, newBookkeeping := old.DeepCopy(), next.DeepCopy()
			oldBookkeeping.SetAnnotations(map[string]string{
				clusterv1.DesiredReplicasAnnotation: "1", clusterv1.MaxReplicasAnnotation: "1", "example.org/unchanged": "true",
			})
			newBookkeeping.SetAnnotations(map[string]string{
				clusterv1.DesiredReplicasAnnotation: "2", clusterv1.MaxReplicasAnnotation: "2", "example.org/unchanged": "true",
			})
			if result := VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, oldBookkeeping, newBookkeeping, now); result.Allowed != (kind == TargetMachineSet) {
				t.Fatalf("native MachineSet bookkeeping: %+v", result)
			}
			for _, change := range []map[string]string{
				{clusterv1.MaxReplicasAnnotation: "3"},
				{clusterv1.DesiredReplicasAnnotation: "1"},
				{"example.org/unchanged": "false"},
			} {
				bad := newBookkeeping.DeepCopy()
				for key, value := range change {
					annotations := bad.GetAnnotations()
					annotations[key] = value
					bad.SetAnnotations(annotations)
				}
				if VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, oldBookkeeping, bad, now).Allowed {
					t.Fatalf("unexpected bookkeeping change allowed: %v", change)
				}
			}
			changed := next.DeepCopy()
			changed.Object["spec"].(map[string]any)["template"] = map[string]any{"pinned": false}
			tooMany := next.DeepCopy()
			tooMany.Object["spec"].(map[string]any)["replicas"] = int64(3)
			foreign := next.DeepCopy()
			foreign.SetUID("foreign")
			for _, decision := range []Decision{
				VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, old, changed, now),
				VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, old, tooMany, now),
				VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, old, foreign, now),
				VerifyScaleOutReplicas(grant, scope, []types.UID{"replacement"}, old, next, now),
				VerifyScaleOutReplicas(grant, scope, grant.BaselineMachines, old, next, grant.NotAfter),
			} {
				if decision.Allowed {
					t.Fatal("unauthorized child update was allowed")
				}
			}
		})
	}
}

func TestScaleOutLostClaimResponseCannotAuthorizeDifferentName(t *testing.T) {
	_, scope, now, cm := scaleOutFixture(t)
	writer := &scaleClaimWriter{saved: cm.DeepCopy()}
	lost := &scaleLostResponseWriter{delegate: writer}
	ctx := context.Background()
	if err := ClaimScaleOutMachine(ctx, lost, cm, scope, "example-a", testScaleClaim("first"), false, now); err == nil {
		t.Fatal("lost response was treated as successful")
	}
	if err := ClaimScaleOutMachine(ctx, writer, writer.saved, scope, "example-a", testScaleClaim("second"), false, now); err == nil {
		t.Fatal("lost response allowed an extra Machine identity")
	}
	if err := ClaimScaleOutMachine(ctx, writer, writer.saved, scope, "example-a", testScaleClaim("first"), false, now); err != nil {
		t.Fatalf("readback of the exact claim failed: %v", err)
	}
}

type scaleLostResponseWriter struct {
	client.Writer
	delegate client.Writer
}

func (w *scaleLostResponseWriter) Patch(ctx context.Context, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
	if err := w.delegate.Patch(ctx, object, patch, opts...); err != nil {
		return err
	}
	return errors.New("connection lost after api commit")
}
