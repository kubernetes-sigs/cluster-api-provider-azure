//go:build e2e
// +build e2e

/*
Copyright 2021 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	clusterctlv1 "sigs.k8s.io/cluster-api/cmd/clusterctl/api/v1alpha3"
	capi_e2e "sigs.k8s.io/cluster-api/test/e2e"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/cluster-api/util/annotations"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/util/aso"
)

// SelfHostedSpecInput is the input for SelfHostedSpec.
type SelfHostedSpecInput struct {
	E2EConfig             *clusterctl.E2EConfig
	ClusterctlConfigPath  string
	BootstrapClusterProxy framework.ClusterProxy
	ArtifactFolder        string
	SkipCleanup           bool
	ControlPlaneWaiters   clusterctl.ControlPlaneWaiters
}

// SelfHostedSpec implements a test that verifies Cluster API creating a cluster, pivoting to a self-hosted cluster.
func SelfHostedSpec(ctx context.Context, inputGetter func() SelfHostedSpecInput) {
	var (
		specName         = "self-hosted"
		input            SelfHostedSpecInput
		namespace        *corev1.Namespace
		cancelWatches    context.CancelFunc
		clusterResources *clusterctl.ApplyClusterTemplateAndWaitResult

		selfHostedClusterProxy  framework.ClusterProxy
		selfHostedNamespace     *corev1.Namespace
		selfHostedCancelWatches context.CancelFunc
		selfHostedCluster       *clusterv1.Cluster
	)

	BeforeEach(func() {
		Expect(ctx).NotTo(BeNil(), "ctx is required for %s spec", specName)
		input = inputGetter()
		Expect(input.E2EConfig).NotTo(BeNil(), "Invalid argument. input.E2EConfig can't be nil when calling %s spec", specName)
		Expect(input.ClusterctlConfigPath).To(BeAnExistingFile(), "Invalid argument. input.ClusterctlConfigPath must be an existing file when calling %s spec", specName)
		Expect(input.BootstrapClusterProxy).NotTo(BeNil(), "Invalid argument. input.BootstrapClusterProxy can't be nil when calling %s spec", specName)
		Expect(os.MkdirAll(input.ArtifactFolder, 0o750)).To(Succeed(), "Invalid argument. input.ArtifactFolder can't be created for %s spec", specName)
		Expect(input.E2EConfig.Variables).To(HaveKey(capi_e2e.KubernetesVersion))

		// Setup a Namespace where to host objects for this spec and create a watcher for the namespace events.
		var err error
		namespace, cancelWatches, err = setupSpecNamespace(ctx, specName, input.BootstrapClusterProxy, input.ArtifactFolder)
		Expect(err).NotTo(HaveOccurred())
		clusterResources = new(clusterctl.ApplyClusterTemplateAndWaitResult)

		identityName := input.E2EConfig.MustGetVariable(ClusterIdentityName)
		Expect(os.Setenv(ClusterIdentityName, identityName)).To(Succeed())
		Expect(os.Setenv(ClusterIdentityNamespace, namespace.Name)).To(Succeed())
	})

	// Management clusters do not support Windows nodes because of cert manager
	// We are using the capi specs located in test/e2e/data/infrastructure-azure/v1beta1 that only have linux nodes
	// to act as the management cluster until Windows nodes are supported for management nodes
	// Tracking support for cert manager: https://github.com/jetstack/cert-manager/issues/3606
	It("Should pivot the bootstrap cluster to a self-hosted cluster", func() {
		By("Creating a workload cluster")
		clusterctl.ApplyClusterTemplateAndWait(ctx, createApplyClusterTemplateInput(
			specName,
			withFlavor("management"),
			withNamespace(namespace.Name),
			withClusterName(fmt.Sprintf("%s-%s", specName, util.RandomString(6))),
			withControlPlaneMachineCount(1),
			withWorkerMachineCount(1),
			withControlPlaneWaiters(input.ControlPlaneWaiters),
		), clusterResources)

		By("Turning the workload cluster into a management cluster")
		cluster := clusterResources.Cluster
		// Get a ClusterBroker so we can interact with the workload cluster
		selfHostedClusterProxy = input.BootstrapClusterProxy.GetWorkloadCluster(ctx, cluster.Namespace, cluster.Name)

		Byf("Creating a namespace for hosting the %s test spec", specName)
		selfHostedNamespace, selfHostedCancelWatches = framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
			Creator:   selfHostedClusterProxy.GetClient(),
			ClientSet: selfHostedClusterProxy.GetClientSet(),
			Name:      namespace.Name,
			LogFolder: filepath.Join(input.ArtifactFolder, "clusters", "bootstrap"),
		})

		By("Initializing the workload cluster")
		clusterctl.InitManagementClusterAndWatchControllerLogs(ctx, clusterctl.InitManagementClusterAndWatchControllerLogsInput{
			ClusterProxy:            selfHostedClusterProxy,
			ClusterctlConfigPath:    input.ClusterctlConfigPath,
			InfrastructureProviders: input.E2EConfig.InfrastructureProviders(),
			AddonProviders:          input.E2EConfig.AddonProviders(),
			LogFolder:               filepath.Join(input.ArtifactFolder, "clusters", cluster.Name),
		}, input.E2EConfig.GetIntervals(specName, "wait-controllers")...)

		ensureWebhooksReady(ctx, selfHostedClusterProxy.GetClient())

		By("Ensure API servers are stable before doing move")
		// Nb. This check was introduced to prevent doing move to self-hosted in an aggressive way and thus avoid flakes.
		// More specifically, we were observing the test failing to get objects from the API server during move, so we
		// are now testing the API servers are stable before starting move.
		Consistently(func() error {
			ns := &corev1.Namespace{}
			return input.BootstrapClusterProxy.GetClient().Get(ctx, client.ObjectKey{Name: kubesystem}, ns)
		}, "5s", "100ms").Should(Succeed(), "Failed to assert bootstrap API server stability")
		Consistently(func() error {
			ns := &corev1.Namespace{}
			return selfHostedClusterProxy.GetClient().Get(ctx, client.ObjectKey{Name: kubesystem}, ns)
		}, "5s", "100ms").Should(Succeed(), "Failed to assert self-hosted API server stability")

		prepareAzureClusterForMove(ctx, input.BootstrapClusterProxy.GetClient(), cluster)
		By("Moving the cluster to self hosted")
		clusterctl.Move(ctx, clusterctl.MoveInput{
			LogFolder:            filepath.Join(input.ArtifactFolder, "clusters", "bootstrap"),
			ClusterctlConfigPath: input.ClusterctlConfigPath,
			FromKubeconfigPath:   input.BootstrapClusterProxy.GetKubeconfigPath(),
			ToKubeconfigPath:     selfHostedClusterProxy.GetKubeconfigPath(),
			Namespace:            namespace.Name,
		})

		// The workload cluster is not set up for workload identity. Use UserAssignedMSI there instead.
		err := selfHostedClusterProxy.GetClient().Delete(ctx, &infrav1.AzureClusterIdentity{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace,
				Name:      e2eConfig.MustGetVariable(ClusterIdentityName),
			},
		})
		Expect(err).NotTo(HaveOccurred())
		cred, err := azidentity.NewDefaultAzureCredential(nil)
		Expect(err).NotTo(HaveOccurred())
		identityClient, err := armmsi.NewUserAssignedIdentitiesClient(getSubscriptionID(Default), cred, nil)
		Expect(err).NotTo(HaveOccurred())
		identityRG := e2eConfig.MustGetVariable(AzureIdentityResourceGroup)
		identityName := e2eConfig.MustGetVariable(AzureUserIdentity)
		identity, err := identityClient.Get(ctx, identityRG, identityName, nil)
		Expect(err).NotTo(HaveOccurred())
		err = selfHostedClusterProxy.GetClient().Create(ctx, &infrav1.AzureClusterIdentity{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: cluster.Namespace,
				Name:      e2eConfig.MustGetVariable(ClusterIdentityName),
				Labels: map[string]string{
					clusterctlv1.ClusterctlMoveHierarchyLabel: "true",
				},
			},
			Spec: infrav1.AzureClusterIdentitySpec{
				AllowedNamespaces: &infrav1.AllowedNamespaces{},
				ClientID:          *identity.Properties.ClientID,
				ResourceID:        *identity.ID,
				TenantID:          e2eConfig.MustGetVariable(AzureTenantID),
				Type:              infrav1.UserAssignedMSI,
			},
		})
		Expect(err).NotTo(HaveOccurred())

		resumeAzureClusterAfterMove(ctx, selfHostedClusterProxy.GetClient(), cluster)
		Log("Waiting for the cluster to be reconciled after moving to self hosted")
		selfHostedCluster = framework.DiscoveryAndWaitForCluster(ctx, framework.DiscoveryAndWaitForClusterInput{
			Getter:    selfHostedClusterProxy.GetClient(),
			Namespace: selfHostedNamespace.Name,
			Name:      cluster.Name,
		}, input.E2EConfig.GetIntervals(specName, "wait-cluster")...)

		controlPlane := framework.GetKubeadmControlPlaneByCluster(ctx, framework.GetKubeadmControlPlaneByClusterInput{
			Lister:      selfHostedClusterProxy.GetClient(),
			ClusterName: selfHostedCluster.Name,
			Namespace:   selfHostedCluster.Namespace,
		})
		Expect(controlPlane).NotTo(BeNil())

		By("PASSED!")
	})

	AfterEach(func() {
		if input.SkipCleanup {
			return
		}
		if selfHostedNamespace != nil {
			// Dump all Cluster API related resources to artifacts before pivoting back.
			framework.DumpAllResources(ctx, framework.DumpAllResourcesInput{
				Lister:               selfHostedClusterProxy.GetClient(),
				KubeConfigPath:       selfHostedClusterProxy.GetKubeconfigPath(),
				ClusterctlConfigPath: clusterctlConfigPath,
				Namespace:            namespace.Name,
				LogPath:              filepath.Join(input.ArtifactFolder, "clusters", clusterResources.Cluster.Name, "resources"),
			})
		}
		if selfHostedCluster != nil {
			By("Ensure API servers are stable before doing move")
			// Nb. This check was introduced to prevent doing move back to bootstrap in an aggressive way and thus avoid flakes.
			// More specifically, we were observing the test failing to get objects from the API server during move, so we
			// are now testing the API servers are stable before starting move.
			Consistently(func() error {
				ns := &corev1.Namespace{}
				return input.BootstrapClusterProxy.GetClient().Get(ctx, client.ObjectKey{Name: kubesystem}, ns)
			}, "5s", "100ms").Should(Succeed(), "Failed to assert bootstrap API server stability")
			Consistently(func() error {
				ns := &corev1.Namespace{}
				return selfHostedClusterProxy.GetClient().Get(ctx, client.ObjectKey{Name: kubesystem}, ns)
			}, "5s", "100ms").Should(Succeed(), "Failed to assert self-hosted API server stability")

			prepareAzureClusterForMove(ctx, selfHostedClusterProxy.GetClient(), selfHostedCluster)
			By("Moving the cluster back to bootstrap")
			clusterctl.Move(ctx, clusterctl.MoveInput{
				LogFolder:            filepath.Join(input.ArtifactFolder, "clusters", clusterResources.Cluster.Name),
				ClusterctlConfigPath: input.ClusterctlConfigPath,
				FromKubeconfigPath:   selfHostedClusterProxy.GetKubeconfigPath(),
				ToKubeconfigPath:     input.BootstrapClusterProxy.GetKubeconfigPath(),
				Namespace:            selfHostedNamespace.Name,
			})

			// Restore the workload identity AzureClusterIdentity
			err := input.BootstrapClusterProxy.GetClient().Delete(ctx, &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.Name,
					Name:      e2eConfig.MustGetVariable(ClusterIdentityName),
				},
			})
			Expect(err).NotTo(HaveOccurred())
			err = input.BootstrapClusterProxy.GetClient().Create(ctx, &infrav1.AzureClusterIdentity{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: namespace.Name,
					Name:      e2eConfig.MustGetVariable(ClusterIdentityName),
					Labels: map[string]string{
						clusterctlv1.ClusterctlMoveHierarchyLabel: "true",
					},
				},
				Spec: infrav1.AzureClusterIdentitySpec{
					AllowedNamespaces: &infrav1.AllowedNamespaces{},
					ClientID:          e2eConfig.MustGetVariable(AzureClientIDUserAssignedIdentity),
					TenantID:          e2eConfig.MustGetVariable(AzureTenantID),
					Type:              infrav1.WorkloadIdentity,
				},
			})
			Expect(err).NotTo(HaveOccurred())

			resumeAzureClusterAfterMove(ctx, input.BootstrapClusterProxy.GetClient(), selfHostedCluster)
			Log("Waiting for the cluster to be reconciled after moving back to booststrap")
			clusterResources.Cluster = framework.DiscoveryAndWaitForCluster(ctx, framework.DiscoveryAndWaitForClusterInput{
				Getter:    input.BootstrapClusterProxy.GetClient(),
				Namespace: namespace.Name,
				Name:      clusterResources.Cluster.Name,
			}, input.E2EConfig.GetIntervals(specName, "wait-cluster")...)
		}
		if selfHostedCancelWatches != nil {
			selfHostedCancelWatches()
		}

		cleanInput := cleanupInput{
			SpecName:          specName,
			Cluster:           clusterResources.Cluster,
			ClusterProxy:      input.BootstrapClusterProxy,
			Namespace:         namespace,
			CancelWatches:     cancelWatches,
			IntervalsGetter:   input.E2EConfig.GetIntervals,
			SkipCleanup:       input.SkipCleanup,
			SkipLogCollection: skipLogCollection,
			ArtifactFolder:    input.ArtifactFolder,
		}
		// Dumps all the resources in the spec namespace, then cleanups the cluster object and the spec namespace itself.
		dumpSpecResourcesAndCleanup(ctx, cleanInput)
	})
}

func prepareAzureClusterForMove(ctx context.Context, c client.Client, cluster *clusterv1.Cluster) {
	By("Pausing the AzureCluster and waiting for CAPZ to withdraw its ASO credential before discovery")
	owner, err := getAzureCluster(ctx, c, cluster.Namespace, cluster.Spec.InfrastructureRef.Name)
	Expect(err).NotTo(HaveOccurred())
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: aso.GetASOSecretName(cluster.Name)}
	secret := &corev1.Secret{}
	Expect(c.Get(ctx, key, secret)).To(Succeed())
	Expect(metav1.IsControlledBy(secret, owner)).To(BeTrue())

	before := owner.DeepCopy()
	annotations.AddAnnotations(owner, map[string]string{
		clusterv1.PausedAnnotation:   "",
		aso.PrepareForMoveAnnotation: "true",
	})
	Expect(c.Patch(ctx, owner, client.MergeFrom(before))).To(Succeed())
	Eventually(func(g Gomega) {
		current, err := getAzureCluster(ctx, c, cluster.Namespace, owner.Name)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(current.Annotations).NotTo(HaveKey(clusterctlv1.BlockMoveAnnotation))
		err = c.Get(ctx, key, &corev1.Secret{})
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected %s to be absent, got %v", key, err)
	}, "3m", "2s").Should(Succeed())
}

func resumeAzureClusterAfterMove(ctx context.Context, c client.Client, cluster *clusterv1.Cluster) {
	By("Resuming the AzureCluster and waiting for a locally issued ASO credential")
	owner, err := getAzureCluster(ctx, c, cluster.Namespace, cluster.Spec.InfrastructureRef.Name)
	Expect(err).NotTo(HaveOccurred())
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: aso.GetASOSecretName(cluster.Name)}
	err = c.Get(ctx, key, &corev1.Secret{})
	Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected %s not to be moved, got %v", key, err)

	before := owner.DeepCopy()
	delete(owner.Annotations, clusterv1.PausedAnnotation)
	delete(owner.Annotations, aso.PrepareForMoveAnnotation)
	Expect(c.Patch(ctx, owner, client.MergeFrom(before))).To(Succeed())
	Eventually(func(g Gomega) {
		secret := &corev1.Secret{}
		g.Expect(c.Get(ctx, key, secret)).To(Succeed())
		g.Expect(metav1.IsControlledBy(secret, owner)).To(BeTrue())
	}, "3m", "2s").Should(Succeed())
}
