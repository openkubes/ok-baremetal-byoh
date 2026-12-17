// Copyright 2026 The Cluster API Provider BringYourOwnHost Authors.
// SPDX-License-Identifier: Apache-2.0

package reconciler

import (
	"context"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	infrav1 "github.com/openkubes/ok-baremetal-byoh/apis/infrastructure/v1beta1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clusterv1beta1 "sigs.k8s.io/cluster-api/api/core/v1beta1"
	v1beta1conditions "sigs.k8s.io/cluster-api/util/deprecated/v1beta1/conditions"
)

func reconcileAdoptedNode(ctx context.Context, host *infrav1.ByoHost) error {
	err := verifyLocalAdoptedNode(ctx, host)
	if err != nil {
		v1beta1conditions.MarkFalse(host, infrav1.K8sNodeBootstrapSucceeded, infrav1.ExistingNodeIdentityUnverifiedReason,
			clusterv1beta1.ConditionSeverityError, "%v", err)
		return err
	}
	v1beta1conditions.Set(host, &clusterv1beta1.Condition{
		Type: infrav1.K8sNodeBootstrapSucceeded, Status: corev1.ConditionTrue, Reason: "ExistingNodeVerified",
		Message: "the original Kubernetes Node was verified with the local kubelet credential",
	})
	return nil
}

func verifyLocalAdoptedNode(ctx context.Context, host *infrav1.ByoHost) error {
	a, err := infrav1.ReadAdoptedHostIdentity(host)
	if err != nil {
		return err
	}
	if a == nil {
		return errors.New("the running host lacks its existing-Node approval")
	}
	machineID, err := os.ReadFile("/etc/machine-id")
	if err != nil {
		return errors.New("the local machine identity differs from the approved workload Node")
	}
	return verifyApprovedLocalNode(a, string(machineID), func() (*corev1.Node, error) {
		config, err := localKubeletConfig()
		if err != nil {
			return nil, err
		}
		client, err := kubernetes.NewForConfig(config)
		if err != nil {
			return nil, errors.New("the authenticated local kubelet reader is unavailable")
		}
		node, err := client.CoreV1().Nodes().Get(ctx, host.Name, metav1.GetOptions{})
		if err != nil {
			return nil, errors.New("the local kubelet identity cannot read its approved workload Node")
		}
		return node, nil
	})
}

func verifyApprovedLocalNode(a *infrav1.ExistingNodePlacement, machineID string, getNode func() (*corev1.Node, error)) error {
	if strings.TrimSpace(machineID) != a.NodeMachineID {
		return errors.New("the local machine identity differs from the approved workload Node")
	}
	node, err := getNode()
	if err != nil {
		return err
	}
	if string(node.UID) != a.NodeUID || node.Spec.ProviderID != a.ProviderID || !node.DeletionTimestamp.IsZero() ||
		node.Status.NodeInfo.MachineID != a.NodeMachineID || !slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
		return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
	}) {
		return errors.New("the local kubelet did not verify the ready Node in the sealed existing attachment")
	}
	return nil
}

func localKubeletConfig() (*rest.Config, error) {
	const invalid = "the local kubelet kubeconfig must use its pinned TLS server and native client certificate"
	kubeconfig, err := clientcmd.LoadFromFile("/etc/kubernetes/kubelet.conf")
	if err != nil || len(kubeconfig.Clusters) != 1 || len(kubeconfig.AuthInfos) != 1 || len(kubeconfig.Contexts) != 1 {
		return nil, errors.New(invalid)
	}
	selected := kubeconfig.Contexts[kubeconfig.CurrentContext]
	if selected == nil {
		return nil, errors.New(invalid)
	}
	cluster, user := kubeconfig.Clusters[selected.Cluster], kubeconfig.AuthInfos[selected.AuthInfo]
	if cluster == nil || user == nil || cluster.InsecureSkipTLSVerify || cluster.ProxyURL != "" ||
		(len(cluster.CertificateAuthorityData) == 0 && cluster.CertificateAuthority == "") || user.Exec != nil ||
		user.AuthProvider != nil || user.Token != "" || user.TokenFile != "" || user.Username != "" ||
		user.Password != "" || user.Impersonate != "" || user.ImpersonateUID != "" ||
		len(user.ImpersonateGroups) != 0 || len(user.ImpersonateUserExtra) != 0 ||
		(len(user.ClientCertificateData) == 0 && user.ClientCertificate == "") || (len(user.ClientKeyData) == 0 && user.ClientKey == "") {
		return nil, errors.New(invalid)
	}
	endpoint, err := url.Parse(cluster.Server)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.Path != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" {
		return nil, errors.New(invalid)
	}
	config, err := clientcmd.NewNonInteractiveClientConfig(*kubeconfig, kubeconfig.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, errors.New(invalid)
	}
	config.Timeout = 5 * time.Second
	return config, nil
}
