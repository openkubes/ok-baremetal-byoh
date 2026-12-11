// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package admissiontest_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	noreplacement "github.com/openkubes/ok-baremetal-byoh/internal/safety/noreplacement"
	"github.com/openkubes/ok-baremetal-byoh/test/utils/crds"
)

// Exercise the API-server path used by the MachineSet reconciler: SSA to a
// missing name. Capture the request at validation, before storage.
func TestScaleOutMachineAdmissionIdentity(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	core, err := crds.ClusterAPICoreDir()
	check(err)
	webhooks := filepath.Join("..", "..", "..", "..", "config", "inplace", "base", "webhooks.yaml")
	env := &envtest.Environment{
		CRDDirectoryPaths: []string{core}, ErrorIfCRDPathMissing: true,
		WebhookInstallOptions: envtest.WebhookInstallOptions{Paths: []string{webhooks}},
	}
	cfg, err := env.Start()
	check(err)
	t.Cleanup(func() { check(env.Stop()) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	scheme := runtime.NewScheme()
	check(clusterv1.AddToScheme(scheme))
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	check(err)
	opts := &env.WebhookInstallOptions
	server := webhook.NewServer(webhook.Options{Host: opts.LocalServingHost, Port: opts.LocalServingPort, CertDir: opts.LocalServingCertDir})
	requests := make(chan admission.Request, 8)
	server.Register(noreplacement.NamespaceAdmissionPath, &webhook.Admission{Handler: noreplacement.NewNamespaceAdmissionHandler(map[string]noreplacement.NamespaceRegistration{"default": {Protected: true}})})
	server.Register(noreplacement.MachineAdmissionPath, &webhook.Admission{Handler: admission.HandlerFunc(
		func(_ context.Context, req admission.Request) admission.Response {
			requests <- req
			if req.Name == "worker-denied" {
				return admission.Denied("test denial after observing CREATE identity")
			}
			return admission.Allowed("test observation")
		},
	)})
	done := make(chan error, 1)
	go func() { done <- server.Start(ctx) }()
	for server.StartedChecker()(nil) != nil {
		select {
		case err := <-done:
			t.Fatalf("webhook stopped: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	// The disposable default namespace can be labelled without involving the
	// production namespace or registry handlers.
	check(c.Patch(ctx, &metav1.PartialObjectMetadata{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
	}, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+noreplacement.ProtectedNamespaceLabel+`":"true"}}}`))))

	machine := func(name string) *clusterv1.Machine {
		return &clusterv1.Machine{
			TypeMeta:   metav1.TypeMeta{APIVersion: clusterv1.GroupVersion.String(), Kind: "Machine"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Spec: clusterv1.MachineSpec{
				ClusterName:       "test",
				Bootstrap:         clusterv1.Bootstrap{DataSecretName: ptr("placeholder")},
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: byoMachineGVK.Group, Kind: byoMachineGVK.Kind, Name: name},
			},
		}
	}
	seen := map[types.UID]bool{}
	seenMachines := map[types.UID]bool{}
	apply := func(name string, dryRun, deny bool) types.UID {
		t.Helper()
		m := machine(name)
		raw, err := json.Marshal(m)
		check(err)
		opts := []client.PatchOption{client.FieldOwner("capi-machineset"), client.ForceOwnership}
		if dryRun {
			opts = append(opts, client.DryRunAll)
		}
		err = c.Patch(ctx, m, client.RawPatch(types.ApplyPatchType, raw), opts...)
		if deny {
			if !apierrors.IsForbidden(err) {
				t.Fatalf("expected denied request, got %v", err)
			}
		} else {
			check(err)
		}

		var req admission.Request
		select {
		case req = <-requests:
		case <-ctx.Done():
			t.Fatal("no validating webhook request for SSA")
		}
		var object clusterv1.Machine
		check(json.Unmarshal(req.Object.Raw, &object))
		if req.Operation != admissionv1.Create || req.SubResource != "" || req.Name != name ||
			req.Namespace != "default" || req.UID == "" || object.UID == "" ||
			len(req.OldObject.Raw) != 0 || (req.DryRun != nil && *req.DryRun) != dryRun {
			t.Fatalf("unexpected validating CREATE identity: request=%s object=%s operation=%s", req.UID, object.UID, req.Operation)
		}
		if seen[req.UID] || seenMachines[object.UID] {
			t.Fatal("a separate attempt reused a previous admission or Machine UID")
		}
		seen[req.UID], seenMachines[object.UID] = true, true

		stored := machine(name)
		err = c.Get(ctx, client.ObjectKeyFromObject(stored), stored)
		if dryRun || deny {
			if !apierrors.IsNotFound(err) {
				t.Fatalf("an unpersisted Machine exists or its absence could not be proved: %v", err)
			}
		} else {
			check(err)
			if stored.UID != object.UID || m.UID != object.UID {
				t.Fatal("API response or stored Machine UID differs from the admitted UID")
			}
		}
		t.Logf("SSA name=%s dry-run=%t denied=%t admissionUID=%s machineUID=%s", name, dryRun, deny, req.UID, object.UID)
		return object.UID
	}
	apply("worker-approved", true, false)
	apply("worker-approved", false, false)
	apply("worker-denied", false, true)
	apply("worker-denied", false, true)
}
