// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package admissiontest_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"path/filepath"
	"strings"
	"testing"
	"time"

	byoh "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	guard "github.com/openkubes/ok-baremetal-byoh/internal/safety/noreplacement"
	"github.com/openkubes/ok-baremetal-byoh/test/utils/crds"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	certutil "k8s.io/client-go/util/cert"
	bootapi "sigs.k8s.io/cluster-api/api/bootstrap/kubeadm/v1beta2"
	capi "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/bootstrap/kubeadm/pkg/locking"
	cabpk "sigs.k8s.io/cluster-api/bootstrap/kubeadm/reconcilers/kubeadmconfig"
	"sigs.k8s.io/cluster-api/controllers/clustercache"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

// TestScaleJoinAdmissionChain uses the production Guard handlers and webhook
// manifest against disposable API storage. CABPK itself generates the discovery
// fields and publishes bootstrap data. The host and remaining controller writes are fixtures.
func TestScaleJoinAdmissionChain(t *testing.T) {
	for _, reject := range []bool{false, true} {
		name := "native-discovery"
		if reject {
			name = "fenced-before-native-discovery"
		}
		t.Run(name, func(t *testing.T) { testScaleJoinAdmissionChain(t, reject) })
	}
}

func testScaleJoinAdmissionChain(t *testing.T, reject bool) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	core, err := crds.ClusterAPICoreDir()
	check(err)
	bootstrap, err := crds.ClusterAPIKubeadmBootstrapDir()
	check(err)
	config := filepath.Join("..", "..", "..", "..", "config")
	env := &envtest.Environment{CRDDirectoryPaths: []string{core, bootstrap, filepath.Join(config, "crd", "bases")},
		ErrorIfCRDPathMissing: true, WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join(config, "inplace", "base", "webhooks.yaml")},
		}}
	env.ControlPlane.GetAPIServer().Configure().Set("enable-bootstrap-token-auth", "true")
	cfg, err := env.Start()
	check(err)
	t.Cleanup(func() { check(env.Stop()) })
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, rbacv1.AddToScheme, byoh.AddToScheme, capi.AddToScheme, bootapi.AddToScheme} {
		check(add(scheme))
	}
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	check(err)
	actor := func(user string) client.Client {
		config := rest.CopyConfig(cfg)
		groups := []string{"system:masters"}
		if user == "system:serviceaccount:guard:guard" {
			groups = []string{"system:serviceaccounts", "system:serviceaccounts:guard", "system:authenticated"}
		}
		config.Impersonate = rest.ImpersonationConfig{UserName: user, Groups: groups}
		c, clientErr := client.New(config, client.Options{Scheme: scheme})
		check(clientErr)
		return c
	}
	const (
		ns          = "scale-join"
		sys         = "okx-lifecycle-system"
		native      = "system:serviceaccount:capi-system:capi-manager"
		provider    = "system:serviceaccount:byoh-system:byoh-controller-manager"
		claimSA     = "system:serviceaccount:guard:guard"
		bootstrapSA = "system:serviceaccount:capi-kubeadm-bootstrap-system:capi-kubeadm-bootstrap-manager"
	)
	generation, run, plan := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 64)
	create := func(o client.Object) { t.Helper(); check(admin.Create(ctx, o)) }
	workNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: map[string]string{byoh.PlacementMode: "true"}}}
	create(workNS)
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: sys}})
	mgmt := &corev1.Namespace{}
	check(admin.Get(ctx, client.ObjectKey{Name: "kube-system"}, mgmt))
	meta := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: ns} }
	cluster := &capi.Cluster{ObjectMeta: meta("join"), Spec: capi.ClusterSpec{
		ControlPlaneEndpoint: capi.APIEndpoint{Host: "192.0.2.17", Port: 6443},
		Topology: capi.Topology{Version: "v1.36.6", ClassRef: capi.ClusterClassRef{Name: "c"},
			Workers: capi.WorkersTopology{MachineDeployments: []capi.MachineDeploymentTopology{{Name: "w", Class: "worker", Replicas: ptr(int32(2))}}}},
	}}
	cluster.Labels = map[string]string{"ok-lab.kubernauts.io/provision-run": generation}
	create(cluster)
	cluster.Status.Initialization.InfrastructureProvisioned = ptr(true)
	cluster.Status.Conditions = []metav1.Condition{{Type: capi.ClusterControlPlaneInitializedCondition, Status: metav1.ConditionTrue,
		Reason: "FixtureInitialized", LastTransitionTime: metav1.Now()}}
	check(admin.Status().Update(ctx, cluster))
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	cert, err := certutil.NewSelfSignedCACert(certutil.Config{CommonName: "isolated workload CA"}, key)
	check(err)
	keyRaw, err := x509.MarshalPKCS8PrivateKey(key)
	check(err)
	caPin := sha256.Sum256(cert.RawSubjectPublicKeyInfo)
	create(&corev1.Secret{ObjectMeta: meta(cluster.Name + "-ca"), Data: map[string][]byte{
		"tls.crt": pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}),
		"tls.key": pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyRaw}),
	}})

	owner := func(o client.Object, kind string, controller bool) []metav1.OwnerReference {
		ref := metav1.OwnerReference{Kind: kind, Name: o.GetName(), UID: o.GetUID(), APIVersion: capi.GroupVersion.String()}
		if controller {
			ref.Controller, ref.BlockOwnerDeletion = ptr(true), ptr(true)
		}
		return []metav1.OwnerReference{ref}
	}
	bootstrapRef := capi.ContractVersionedObjectReference{APIGroup: "bootstrap.cluster.x-k8s.io", Kind: "KubeadmConfigTemplate", Name: "boot"}
	infraRef := capi.ContractVersionedObjectReference{APIGroup: byoh.GroupVersion.Group, Kind: "ByoMachineTemplate", Name: "infra"}
	machineSpec := capi.MachineSpec{ClusterName: cluster.Name, Version: "v1.36.6", Bootstrap: capi.Bootstrap{ConfigRef: bootstrapRef}, InfrastructureRef: infraRef}
	labels := map[string]string{"pool": "workers"}
	template := capi.MachineTemplateSpec{ObjectMeta: capi.ObjectMeta{Labels: labels}, Spec: machineSpec}
	selector := metav1.LabelSelector{MatchLabels: labels}
	md := &capi.MachineDeployment{ObjectMeta: meta("deployment"), Spec: capi.MachineDeploymentSpec{
		ClusterName: cluster.Name, Replicas: ptr(int32(1)), Template: template, Selector: selector,
	}}
	md.OwnerReferences = owner(cluster, "Cluster", false)
	md.Labels = map[string]string{capi.ClusterTopologyMachineDeploymentNameLabel: "w"}
	create(md)
	ms := &capi.MachineSet{ObjectMeta: meta("set"), Spec: capi.MachineSetSpec{
		ClusterName: cluster.Name, Replicas: ptr(int32(1)), Template: template, Selector: selector,
	}}
	ms.OwnerReferences = owner(md, "MachineDeployment", true)
	create(ms)
	machineSpec.Bootstrap.ConfigRef.Name, machineSpec.Bootstrap.ConfigRef.Kind = "worker", "KubeadmConfig"
	machineSpec.InfrastructureRef.Name, machineSpec.InfrastructureRef.Kind = "worker", "ByoMachine"
	original := &capi.Machine{ObjectMeta: meta("original"), Spec: machineSpec}
	original.OwnerReferences = owner(ms, "MachineSet", true)
	create(original)
	original.Status.NodeRef.Name = "original-node"
	original.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "FixtureReady",
		ObservedGeneration: original.Generation, LastTransitionTime: metav1.Now()}}
	check(admin.Status().Update(ctx, original))
	originalUID := original.UID
	host := &byoh.ByoHost{ObjectMeta: meta("spare")}
	host.Labels = map[string]string{byoh.PlacementRole: "worker", byoh.PlacementGeneration: generation}
	create(host)
	placement, err := json.Marshal(byoh.Placement{HostUID: string(host.UID), NamespaceUID: string(workNS.UID),
		ClusterUID: string(cluster.UID), Role: "worker", Generation: generation})
	check(err)
	host.Annotations = map[string]string{byoh.PlacementAuthorization: string(placement)}
	check(admin.Update(ctx, host))
	slot := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "lifecycle-operation", Namespace: sys},
		Data: map[string]string{"phase": "active", "operation": "protected-scale", "runID": run,
			"managementUID": string(mgmt.UID), "planSHA256": plan}}
	create(slot)
	catalog := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "reservation-authority", Namespace: sys},
		Immutable: ptr(true), Data: map[string]string{"managementUID": string(mgmt.UID), "authoritySHA256": plan}}
	create(catalog)
	assetName := sha256.Sum256([]byte("fixture"))
	reservation := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "asset-" + hex.EncodeToString(assetName[:]), Namespace: sys},
		Immutable: ptr(true), Data: map[string]string{"managementUID": string(mgmt.UID), "namespaceUID": string(workNS.UID),
			"clusterUID": string(cluster.UID), "authorityUID": string(catalog.UID), "authoritySHA256": plan, "assetID": "fixture",
			"assetBinding": `{"machineID":"` + generation + `","sshFingerprint":"SHA256:` + strings.Repeat("a", 43) + `"}`}}
	create(reservation)
	raw, err := json.Marshal(guard.ScaleOutGrant{PlanSHA256: plan, OperationID: run, ManagementUID: mgmt.UID, NamespaceUID: workNS.UID,
		ClusterUID: cluster.UID, DeploymentUID: md.UID, SetUID: ms.UID, SlotUID: slot.UID, ReservationUID: reservation.UID,
		HostName: host.Name, HostUID: host.UID, Generation: generation, Current: 1, Target: 2, BaselineMachines: []types.UID{original.UID},
		NotBefore: time.Now().UTC().Add(-time.Minute), NotAfter: time.Now().UTC().Add(time.Minute * 5)})
	check(err)
	grant := &corev1.ConfigMap{ObjectMeta: meta("okx-grant-scale-" + run), Data: map[string]string{guard.ScaleOutGrantKey: string(raw)}}
	grant.Labels = map[string]string{guard.GrantLabel: "true"}
	create(grant)
	role := &rbacv1.Role{ObjectMeta: meta("single-claim"), Rules: []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: []string{"patch"}, ResourceNames: []string{grant.Name},
	}}}
	create(role)
	claimBinding := &rbacv1.RoleBinding{ObjectMeta: meta("single-claim"),
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
		Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "guard", Name: "guard"}}}
	create(claimBinding)
	installerRef := corev1.ObjectReference{APIVersion: byoh.GroupVersion.String(), Kind: "K8sInstallerConfigTemplate", Namespace: ns, Name: "install"}
	infraSpec := byoh.ByoMachineSpec{InstallerRef: &installerRef, Selector: &metav1.LabelSelector{
		MatchLabels: map[string]string{byoh.PlacementGeneration: generation, byoh.PlacementRole: "worker"},
	}}
	create(&byoh.ByoMachineTemplate{ObjectMeta: meta("infra"), Spec: byoh.ByoMachineTemplateSpec{
		Template: byoh.ByoMachineTemplateResource{Spec: infraSpec},
	}})
	object := func(api, kind, name string, spec map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": api, "kind": kind,
			"metadata": map[string]any{"name": name, "namespace": ns}, "spec": spec}}
	}
	const bootAPI = "bootstrap.cluster.x-k8s.io/v1beta2"
	bootSpec := map[string]any{"postKubeadmCommands": []any{"echo fixture"}}
	create(object(bootAPI, "KubeadmConfigTemplate", "boot", map[string]any{"template": map[string]any{"spec": bootSpec}}))
	installSpec := map[string]any{"containerdVersion": "2.4.2"}
	create(object(byoh.GroupVersion.String(), "K8sInstallerConfigTemplate", "install",
		map[string]any{"template": map[string]any{"spec": installSpec}}))
	siblingNS := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "sibling"}}
	create(siblingNS)
	sibling := &capi.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: siblingNS.Name, Name: "sibling"},
		Spec: capi.ClusterSpec{Paused: ptr(false)}}
	create(sibling)
	siblingMachine := &capi.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: siblingNS.Name, Name: "sibling-worker"}, Spec: machineSpec}
	siblingMachine.Spec.ClusterName = sibling.Name
	create(siblingMachine)
	siblingUID := siblingMachine.UID
	lookup := guard.KubernetesClusterLookup(admin)
	regs := map[string]guard.NamespaceRegistration{
		ns:             {Protected: true, ClusterName: cluster.Name, ClusterUID: string(cluster.UID)},
		siblingNS.Name: {Protected: true, ClusterName: sibling.Name, ClusterUID: string(sibling.UID)},
	}
	reads := guard.KubernetesGrantReader{Reader: admin}
	resolver := guard.TargetResolver{Reader: admin}
	handlers := guard.InPlaceGuards{
		Machine:    guard.NewMachineAdmissionHandler(regs, lookup).WithGrantReader(reads).WithResolver(resolver),
		MachineSet: guard.NewMachineSetAdmissionHandler(regs, lookup, reads),
		ByoMachine: guard.NewByoMachineAdmissionHandler(regs, lookup, reads, resolver),
		Intent:     guard.NewIntentAdmissionHandler(regs, lookup, reads),
		Grant:      guard.NewGrantConfigMapAdmissionHandler(guard.GuardActors{}),
		Namespace:  guard.NewNamespaceAdmissionHandler(regs),
	}
	check(handlers.SetProtectedScale(admin, actor(claimSA), native, provider, bootstrapSA, claimSA))
	opts := &env.WebhookInstallOptions
	server := webhook.NewServer(webhook.Options{Host: opts.LocalServingHost, Port: opts.LocalServingPort, CertDir: opts.LocalServingCertDir})
	server.Register(guard.MachineAdmissionPath, &webhook.Admission{Handler: handlers.Machine})
	server.Register(guard.MachineSetAdmissionPath, &webhook.Admission{Handler: handlers.MachineSet})
	server.Register(guard.ByoMachineAdmissionPath, &webhook.Admission{Handler: handlers.ByoMachine})
	server.Register(guard.IntentAdmissionPath, &webhook.Admission{Handler: handlers.Intent})
	server.Register(guard.GrantConfigMapAdmissionPath, &webhook.Admission{Handler: handlers.Grant})
	server.Register(guard.NamespaceAdmissionPath, &webhook.Admission{Handler: handlers.Namespace})
	done := make(chan error, 1)
	go func() { done <- server.Start(ctx) }()
	for server.StartedChecker()(nil) != nil {
		select {
		case serveErr := <-done:
			t.Fatalf("webhook stopped: %v", serveErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	workNS.Labels[guard.ProtectedNamespaceLabel] = "true"
	check(admin.Update(ctx, workNS))
	siblingNS.Labels = map[string]string{guard.ProtectedNamespaceLabel: "true"}
	check(admin.Update(ctx, siblingNS))

	capiClient, byohClient := actor(native), actor(provider)
	*md.Spec.Replicas = 2
	check(capiClient.Update(ctx, md))
	*ms.Spec.Replicas = 2
	check(capiClient.Update(ctx, ms))
	apply := func(o client.Object, options ...client.PatchOption) error {
		t.Helper()
		raw, marshalErr := json.Marshal(o)
		check(marshalErr)
		return capiClient.Patch(ctx, o, client.RawPatch(types.ApplyPatchType, raw),
			append([]client.PatchOption{client.FieldOwner("capi-machineset"), client.ForceOwnership}, options...)...)
	}
	setClone := func(o client.Object, template string, kind string) {
		o.SetOwnerReferences(owner(ms, "MachineSet", false))
		o.SetLabels(map[string]string{capi.ClusterNameLabel: cluster.Name})
		o.SetAnnotations(map[string]string{capi.TemplateClonedFromNameAnnotation: template,
			"cluster.x-k8s.io/cloned-from-groupkind": kind})
	}
	boot := object(bootAPI, "KubeadmConfig", "worker", bootSpec)
	setClone(boot, "boot", "KubeadmConfigTemplate.bootstrap.cluster.x-k8s.io")
	check(apply(boot))
	bm := &byoh.ByoMachine{ObjectMeta: meta("worker"), Spec: infraSpec,
		TypeMeta: metav1.TypeMeta{APIVersion: byoh.GroupVersion.String(), Kind: "ByoMachine"}}
	setClone(bm, "infra", "ByoMachineTemplate."+byoh.GroupVersion.Group)
	check(apply(bm))
	worker := &capi.Machine{ObjectMeta: meta("worker"), Spec: machineSpec,
		TypeMeta: metav1.TypeMeta{APIVersion: capi.GroupVersion.String(), Kind: "Machine"}}
	worker.OwnerReferences = owner(ms, "MachineSet", true)
	check(apply(worker.DeepCopy(), client.DryRunAll))
	check(admin.Get(ctx, client.ObjectKeyFromObject(grant), grant))
	if grant.Data[guard.GrantClaimKey] != "" {
		t.Fatal("SSA dry run consumed the claim")
	}
	check(apply(worker))
	check(admin.Get(ctx, client.ObjectKeyFromObject(grant), grant))
	if grant.Data[guard.GrantClaimKey] == "" {
		t.Fatal("Machine CREATE did not consume the admission claim")
	}
	deny := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "denied the request") {
			t.Fatalf("expected Guard denial, got %v", err)
		}
	}
	deny(capiClient.Delete(ctx, original))
	deny(capiClient.Delete(ctx, siblingMachine))
	deny(capiClient.Delete(ctx, boot))
	deny(capiClient.Delete(ctx, bm))
	boot.SetOwnerReferences(owner(worker, "Machine", true))
	bm.OwnerReferences = owner(worker, "Machine", true)
	check(capiClient.Update(ctx, boot))
	check(capiClient.Update(ctx, bm))
	bootstrapClient := actor(bootstrapSA)
	reconciler := cabpk.Reconciler{Client: bootstrapClient, SecretCachingClient: bootstrapClient, APIReader: bootstrapClient,
		ClusterCache:    clustercache.NewFakeClusterCache(admin, client.ObjectKeyFromObject(cluster)),
		KubeadmInitLock: locking.NewControlPlaneInitMutex(bootstrapClient), TokenTTL: cabpk.DefaultTokenTTL}
	// Cluster API v1.15 reconcilers record their writes on the controller that SetupWithManager builds. The manager is
	// never started: Reconcile is still called directly, with the bootstrap identity's client set above.
	mgr, mgrErr := ctrl.NewManager(cfg, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0"})
	check(mgrErr)
	check(reconciler.SetupWithManager(ctx, mgr, controller.Options{SkipNameValidation: ptr(true)}))
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(boot)}
	// Native reconciliation initializes the Paused condition before generating data.
	_, err = reconciler.Reconcile(ctx, request)
	check(err)
	if reject {
		slot.Data["phase"] = "indeterminate"
		check(admin.Update(ctx, slot))
	}
	_, err = reconciler.Reconcile(ctx, request)
	if reject {
		deny(err)
	} else {
		check(err)
		// Cluster API v1.15 persists the discovery fields in their own patch and writes bootstrap data on the next
		// reconcile.
		_, dataErr := reconciler.Reconcile(ctx, request)
		check(dataErr)
	}
	check(admin.Get(ctx, request.NamespacedName, boot))
	discovery, _, err := unstructured.NestedMap(boot.Object, "spec", "joinConfiguration", "discovery", "bootstrapToken")
	check(err)
	published, _, err := unstructured.NestedString(boot.Object, "status", "dataSecretName")
	check(err)
	data := &corev1.Secret{}
	dataErr := admin.Get(ctx, request.NamespacedName, data)
	if reject {
		// Cluster API v1.15 patches the discovery fields before it writes bootstrap data: the denied patch leaves none.
		if !apierrors.IsNotFound(dataErr) {
			t.Fatalf("a denied discovery left CABPK bootstrap data: %v", dataErr)
		}
	} else {
		check(dataErr)
		if len(data.OwnerReferences) != 1 || data.OwnerReferences[0].UID != boot.GetUID() {
			t.Fatal("CABPK data Secret is outside the original clone")
		}
	}
	tokens := &corev1.SecretList{}
	check(admin.List(ctx, tokens, client.InNamespace("kube-system")))
	var minted *corev1.Secret
	for i := range tokens.Items {
		if tokens.Items[i].Type == "bootstrap.kubernetes.io/token" {
			if minted != nil {
				t.Fatal("isolated reconciler minted more than one token")
			}
			minted = &tokens.Items[i]
		}
	}
	if minted == nil {
		t.Fatal("actual CABPK did not mint a workload bootstrap credential")
	}
	token := string(minted.Data["token-id"]) + "." + string(minted.Data["token-secret"])
	if reject {
		if len(discovery) != 0 || published != "" {
			t.Fatal("a denied discovery became usable through bootstrap status")
		}
		verifyBootstrapTokenCleanup(t, ctx, cfg, admin, minted, token)
		return
	}
	if published != "worker" || discovery["apiServerEndpoint"] != cluster.Spec.ControlPlaneEndpoint.String() ||
		discovery["token"] != token || !strings.Contains(string(data.Data["value"]), hex.EncodeToString(caPin[:])) {
		t.Fatal("CABPK did not persist the verified discovery or data reference")
	}
	worker.Spec.Bootstrap.DataSecretName = ptr("worker")
	check(capiClient.Update(ctx, worker))
	host.Spec.ByoMachineRef = &byoh.ByoMachineReference{Name: bm.Name, UID: bm.UID}
	host.Spec.BootstrapSecret = &corev1.ObjectReference{Kind: "Secret", Namespace: ns, Name: "worker"}
	deny(capiClient.Update(ctx, host.DeepCopy()))
	check(byohClient.Update(ctx, host))
	installer := object(byoh.GroupVersion.String(), "K8sInstallerConfig", worker.Name, installSpec)
	installer.SetLabels(map[string]string{capi.ClusterNameLabel: cluster.Name})
	installer.SetAnnotations(map[string]string{byoh.K8sVersionAnnotation: worker.Spec.Version})
	installer.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: byoh.GroupVersion.String(), Kind: "ByoMachine", Name: bm.Name,
		UID: bm.UID, Controller: ptr(true), BlockOwnerDeletion: ptr(true)}})
	check(byohClient.Create(ctx, installer))
	installer.SetFinalizers([]string{byoh.K8sInstallerConfigFinalizer})
	check(byohClient.Update(ctx, installer))
	check(unstructured.SetNestedField(installer.Object, true, "status", "ready"))
	check(unstructured.SetNestedField(installer.Object, map[string]any{"kind": "Secret", "namespace": ns, "name": worker.Name + "-installation"},
		"status", "installationSecret"))
	check(byohClient.Status().Update(ctx, installer))
	host.Spec.InstallationSecret = &corev1.ObjectReference{Kind: "Secret", Namespace: ns, Name: "wrong"}
	deny(byohClient.Update(ctx, host.DeepCopy()))
	host.Spec.InstallationSecret.Name = worker.Name + "-installation"
	check(byohClient.Update(ctx, host))
	bm.Spec.ProviderID = "byoh://spare/id"
	bm.Finalizers = []string{byoh.MachineFinalizer}
	check(byohClient.Update(ctx, bm))
	worker.Spec.ProviderID = bm.Spec.ProviderID
	check(capiClient.Update(ctx, worker))
	check(admin.Get(ctx, client.ObjectKeyFromObject(original), original))
	check(admin.Get(ctx, client.ObjectKeyFromObject(siblingMachine), siblingMachine))
	if original.UID != originalUID || siblingMachine.UID != siblingUID {
		t.Fatal("baseline or sibling identity changed")
	}
	worker.Status.NodeRef.Name = "isolated-node"
	check(admin.Status().Update(ctx, worker))
	verifyBootstrapTokenCleanup(t, ctx, cfg, admin, minted, token)
	_, err = reconciler.Reconcile(ctx, request)
	check(err)
	if err := admin.Get(ctx, client.ObjectKeyFromObject(minted), &corev1.Secret{}); !apierrors.IsNotFound(err) {
		t.Fatalf("CABPK recreated the token after the NodeRef appeared: %v", err)
	}
	slot.Data = map[string]string{"phase": "idle", "managementUID": string(mgmt.UID)}
	check(admin.Update(ctx, slot))
	check(admin.Delete(ctx, claimBinding))
	check(admin.Delete(ctx, role))
	check(admin.Get(ctx, client.ObjectKeyFromObject(grant), grant))
	for {
		err := actor(claimSA).Patch(ctx, grant.DeepCopy(), client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"annotations":{"late":"write"}}}`)))
		if apierrors.IsForbidden(err) && strings.Contains(err.Error(), "cannot patch resource") {
			break
		}
		if err == nil || !strings.Contains(err.Error(), "denied the request") {
			t.Fatalf("unexpected claim-writer access after closure: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the claim writer still has effective API authorization: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
	}
	rebind := host.DeepCopy()
	rebind.Spec.ByoMachineRef = nil
	deny(byohClient.Update(ctx, rebind))
	deny(capiClient.Delete(ctx, siblingMachine))
}

// The fixture is the only token issuer in its isolated workload namespace.
// Production cannot infer token ownership from a cluster-wide listing.
func verifyBootstrapTokenCleanup(t *testing.T, ctx context.Context, cfg *rest.Config, admin client.Client, tokenSecret *corev1.Secret, token string) {
	t.Helper()
	tokenConfig := rest.AnonymousClientConfig(cfg)
	tokenConfig.BearerToken = token
	tokenClient, err := client.New(tokenConfig, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	probe := func() error { return tokenClient.Get(ctx, client.ObjectKey{Name: "kube-system"}, &corev1.Namespace{}) }
	deadline, err := time.Parse(time.RFC3339, string(tokenSecret.Data["expiration"]))
	if err != nil || !time.Now().Before(deadline) {
		t.Fatal("CABPK test token did not have a future expiration")
	}
	for err := probe(); !apierrors.IsForbidden(err); err = probe() {
		if err != nil && !apierrors.IsUnauthorized(err) {
			t.Fatalf("unexpected token authentication result: %v", err)
		}
		if err := waitBootstrapCache(ctx); err != nil {
			t.Fatal("issued bootstrap token never authenticated")
		}
	}
	uid, rv := tokenSecret.UID, tokenSecret.ResourceVersion
	if err := admin.Delete(ctx, tokenSecret, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil {
		t.Fatal(err)
	}
	for err := probe(); !apierrors.IsUnauthorized(err); err = probe() {
		if err != nil && !apierrors.IsForbidden(err) {
			t.Fatalf("unexpected token revocation result: %v", err)
		}
		if err := waitBootstrapCache(ctx); err != nil {
			t.Fatal("revoked bootstrap token did not return HTTP 401")
		}
	}
	if !time.Now().Before(deadline) {
		t.Fatal("bootstrap authentication denial was observed after expiry")
	}
}

func waitBootstrapCache(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(100 * time.Millisecond):
		return nil
	}
}
