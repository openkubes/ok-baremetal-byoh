// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package admissiontest_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	noreplacement "github.com/openkubes/ok-baremetal-byoh/internal/safety/noreplacement"
	"github.com/openkubes/ok-baremetal-byoh/test/utils/crds"
)

const (
	inProgress  = "in-place-updates.internal.cluster.x-k8s.io/update-in-progress"
	receiveFrom = "in-place-updates.internal.cluster.x-k8s.io/receive-machines-from-machinesets"
	moveTo      = "in-place-updates.internal.cluster.x-k8s.io/move-machines-to-machineset"
	kcpManager  = "capi-kubeadmcontrolplane"
	approver    = "system:serviceaccount:okx-inplace-system:okx-upgrade-approver"
	initiator   = "system:serviceaccount:okx-inplace-system:okx-upgrade-initiator"
)

var byoMachineGVK = schema.GroupVersionKind{Group: "infrastructure.cluster.x-k8s.io", Version: "v1beta1", Kind: "ByoMachine"}

// TestClusterAPIWrites sends, through a real API server with the deployed
// webhook configuration and the real grant reader, the requests that Cluster
// API v1.15.1 sends for a Machine, an InfraMachine and a MachineSet in an
// in-place update, in their wire form (server-side apply, merge patch, dry-run).
//
//nolint:gocyclo,funlen // one API server for all requests.
func TestClusterAPIWrites(t *testing.T) {
	core, err := crds.ClusterAPICoreDir()
	if err != nil {
		t.Fatal(err)
	}
	kcpCRDs, err := crds.ClusterAPIKubeadmControlPlaneDir()
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join("..", "..", "..", "..", "config")
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{core, kcpCRDs, filepath.Join(root, "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{filepath.Join(root, "inplace", "base", "webhooks.yaml")}},
	}
	auditDirectory := t.TempDir()
	policyFile := filepath.Join(auditDirectory, "policy.yaml")
	auditFile := filepath.Join(auditDirectory, "audit.jsonl")
	if writeErr := os.WriteFile(policyFile, []byte(`apiVersion: audit.k8s.io/v1
kind: Policy
rules:
  - level: Metadata
    verbs: ["patch"]
    resources:
      - group: ""
        resources: ["configmaps"]
`), 0600); writeErr != nil {
		t.Fatal(writeErr)
	}
	env.ControlPlane.GetAPIServer().Configure().
		Set("audit-policy-file", policyFile).
		Set("audit-log-path", auditFile).
		Set("audit-log-mode", "blocking-strict")
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = env.Stop() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, clusterv1.AddToScheme} {
		if err = add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	as := func(user string) client.Client {
		u := rest.CopyConfig(cfg)
		u.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: []string{"system:masters", "system:authenticated"}}
		k, clientErr := client.New(u, client.Options{Scheme: scheme})
		must(clientErr)
		return k
	}

	const ns = "ha1"
	must(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}))
	cluster := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "ha1", Namespace: ns}, Spec: clusterv1.ClusterSpec{Paused: ptr(false)}}
	must(c.Create(ctx, cluster))
	k, d := kcp(ns), md(ns)
	must(c.Create(ctx, k))
	must(c.Create(ctx, d))
	yes := true
	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-1", Namespace: ns, Labels: map[string]string{"cluster.x-k8s.io/cluster-name": "ha1"},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "controlplane.cluster.x-k8s.io/v1beta2", Kind: "KubeadmControlPlane", Name: k.GetName(), UID: k.GetUID(), Controller: &yes}}},
		Spec: clusterv1.MachineSpec{ClusterName: "ha1", Version: "v1.36.6", Bootstrap: clusterv1.Bootstrap{DataSecretName: ptr("x")},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: byoMachineGVK.Group, Kind: byoMachineGVK.Kind, Name: "bm-cp-1"}},
	}
	must(c.Create(ctx, machine))
	remediated := machine.DeepCopy()
	remediated.ObjectMeta = metav1.ObjectMeta{Name: "cp-2", Namespace: ns, Labels: machine.Labels, OwnerReferences: machine.OwnerReferences,
		Annotations: map[string]string{"controlplane.cluster.x-k8s.io/remediation-for": `{"machine":"cp-0","timestamp":"2026-12-01T00:00:00Z","retryCount":0}`}}
	remediated.Spec.InfrastructureRef.Name = "bm-cp-2"
	must(c.Create(ctx, remediated))
	// The InfraMachine as Cluster API applies it: spec, owner, labels and annotations.
	infra := func(annotations map[string]any, edit func(map[string]any)) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "infrastructure.cluster.x-k8s.io/v1beta1", "kind": "ByoMachine",
			"metadata": map[string]any{"name": "bm-cp-1", "namespace": ns, "annotations": annotations,
				"labels":          map[string]any{"cluster.x-k8s.io/cluster-name": "ha1"},
				"ownerReferences": []any{map[string]any{"apiVersion": "cluster.x-k8s.io/v1beta2", "kind": "Machine", "name": machine.Name, "uid": string(machine.UID), "controller": true}}},
			"spec": map[string]any{},
		}}
		if edit != nil {
			edit(u.Object)
		}
		return u
	}
	cloned := map[string]any{"cluster.x-k8s.io/cloned-from-name": "ha1-cp"}
	apply := func(u *unstructured.Unstructured, opts ...client.PatchOption) error {
		data, marshalErr := json.Marshal(u.Object)
		must(marshalErr)
		return c.Patch(ctx, u, client.RawPatch(types.ApplyPatchType, data), append([]client.PatchOption{client.FieldOwner(kcpManager), client.ForceOwnership}, opts...)...)
	}
	must(apply(infra(cloned, nil)))
	source := &clusterv1.MachineSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ha1-md-0-old", Namespace: ns,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "cluster.x-k8s.io/v1beta2", Kind: "MachineDeployment", Name: d.GetName(), UID: d.GetUID(), Controller: &yes}}},
		Spec: clusterv1.MachineSetSpec{ClusterName: "ha1", Replicas: ptr(int32(1)), Selector: metav1.LabelSelector{MatchLabels: map[string]string{"pool": "a"}},
			Template: clusterv1.MachineTemplateSpec{ObjectMeta: clusterv1.ObjectMeta{Labels: map[string]string{"pool": "a"}}, Spec: clusterv1.MachineSpec{
				ClusterName: "ha1", Version: "v1.36.6", Bootstrap: clusterv1.Bootstrap{DataSecretName: ptr("x")},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: byoMachineGVK.Group, Kind: "ByoMachineTemplate", Name: "t"}}}},
	}
	must(c.Create(ctx, source))

	regs := map[string]noreplacement.NamespaceRegistration{ns: {Protected: true, ClusterName: "ha1", ClusterUID: string(cluster.UID)}}
	lookup := noreplacement.KubernetesClusterLookup(c)
	reader := noreplacement.KubernetesGrantReader{Reader: c}
	resolver := noreplacement.TargetResolver{Reader: c}
	opts := &env.WebhookInstallOptions
	server := webhook.NewServer(webhook.Options{Host: opts.LocalServingHost, Port: opts.LocalServingPort, CertDir: opts.LocalServingCertDir})
	server.Register(noreplacement.MachineAdmissionPath, &webhook.Admission{Handler: noreplacement.NewMachineAdmissionHandler(regs, lookup).WithGrantReader(reader).WithResolver(resolver)})
	server.Register(noreplacement.MachineSetAdmissionPath, &webhook.Admission{Handler: noreplacement.NewMachineSetAdmissionHandler(regs, lookup, reader)})
	server.Register(noreplacement.ByoMachineAdmissionPath, &webhook.Admission{Handler: noreplacement.NewByoMachineAdmissionHandler(regs, lookup, reader, resolver)})
	server.Register(noreplacement.IntentAdmissionPath, &webhook.Admission{Handler: noreplacement.NewIntentAdmissionHandler(regs, lookup, reader)})
	server.Register(noreplacement.NamespaceAdmissionPath, &webhook.Admission{Handler: noreplacement.NewNamespaceAdmissionHandler(regs)})
	server.Register(noreplacement.GrantConfigMapAdmissionPath, &webhook.Admission{Handler: noreplacement.NewGrantConfigMapAdmissionHandler(noreplacement.GuardActors{
		Approvers: map[string]struct{}{approver: {}}, Initiators: map[string]struct{}{initiator: {}},
	})})
	go func() { _ = server.Start(ctx) }()
	deadline := time.Now().Add(20 * time.Second)
	for server.StartedChecker()(nil) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the webhook server did not start")
		}
		time.Sleep(100 * time.Millisecond)
	}
	must(c.Patch(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+noreplacement.ProtectedNamespaceLabel+`":"true"}}}`))))

	allowed := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Errorf("%s was denied: %v", what, err)
		}
	}
	denied := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "denied the request") {
			t.Errorf("%s: got %v, want an admission denial", what, err)
		}
	}
	grant := func(fixture, targetUID string) *corev1.ConfigMap {
		t.Helper()
		raw, readErr := os.ReadFile(filepath.Join("..", "testdata", fixture))
		must(readErr)
		cm := &corev1.ConfigMap{}
		must(json.Unmarshal(raw, cm))
		cm.Namespace = ns
		cm.Data["clusterUID"], cm.Data["targetUID"] = string(cluster.UID), targetUID
		cm.Data["notAfter"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		must(as(approver).Create(ctx, cm))
		must(as(initiator).Patch(ctx, cm, client.RawPatch(types.MergePatchType, []byte(`{"data":{"claim":"c"}}`))))
		return cm
	}
	marked := map[string]any{"cluster.x-k8s.io/cloned-from-name": "ha1-cp", inProgress: ""}
	msPatch := func(key, value string) error {
		return c.Patch(ctx, source.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"`+key+`":`+value+`}}}`)))
	}

	// No grant exists: the probes of CanUpdateMachine pass, nothing else does.
	allowed("the dry-run apply of the current InfraMachine (CanUpdateMachine)", apply(infra(cloned, nil), client.DryRunAll))
	allowed("the dry-run apply of the desired InfraMachine with new metadata", apply(infra(map[string]any{"cluster.x-k8s.io/cloned-from-name": "ha1-cp-new"}, nil), client.DryRunAll))
	denied("the dry-run apply of an InfraMachine with another spec", apply(infra(cloned, func(o map[string]any) { o["spec"] = map[string]any{"providerID": "byoh://other"} }), client.DryRunAll))
	allowed("the apply of an unchanged InfraMachine", apply(infra(cloned, nil)))
	denied("the apply of other metadata of the InfraMachine", apply(infra(map[string]any{"cluster.x-k8s.io/cloned-from-name": "ha1-cp-new"}, nil)))
	denied("the dry-run of the mark without a grant", apply(infra(marked, nil), client.DryRunAll))
	denied("the mark without a grant", apply(infra(marked, nil)))
	denied("the receive annotation without a grant", msPatch(receiveFrom, `"ha1-md-0-old"`))
	denied("the move annotation without a grant", msPatch(moveTo, `"ha1-md-0-new"`))

	// Under the grants: the mark, its retry, and the routing of the move.
	grant("rendered-grant-kcp.json", string(k.GetUID()))
	mdGrant := grant("rendered-grant-md.json", string(d.GetUID()))
	const siblingNamespace = "sibling"
	must(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: siblingNamespace}}))
	sibling := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: mdGrant.Name, Namespace: siblingNamespace, Labels: mdGrant.Labels},
		Data:       mdGrant.DeepCopy().Data,
	}
	sibling.Data["clusterUID"] = "sibling-cluster"
	delete(sibling.Data, "claim")
	must(as(approver).Create(ctx, sibling))
	must(as(initiator).Patch(ctx, sibling, client.RawPatch(types.MergePatchType, []byte(`{"data":{"claim":"sibling-claim"}}`))))
	allowed("the mark of the InfraMachine (KCP-IM)", apply(infra(marked, nil)))
	allowed("the same apply again, when the trigger is retried", apply(infra(marked, nil)))
	allowed("the dry-run apply of the marked InfraMachine", apply(infra(marked, nil), client.DryRunAll))
	denied("a spec change of the InfraMachine under the grant", apply(infra(marked, func(o map[string]any) { o["spec"] = map[string]any{"providerID": "byoh://other"} })))
	allowed("the receive annotation under the grant", msPatch(receiveFrom, `"ha1-md-0-old"`))
	allowed("the move annotation under the grant", msPatch(moveTo, `"ha1-md-0-new"`))
	// Cluster API v1.15.1 writes the Machine trigger as a JSON value in a merge patch. The Guard checks presence only.
	machinePatch := func(m *clusterv1.Machine, patch string) error {
		return c.Patch(ctx, m.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(patch)), client.DryRunAll)
	}
	trigger := `"` + inProgress + `":"{\"affectsAvailability\":false}"`
	allowed("the v1.15 Machine trigger with a JSON value", machinePatch(machine, `{"metadata":{"annotations":{`+trigger+`}}}`))
	allowed("the v1.15 move annotation with a JSON value under the grant",
		msPatch(moveTo, `"{\"name\":\"ha1-md-0-new\",\"affectsAvailability\":true}"`))
	// The v1.15 trigger also removes remediation-for. The Guard keeps reserved annotations unchanged, so the trigger of a
	// Machine that KCP created by remediation fails closed (work package blocker B1, decision pending).
	denied("the v1.15 Machine trigger that removes remediation-for", machinePatch(remediated,
		`{"metadata":{"annotations":{`+trigger+`,"controlplane.cluster.x-k8s.io/remediation-for":null}}}`))
	// CompletedButDirty is never answered by the BYOH extension; the dirty mark stays closed.
	denied("the dirty mark of a completed in-place update", machinePatch(machine,
		`{"metadata":{"annotations":{"in-place-updates.internal.cluster.x-k8s.io/dirty":""}}}`))

	// The replacement fallback stays closed, with and without a dry-run.
	denied("Machine DELETE (fallback)", c.Delete(ctx, machine.DeepCopy()))
	denied("Machine DELETE (fallback, dry-run)", c.Delete(ctx, machine.DeepCopy(), client.DryRunAll))
	replacement := machine.DeepCopy()
	replacement.ObjectMeta = metav1.ObjectMeta{Name: "cp-new", Namespace: ns, Labels: machine.Labels, OwnerReferences: machine.OwnerReferences}
	denied("Machine CREATE (fallback)", c.Create(ctx, replacement))
	denied("ByoMachine DELETE", c.Delete(ctx, infra(nil, nil)))

	revoke := client.RawPatch(types.MergePatchType, []byte(`{"data":{"revoked":"true"}}`))
	denied("grant revocation by the approver", as(approver).Patch(ctx, mdGrant.DeepCopy(), revoke))
	denied("grant revocation by an unrelated administrator", c.Patch(ctx, mdGrant.DeepCopy(), revoke))
	denied("revocation plus a grant data change", as(initiator).Patch(ctx, mdGrant.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"data":{"revoked":"true","claim":"other"}}`))))
	denied("revocation plus a metadata change", as(initiator).Patch(ctx, mdGrant.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"data":{"revoked":"true"},"metadata":{"annotations":{"changed":"true"}}}`))))
	denied("revocation with a malformed marker", as(initiator).Patch(ctx, mdGrant.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"data":{"revoked":"false"}}`))))
	allowed("an in-window grant admits a move before revocation", msPatch(moveTo, `"ha1-md-0-other"`))
	must(as(initiator).Patch(ctx, mdGrant, revoke))
	if mdGrant.Data[noreplacement.GrantRevokedKey] != "true" || mdGrant.Data["claim"] != "c" {
		t.Fatal("revocation did not preserve the claim and persist the tombstone")
	}
	denied("the revoked grant cannot authorize a further move before expiry", msPatch(moveTo, `"ha1-md-0-replay"`))
	denied("the initiator cannot remove the tombstone", as(initiator).Patch(ctx, mdGrant.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"data":{"revoked":null}}`))))
	denied("the initiator cannot replay a claim", as(initiator).Patch(ctx, mdGrant.DeepCopy(),
		client.RawPatch(types.MergePatchType, []byte(`{"data":{"claim":"replay"}}`))))
	denied("the tombstone cannot be deleted", as(initiator).Delete(ctx, mdGrant.DeepCopy()))
	copied := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: mdGrant.Name + "-replay", Namespace: ns}, Data: mdGrant.DeepCopy().Data}
	delete(copied.Data, "claim")
	delete(copied.Data, noreplacement.GrantRevokedKey)
	denied("an approver cannot replay the grant under another name", as(approver).Create(ctx, copied))
	siblingGrant, err := reader.GrantFor(ctx, siblingNamespace, "sibling-cluster", noreplacement.TargetMachineDeployment, string(d.GetUID()), "", time.Now())
	must(err)
	if siblingGrant == nil || !siblingGrant.Claimed {
		t.Fatal("revocation leaked to the sibling grant")
	}
	audit, err := os.ReadFile(auditFile)
	must(err)
	assertGrantRevocationAudit(t, audit, ns, mdGrant)
}

func assertGrantRevocationAudit(t *testing.T, data []byte, namespace string, grant *corev1.ConfigMap) {
	t.Helper()
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var event struct {
			Stage     string
			Verb      string
			ObjectRef struct {
				Namespace string
				Name      string
			}
			ImpersonatedUser struct{ Username string }
			ResponseStatus   struct{ Code int }
			Annotations      map[string]string
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Stage != "ResponseComplete" || event.Verb != "patch" || event.ResponseStatus.Code != 200 ||
			event.ObjectRef.Namespace != namespace || event.ObjectRef.Name != grant.Name || event.ImpersonatedUser.Username != initiator {
			continue
		}
		for key, value := range event.Annotations {
			if strings.HasSuffix(key, "/upgrade-grant-revoked") && value == string(grant.UID) {
				return
			}
		}
	}
	t.Fatal("no successful API audit event binds the revocation to the initiator and exact grant UID")
}
