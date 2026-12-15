//go:build e2e
// +build e2e

/*
Copyright 2020 The Kubernetes Authors.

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
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/msi/armmsi"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	capi_e2e "sigs.k8s.io/cluster-api/test/e2e"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/util"

	"sigs.k8s.io/cluster-api-provider-azure/internal/asomigration"
)

const (
	IdentitySecretName = "cluster-identity-secret"
)

var _ = Describe("Running the Cluster API E2E tests", func() {
	var (
		ctx       = context.TODO()
		specTimes = map[string]time.Time{}
	)
	BeforeEach(func() {
		Expect(e2eConfig.Variables).To(HaveKey(capi_e2e.CNIPath))
		rgName := fmt.Sprintf("capz-e2e-%s", util.RandomString(6))
		Expect(os.Setenv(AzureResourceGroup, rgName)).To(Succeed())
		Expect(os.Setenv(AzureVNetName, fmt.Sprintf("%s-vnet", rgName))).To(Succeed())

		Expect(e2eConfig.Variables).To(HaveKey(capi_e2e.KubernetesVersionUpgradeFrom))
		Expect(os.Setenv("WINDOWS_WORKER_MACHINE_COUNT", "2")).To(Succeed())

		identityName := e2eConfig.MustGetVariable(ClusterIdentityName)
		Expect(os.Setenv(ClusterIdentityName, identityName)).To(Succeed())

		logCheckpoint(specTimes)
	})

	AfterEach(func() {
		CheckTestBeforeCleanup()

		Expect(os.Unsetenv(AzureResourceGroup)).To(Succeed())
		Expect(os.Unsetenv(AzureVNetName)).To(Succeed())
		Expect(os.Unsetenv(ClusterIdentityName)).To(Succeed())

		logCheckpoint(specTimes)
	})

	Context("Running the quick-start spec", func() {
		capi_e2e.QuickStartSpec(ctx, func() capi_e2e.QuickStartSpecInput {
			return capi_e2e.QuickStartSpecInput{
				E2EConfig:             e2eConfig,
				ClusterctlConfigPath:  clusterctlConfigPath,
				BootstrapClusterProxy: bootstrapClusterProxy,
				ArtifactFolder:        artifactFolder,
				SkipCleanup:           skipCleanup,
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	Context("Running the MachineDeployment rollout spec", func() {
		capi_e2e.KCPAndMachineDeploymentRolloutSpec(ctx, func() capi_e2e.KCPAndMachineDeploymentRolloutSpecInput {
			return capi_e2e.KCPAndMachineDeploymentRolloutSpecInput{
				E2EConfig:             e2eConfig,
				ClusterctlConfigPath:  clusterctlConfigPath,
				BootstrapClusterProxy: bootstrapClusterProxy,
				ArtifactFolder:        artifactFolder,
				SkipCleanup:           skipCleanup,
				Flavor:                "md-taints",
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	if os.Getenv("USE_LOCAL_KIND_REGISTRY") != "true" {
		Context("Running the self-hosted spec", func() {
			SelfHostedSpec(ctx, func() SelfHostedSpecInput {
				return SelfHostedSpecInput{
					E2EConfig:             e2eConfig,
					ClusterctlConfigPath:  clusterctlConfigPath,
					BootstrapClusterProxy: bootstrapClusterProxy,
					ArtifactFolder:        artifactFolder,
					SkipCleanup:           skipCleanup,
					ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
						WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
					},
				}
			})
		})
	}

	// TODO: Add test using KCPRemediationSpec
	Context("Should successfully remediate unhealthy worker machines with MachineHealthCheck", func() {
		capi_e2e.MachineDeploymentRemediationSpec(ctx, func() capi_e2e.MachineDeploymentRemediationSpecInput {
			return capi_e2e.MachineDeploymentRemediationSpecInput{
				E2EConfig:             e2eConfig,
				ClusterctlConfigPath:  clusterctlConfigPath,
				BootstrapClusterProxy: bootstrapClusterProxy,
				ArtifactFolder:        artifactFolder,
				SkipCleanup:           skipCleanup,
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	Context("Should successfully exercise machine pools", func() {
		capi_e2e.MachinePoolSpec(ctx, func() capi_e2e.MachinePoolInput {
			return capi_e2e.MachinePoolInput{
				E2EConfig:             e2eConfig,
				ClusterctlConfigPath:  clusterctlConfigPath,
				BootstrapClusterProxy: bootstrapClusterProxy,
				ArtifactFolder:        artifactFolder,
				SkipCleanup:           skipCleanup,
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	Context("Should successfully scale out and scale in a MachineDeployment", func() {
		capi_e2e.MachineDeploymentScaleSpec(ctx, func() capi_e2e.MachineDeploymentScaleSpecInput {
			return capi_e2e.MachineDeploymentScaleSpecInput{
				E2EConfig:             e2eConfig,
				ClusterctlConfigPath:  clusterctlConfigPath,
				BootstrapClusterProxy: bootstrapClusterProxy,
				ArtifactFolder:        artifactFolder,
				SkipCleanup:           skipCleanup,
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	// Context("Should successfully set and use node drain timeout", func() {
	// 	capi_e2e.NodeDrainTimeoutSpec(context.TODO(), func() capi_e2e.NodeDrainTimeoutSpecInput {
	// 		return capi_e2e.NodeDrainTimeoutSpecInput{
	// 			E2EConfig:             e2eConfig,
	// 			ClusterctlConfigPath:  clusterctlConfigPath,
	// 			BootstrapClusterProxy: bootstrapClusterProxy,
	// 			ArtifactFolder:        artifactFolder,
	// 			SkipCleanup:           skipCleanup,
	// 			ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
	// 				WaitForControlPlaneInitialized: EnsureControlPlaneInitializedNoAddons,
	// 			},
	// 		}
	// 	})
	// })

	if os.Getenv("USE_LOCAL_KIND_REGISTRY") != "true" {
		Context("API Version Upgrade", func() {
			var aksKubernetesVersion string

			BeforeEach(func() {
				// Unset resource group and vnet env variables, since the upgrade test creates 2 clusters,
				// and will result in both the clusters using the same vnet and resource group.
				Expect(os.Unsetenv(AzureResourceGroup)).To(Succeed())
				Expect(os.Unsetenv(AzureVNetName)).To(Succeed())

				// Unset windows specific variables
				Expect(os.Unsetenv("WINDOWS_WORKER_MACHINE_COUNT")).To(Succeed())

				cred, err := azidentity.NewDefaultAzureCredential(nil)
				Expect(err).NotTo(HaveOccurred())
				identityClient, err := armmsi.NewUserAssignedIdentitiesClient(getSubscriptionID(Default), cred, nil)
				Expect(err).NotTo(HaveOccurred())
				identityRG := e2eConfig.MustGetVariable(AzureIdentityResourceGroup)
				identityName := e2eConfig.MustGetVariable(AzureUserIdentity)
				identity, err := identityClient.Get(ctx, identityRG, identityName, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(os.Setenv("AZURE_CLIENT_ID_CLOUD_PROVIDER", *identity.Properties.ClientID)).To(Succeed())

				aksKubernetesVersion, err = GetAKSKubernetesVersion(ctx, e2eConfig, AKSKubernetesVersion)
				Expect(err).NotTo(HaveOccurred())
			})

			Context("upgrade from an old version of v1beta1 to current, and scale workload clusters created in the old version", func() {
				capi_e2e.ClusterctlUpgradeSpec(ctx, func() capi_e2e.ClusterctlUpgradeSpecInput {
					return capi_e2e.ClusterctlUpgradeSpecInput{
						E2EConfig:             e2eConfig,
						ClusterctlConfigPath:  clusterctlConfigPath,
						WorkloadFlavor:        "machine-and-machine-pool",
						BootstrapClusterProxy: bootstrapClusterProxy,
						ManagementClusterControlPlaneMachineCount: ptr.To[int64](3),
						ArtifactFolder:            artifactFolder,
						SkipCleanup:               skipCleanup,
						PreInit:                   getPreInitFunc(ctx),
						PreUpgrade:                getPreUpgradeFunc(ctx),
						PostNamespaceCreated:      getPostNamespaceCreatedFunc(ctx),
						InitWithProvidersContract: "v1beta1",
						ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
							WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
						},
						InitWithKubernetesVersion:       e2eConfig.MustGetVariable(KubernetesVersionAPIUpgradeFrom),
						InitWithBinary:                  fmt.Sprintf("https://github.com/kubernetes-sigs/cluster-api/releases/download/%s/clusterctl-{OS}-{ARCH}", e2eConfig.MustGetVariable(OldCAPIUpgradeVersion)),
						InitWithCoreProvider:            "cluster-api:" + e2eConfig.MustGetVariable(OldCAPIUpgradeVersion),
						InitWithBootstrapProviders:      []string{"kubeadm:" + e2eConfig.MustGetVariable(OldCAPIUpgradeVersion)},
						InitWithControlPlaneProviders:   []string{"kubeadm:" + e2eConfig.MustGetVariable(OldCAPIUpgradeVersion)},
						InitWithInfrastructureProviders: []string{"azure:" + e2eConfig.MustGetVariable(OldProviderUpgradeVersion)},
						InitWithAddonProviders:          []string{"helm:" + e2eConfig.MustGetVariable(OldAddonProviderUpgradeVersion)},
					}
				})
			})

			Context("upgrade from the latest version of v1beta1 to current, and scale workload clusters created in the old version", func() {
				capi_e2e.ClusterctlUpgradeSpec(ctx, func() capi_e2e.ClusterctlUpgradeSpecInput {
					return capi_e2e.ClusterctlUpgradeSpecInput{
						E2EConfig:             e2eConfig,
						ClusterctlConfigPath:  clusterctlConfigPath,
						WorkloadFlavor:        "machine-and-machine-pool",
						BootstrapClusterProxy: bootstrapClusterProxy,
						ManagementClusterControlPlaneMachineCount: ptr.To[int64](3),
						ArtifactFolder:            artifactFolder,
						SkipCleanup:               skipCleanup,
						PreInit:                   getPreInitFunc(ctx),
						PreUpgrade:                getPreUpgradeFunc(ctx),
						PostNamespaceCreated:      getPostNamespaceCreatedFunc(ctx),
						InitWithProvidersContract: "v1beta1",
						ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
							WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
						},
						InitWithKubernetesVersion:       e2eConfig.MustGetVariable(KubernetesVersionAPIUpgradeFrom),
						InitWithBinary:                  fmt.Sprintf("https://github.com/kubernetes-sigs/cluster-api/releases/download/%s/clusterctl-{OS}-{ARCH}", e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion)),
						InitWithCoreProvider:            "cluster-api:" + e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion),
						InitWithBootstrapProviders:      []string{"kubeadm:" + e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion)},
						InitWithControlPlaneProviders:   []string{"kubeadm:" + e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion)},
						InitWithInfrastructureProviders: []string{"azure:" + e2eConfig.MustGetVariable(LatestProviderUpgradeVersion)},
						InitWithAddonProviders:          []string{"helm:" + e2eConfig.MustGetVariable(LatestAddonProviderUpgradeVersion)},
					}
				})
			})

			Context("upgrade from an old version of v1beta1 to current, and scale AKS workload clusters created in the old version", func() {
				capi_e2e.ClusterctlUpgradeSpec(ctx, func() capi_e2e.ClusterctlUpgradeSpecInput {
					return capi_e2e.ClusterctlUpgradeSpecInput{
						E2EConfig:                                 e2eConfig,
						ClusterctlConfigPath:                      clusterctlConfigPath,
						WorkloadFlavor:                            "aks",
						WorkloadKubernetesVersion:                 aksKubernetesVersion,
						ControlPlaneMachineCount:                  ptr.To[int64](0),
						BootstrapClusterProxy:                     bootstrapClusterProxy,
						ManagementClusterControlPlaneMachineCount: ptr.To[int64](3),
						ArtifactFolder:                            artifactFolder,
						SkipCleanup:                               skipCleanup,
						PreInit:                                   getPreInitFunc(ctx),
						PreUpgrade:                                getPreUpgradeFunc(ctx),
						PostNamespaceCreated:                      getPostNamespaceCreatedFunc(ctx),
						InitWithProvidersContract:                 "v1beta1",
						ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
							WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
						},
						InitWithKubernetesVersion:       e2eConfig.MustGetVariable(KubernetesVersionAPIUpgradeFrom),
						InitWithBinary:                  fmt.Sprintf("https://github.com/kubernetes-sigs/cluster-api/releases/download/%s/clusterctl-{OS}-{ARCH}", e2eConfig.MustGetVariable(OldCAPIUpgradeVersion)),
						InitWithCoreProvider:            "cluster-api:" + e2eConfig.MustGetVariable(OldCAPIUpgradeVersion),
						InitWithBootstrapProviders:      []string{"kubeadm:" + e2eConfig.MustGetVariable(OldCAPIUpgradeVersion)},
						InitWithControlPlaneProviders:   []string{"kubeadm:" + e2eConfig.MustGetVariable(OldCAPIUpgradeVersion)},
						InitWithInfrastructureProviders: []string{"azure:" + e2eConfig.MustGetVariable(OldProviderUpgradeVersion)},
						Upgrades: []capi_e2e.ClusterctlUpgradeSpecInputUpgrade{
							{
								Contract: clusterv1.GroupVersion.Version,
								PostUpgrade: func(managementClusterProxy framework.ClusterProxy, clusterNamespace, clusterName string) {
									AKSMachinePoolPostUpgradeSpec(ctx, func() AKSMachinePoolPostUpgradeSpecInput {
										return AKSMachinePoolPostUpgradeSpecInput{
											MgmtCluster:      managementClusterProxy,
											ClusterName:      clusterName,
											ClusterNamespace: clusterNamespace,
										}
									})
								},
							},
						},
					}
				})
			})

			Context("upgrade from the latest version of v1beta1 to current, and scale AKS workload clusters created in the old version", func() {
				capi_e2e.ClusterctlUpgradeSpec(ctx, func() capi_e2e.ClusterctlUpgradeSpecInput {
					return capi_e2e.ClusterctlUpgradeSpecInput{
						E2EConfig:                                 e2eConfig,
						ClusterctlConfigPath:                      clusterctlConfigPath,
						WorkloadFlavor:                            "aks",
						WorkloadKubernetesVersion:                 aksKubernetesVersion,
						ControlPlaneMachineCount:                  ptr.To[int64](0),
						BootstrapClusterProxy:                     bootstrapClusterProxy,
						ManagementClusterControlPlaneMachineCount: ptr.To[int64](3),
						ArtifactFolder:                            artifactFolder,
						SkipCleanup:                               skipCleanup,
						PreInit:                                   getPreInitFunc(ctx),
						PreUpgrade:                                getPreUpgradeFunc(ctx),
						PostNamespaceCreated:                      getPostNamespaceCreatedFunc(ctx),
						InitWithProvidersContract:                 "v1beta1",
						ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
							WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
						},
						InitWithKubernetesVersion:       e2eConfig.MustGetVariable(KubernetesVersionAPIUpgradeFrom),
						InitWithBinary:                  fmt.Sprintf("https://github.com/kubernetes-sigs/cluster-api/releases/download/%s/clusterctl-{OS}-{ARCH}", e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion)),
						InitWithCoreProvider:            "cluster-api:" + e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion),
						InitWithBootstrapProviders:      []string{"kubeadm:" + e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion)},
						InitWithControlPlaneProviders:   []string{"kubeadm:" + e2eConfig.MustGetVariable(LatestCAPIUpgradeVersion)},
						InitWithInfrastructureProviders: []string{"azure:" + e2eConfig.MustGetVariable(LatestProviderUpgradeVersion)},
						Upgrades: []capi_e2e.ClusterctlUpgradeSpecInputUpgrade{
							{
								Contract: clusterv1.GroupVersion.Version,
								PostUpgrade: func(managementClusterProxy framework.ClusterProxy, clusterNamespace, clusterName string) {
									AKSMachinePoolPostUpgradeSpec(ctx, func() AKSMachinePoolPostUpgradeSpecInput {
										return AKSMachinePoolPostUpgradeSpecInput{
											MgmtCluster:      managementClusterProxy,
											ClusterName:      clusterName,
											ClusterNamespace: clusterNamespace,
										}
									})
								},
							},
						},
					}
				})
			})
		})
	}

	Context("Running the workload cluster upgrade spec [K8s-Upgrade]", func() {
		capi_e2e.ClusterUpgradeConformanceSpec(ctx, func() capi_e2e.ClusterUpgradeConformanceSpecInput {
			return capi_e2e.ClusterUpgradeConformanceSpecInput{
				E2EConfig:             e2eConfig,
				ClusterctlConfigPath:  clusterctlConfigPath,
				BootstrapClusterProxy: bootstrapClusterProxy,
				ArtifactFolder:        artifactFolder,
				SkipCleanup:           skipCleanup,
				SkipConformanceTests:  true,
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	Context("Running KCP upgrade in a HA cluster [K8s-Upgrade]", func() {
		capi_e2e.ClusterUpgradeConformanceSpec(ctx, func() capi_e2e.ClusterUpgradeConformanceSpecInput {
			return capi_e2e.ClusterUpgradeConformanceSpecInput{
				E2EConfig:                e2eConfig,
				ClusterctlConfigPath:     clusterctlConfigPath,
				BootstrapClusterProxy:    bootstrapClusterProxy,
				ArtifactFolder:           artifactFolder,
				ControlPlaneMachineCount: ptr.To[int64](3),
				WorkerMachineCount:       ptr.To[int64](0),
				SkipCleanup:              skipCleanup,
				SkipConformanceTests:     true,
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})

	Context("Running KCP upgrade in a HA cluster using scale in rollout [K8s-Upgrade]", func() {
		capi_e2e.ClusterUpgradeConformanceSpec(ctx, func() capi_e2e.ClusterUpgradeConformanceSpecInput {
			return capi_e2e.ClusterUpgradeConformanceSpecInput{
				E2EConfig:                e2eConfig,
				ClusterctlConfigPath:     clusterctlConfigPath,
				BootstrapClusterProxy:    bootstrapClusterProxy,
				ArtifactFolder:           artifactFolder,
				ControlPlaneMachineCount: ptr.To[int64](3),
				WorkerMachineCount:       ptr.To[int64](0),
				SkipCleanup:              skipCleanup,
				SkipConformanceTests:     true,
				Flavor:                   ptr.To("kcp-scale-in"),
				ControlPlaneWaiters: clusterctl.ControlPlaneWaiters{
					WaitForControlPlaneInitialized: EnsureControlPlaneInitialized,
				},
			}
		})
	})
})

func getPreInitFunc(ctx context.Context) func(proxy framework.ClusterProxy) {
	return func(clusterProxy framework.ClusterProxy) {
		identityName := e2eConfig.MustGetVariable(ClusterIdentityName)
		Expect(os.Setenv(ClusterIdentityName, identityName)).To(Succeed())
	}
}

// getPostNamespaceCreatedFunc refreshes the webhook configurations of the
// management cluster the spec has just initialized. The spec also calls the
// hook for the bootstrap cluster, whose webhooks the suite has already checked.
func getPostNamespaceCreatedFunc(ctx context.Context) func(proxy framework.ClusterProxy, namespace string) {
	return func(clusterProxy framework.ClusterProxy, _ string) {
		if clusterProxy.GetKubeconfigPath() == bootstrapClusterProxy.GetKubeconfigPath() {
			return
		}
		refreshWebhooksAfterCAInjection(ctx, clusterProxy.GetClient())
	}
}

func getPreUpgradeFunc(ctx context.Context) func(proxy framework.ClusterProxy) {
	return func(clusterProxy framework.ClusterProxy) {
		By("Labeling ASO-managed CRDs for the provider upgrade")
		Expect(asomigration.LabelCRDsForClusterctlUpgrade(ctx, clusterProxy.GetClient())).To(Succeed())
	}
}
