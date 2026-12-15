/*
Copyright 2025 The Kubernetes Authors.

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

package controllers

import (
	"context"
	"errors"
	"testing"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	asoredhatopenshiftv1hub "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview/storage"
	asoconditions "github.com/Azure/azure-service-operator/v2/pkg/genruntime/conditions"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"sigs.k8s.io/cluster-api-provider-azure/azure/scope"
	cplane "sigs.k8s.io/cluster-api-provider-azure/exp/api/controlplane/v1beta2"
	infrav1beta2 "sigs.k8s.io/cluster-api-provider-azure/exp/api/v1beta2"
)

const (
	testHcpClusterName       = "test-hcp"
	testKubeconfigSourceName = "test-cluster-admin-kubeconfig"

	TestKubeconfigWithValidCA = `apiVersion: v1
clusters:
- cluster:
    server: https://test-api.example.com:443
    certificate-authority-data: LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCk1JSURYVENDQWtXZ0F3SUJBZ0lKQUtZRkhSS3RJSDd4TUEwR0NTcUdTSWIzRFFFQkN3VUFNRTh4Q3pBSkJnTlYKQkFZVEFsVlRNUk13RVFZRFZRUUlEQXBUYjIxbExWTjBZWFJsTVJFd0R3WURWUVFIREFoVGIyMWxMVU5wZEhreApHREFXQmdOVkJBb01EMDlzWkNCU2FXVnVaRFZoYm1rd0hoY05NalF3TVRBek1USXdPREE0V2hjTk16UXdNVEF4Ck1USXdPREE0V2pCUE1Rc3dDUVlEVlFRR0V3SlZVekVUTUJFR0ExVUVDQXdLVTI5dFpTMVRkR0YwWlRFUk1BOEcKQTFVRUJ3d0lVMjkwWlMxRGFYUjVNUmd3RmdZRFZRUUtEQTlQYkdRZ1VtbGxibVExWVc1ck1JSUJJakFOQmdrcQpoa2lHOXcwQkFRRUZBQU9DQVE4QU1JSUJDZ0tDQVFFQXUzRFZBcllLZ3VLNHlsOVNBczJHcTRrN0pJWDBQTFBKCnBYV0pGUnZBbTVJUGs1SzNhRVR0b0FGN2EvVmZ6b1FaMXJObEI4QVZGR3BUaHVrR3ZTUWtGWVYyOElaZDNQODEKaWc1ejVQY2UzQWhrSWVLdGYrbVhTRWQ0eEV5d3FYRFMyVXdXdEtrcEszTnkzVDBQM3FyVzFNUHAyWWNGbmc5OQpUcnR3YjYvUWRPNDNmaE5weGVWYVFuNm9ReDFZQStSUzVxYUdJZmJDa1FDMC9lZlVHMzFrQlNrUFFCRUtjTW1JCnJPaXhxOVpGQmNLNmR1S3k3dkI3TjJHMWJZTHZSSEFTQzA0U3FHTnlDNGh6VjI5RUtrSFl4UVNLejdwSDBiZmEKU0ppdTN6OUpBS1dNVGlFRFZHN2UxWE1MTU1aTEF6TmEvUTNjNnEra0I4dDhTaWo1bndJ
  name: test-cluster
contexts:
- context:
    cluster: test-cluster
    user: test-user
  name: test-context
current-context: test-context
kind: Config
preferences: {}
users:
- name: test-user
  user:
    token: test-token`

	testKubeconfigWithoutCA = `apiVersion: v1
clusters:
- cluster:
    server: https://test-api.example.com:443
  name: test-cluster
contexts:
- context:
    cluster: test-cluster
    user: test-user
  name: test-context
current-context: test-context
kind: Config
users:
- name: test-user
  user:
    token: test-token`

	testKubeconfigWithoutServer = `apiVersion: v1
clusters:
- cluster:
    insecure-skip-tls-verify: true
  name: test-cluster
kind: Config`
)

func aroControlPlaneTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1beta2.AddToScheme(scheme)
	_ = cplane.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = asoredhatopenshiftv1hub.AddToScheme(scheme)
	_ = asoredhatopenshiftv2026.AddToScheme(scheme)
	return scheme
}

// hcpOpenShiftClusterResource returns the JSON of an HcpOpenShiftCluster for AROControlPlane.spec.resources.
func hcpOpenShiftClusterResource(operatorSpec string) runtime.RawExtension {
	spec := `"location": "eastus", "properties": {"version": {"id": "4.21"}}`
	if operatorSpec != "" {
		spec += `, "operatorSpec": ` + operatorSpec
	}
	return runtime.RawExtension{Raw: []byte(`{
		"apiVersion": "redhatopenshift.azure.com/v20260901preview",
		"kind": "HcpOpenShiftCluster",
		"metadata": {"name": "` + testHcpClusterName + `"},
		"spec": {` + spec + `}
	}`)}
}

// hcpOpenShiftClusterUnstructured returns the HcpOpenShiftCluster as the mutators leave it, with the given
// spec.operatorSpec.secrets.
func hcpOpenShiftClusterUnstructured(secrets map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "redhatopenshift.azure.com/v20260901preview",
		"kind":       scope.HcpClusterKindName,
		"metadata":   map[string]interface{}{"name": testHcpClusterName},
		"spec":       map[string]interface{}{},
	}}
	if secrets != nil {
		_ = unstructured.SetNestedMap(u.Object, secrets, "spec", "operatorSpec", "secrets")
	}
	return u
}

func adminCredentials(name string) map[string]interface{} {
	return map[string]interface{}{"adminCredentials": map[string]interface{}{"name": name, "key": secret.KubeconfigDataName}}
}

func kubeconfigSourceSecret(name, key, kubeconfig string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
		Data:       map[string][]byte{key: []byte(kubeconfig)},
	}
}

func readyHcpOpenShiftCluster() *asoredhatopenshiftv1hub.HcpOpenShiftCluster {
	return &asoredhatopenshiftv1hub.HcpOpenShiftCluster{
		ObjectMeta: metav1.ObjectMeta{Name: testHcpClusterName, Namespace: "default"},
		Status: asoredhatopenshiftv1hub.HcpOpenShiftCluster_STATUS{
			Conditions: []asoconditions.Condition{{Type: asoconditions.ConditionTypeReady, Status: metav1.ConditionTrue}},
		},
	}
}

// newTestAROControlPlaneScope returns a scope for an AROControlPlane whose AROCluster infrastructure is ready and
// whose spec.resources holds an HcpOpenShiftCluster, and a fake client with those objects and objs.
func newTestAROControlPlaneScope(t *testing.T, objs ...client.Object) (*scope.AROControlPlaneScope, client.Client) {
	t.Helper()

	cluster := &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cluster", Namespace: "default"},
		Spec: clusterv1.ClusterSpec{
			ControlPlaneRef: clusterv1.ContractVersionedObjectReference{Name: "test-cp"},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Name:     "test-arocluster",
				APIGroup: infrav1beta2.GroupVersion.Group,
				Kind:     infrav1beta2.AROClusterKind,
			},
		},
	}
	controlPlane := &cplane.AROControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cp", Namespace: "default", UID: "test-cp-uid"},
		Spec: cplane.AROControlPlaneSpec{
			SubscriptionID:   "12345678-1234-1234-1234-123456789012",
			AzureEnvironment: "AzurePublicCloud",
			Resources:        []runtime.RawExtension{hcpOpenShiftClusterResource("")},
		},
	}
	aroCluster := &infrav1beta2.AROCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-arocluster", Namespace: "default"},
		Spec: infrav1beta2.AROClusterSpec{
			Resources: []runtime.RawExtension{{Raw: []byte(`{"apiVersion":"resources.azure.com/v1api20200601","kind":"ResourceGroup","metadata":{"name":"rg"}}`)}},
		},
		Status: infrav1beta2.AROClusterStatus{
			Conditions: []metav1.Condition{{Type: infrav1beta2.ResourcesReadyCondition, Status: metav1.ConditionTrue, Reason: "InfrastructureReady"}},
		},
	}

	fakeClient := fake.NewClientBuilder().
		WithScheme(aroControlPlaneTestScheme()).
		WithObjects(append([]client.Object{cluster, controlPlane, aroCluster}, objs...)...).
		Build()

	aroScope, err := scope.NewAROControlPlaneScope(scope.AROControlPlaneScopeParams{
		Client:       fakeClient,
		Cluster:      cluster,
		ControlPlane: controlPlane,
	})
	NewWithT(t).Expect(err).NotTo(HaveOccurred())
	return aroScope, fakeClient
}

func newTestAROControlPlaneService(aroScope *scope.AROControlPlaneScope, mock *mockResourceReconciler) *aroControlPlaneService {
	service := newAROControlPlaneService(aroScope)
	service.newResourceReconciler = func(*cplane.AROControlPlane, []*unstructured.Unstructured) resourceReconciler {
		return mock
	}
	return service
}

func getKubeconfigSecret(g *WithT, c client.Client) *corev1.Secret {
	kubeconfigSecret := &corev1.Secret{}
	g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: secret.Name("test-cluster", secret.Kubeconfig)}, kubeconfigSecret)).To(Succeed())
	return kubeconfigSecret
}

func TestNewAROControlPlaneService(t *testing.T) {
	g := NewWithT(t)
	aroScope, _ := newTestAROControlPlaneScope(t)

	service := newAROControlPlaneService(aroScope)
	g.Expect(service.scope).To(Equal(aroScope))
	g.Expect(service.kubeclient).NotTo(BeNil())
	g.Expect(service.newResourceReconciler).NotTo(BeNil())
	g.Expect(service.Reconcile).NotTo(BeNil())
	g.Expect(service.Pause).NotTo(BeNil())
	g.Expect(service.Delete).NotTo(BeNil())
}

func TestAROControlPlaneService_Reconcile(t *testing.T) {
	t.Run("resource reconcile error", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := newTestAROControlPlaneScope(t)
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{reconcileErr: errors.New("resource reconcile error")})

		g.Expect(service.Reconcile(t.Context())).To(MatchError(ContainSubstring("resource reconcile error")))
		g.Expect(service.kubeconfigReady).To(BeFalse())
	})

	t.Run("HcpOpenShiftCluster not created yet", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := newTestAROControlPlaneScope(t)
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		g.Expect(service.kubeconfigReady).To(BeFalse())
		g.Expect(conditions.IsFalse(aroScope.ControlPlane, cplane.HcpClusterReadyCondition)).To(BeTrue())
	})

	t.Run("HcpOpenShiftCluster ready, waiting for ASO to write the credentials", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := newTestAROControlPlaneScope(t, readyHcpOpenShiftCluster())
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		g.Expect(conditions.IsTrue(aroScope.ControlPlane, cplane.HcpClusterReadyCondition)).To(BeTrue())
		g.Expect(service.kubeconfigReady).To(BeFalse())
	})

	t.Run("HcpOpenShiftCluster ready with credentials", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, c := newTestAROControlPlaneScope(t, readyHcpOpenShiftCluster(),
			kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, testKubeconfigWithoutCA))
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		g.Expect(service.kubeconfigReady).To(BeTrue())
		g.Expect(getKubeconfigSecret(g, c).Data).To(HaveKey(secret.KubeconfigDataName))
	})

	t.Run("malformed credentials are an error", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := newTestAROControlPlaneScope(t, readyHcpOpenShiftCluster(),
			kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, "not a kubeconfig"))
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

		g.Expect(service.Reconcile(t.Context())).To(MatchError(ContainSubstring("failed to reconcile kubeconfig")))
		g.Expect(service.kubeconfigReady).To(BeFalse())
	})
}

func TestAROControlPlaneService_ReconcileKubeconfig(t *testing.T) {
	testcases := []struct {
		name        string
		secrets     map[string]interface{}
		source      *corev1.Secret
		expectReady bool
		expectErr   func(*WithT, error)
		check       func(*WithT, client.Client)
	}{
		{
			name:    "credentials not written yet",
			secrets: adminCredentials(testKubeconfigSourceName),
		},
		{
			name:    "empty credentials",
			secrets: adminCredentials(testKubeconfigSourceName),
			source:  kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, ""),
		},
		{
			name:    "malformed kubeconfig",
			secrets: adminCredentials(testKubeconfigSourceName),
			source:  kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, "not a kubeconfig"),
			expectErr: func(g *WithT, err error) {
				g.Expect(err).To(MatchError(ContainSubstring("failed to parse the kubeconfig")))
			},
		},
		{
			name:    "kubeconfig without an API server",
			secrets: adminCredentials(testKubeconfigSourceName),
			source:  kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, testKubeconfigWithoutServer),
			expectErr: func(g *WithT, err error) {
				g.Expect(err).To(MatchError(ContainSubstring("has no cluster with an API server")))
			},
		},
		{
			name:        "kubeconfig without CA data",
			secrets:     adminCredentials(testKubeconfigSourceName),
			source:      kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, testKubeconfigWithoutCA),
			expectReady: true,
			check: func(g *WithT, c client.Client) {
				kubeconfigSecret := getKubeconfigSecret(g, c)
				g.Expect(kubeconfigSecret.Labels).To(HaveKeyWithValue(clusterv1.ClusterNameLabel, "test-cluster"))
				g.Expect(kubeconfigSecret.OwnerReferences).To(ConsistOf(metav1.OwnerReference{
					APIVersion:         cplane.GroupVersion.String(),
					Kind:               cplane.AROControlPlaneKind,
					Name:               "test-cp",
					UID:                "test-cp-uid",
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(true),
				}))
				kubeconfig, err := clientcmd.Load(kubeconfigSecret.Data[secret.KubeconfigDataName])
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(kubeconfig.Clusters["test-cluster"].InsecureSkipTLSVerify).To(BeTrue())
				g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: secret.Name("test-cluster", secret.ClusterCA)}, &corev1.Secret{}))).To(BeTrue())
			},
		},
		{
			name:        "kubeconfig with CA data",
			secrets:     adminCredentials(testKubeconfigSourceName),
			source:      kubeconfigSourceSecret(testKubeconfigSourceName, secret.KubeconfigDataName, TestKubeconfigWithValidCA),
			expectReady: true,
			check: func(g *WithT, c client.Client) {
				kubeconfig, err := clientcmd.Load(getKubeconfigSecret(g, c).Data[secret.KubeconfigDataName])
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(kubeconfig.Clusters["test-cluster"].InsecureSkipTLSVerify).To(BeFalse())
				caSecret := &corev1.Secret{}
				g.Expect(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: secret.Name("test-cluster", secret.ClusterCA)}, caSecret)).To(Succeed())
				g.Expect(caSecret.Data).To(HaveKey(secret.TLSCrtDataName))
			},
		},
		{
			name: "user credentials with a custom Secret and key",
			secrets: map[string]interface{}{
				"userCredentials": map[string]interface{}{"name": "custom-user-kubeconfig", "key": "kubeconfig"},
			},
			source:      kubeconfigSourceSecret("custom-user-kubeconfig", "kubeconfig", testKubeconfigWithoutCA),
			expectReady: true,
			check: func(g *WithT, c client.Client) {
				g.Expect(getKubeconfigSecret(g, c).Data).To(HaveKey(secret.KubeconfigDataName))
			},
		},
		{
			name:    "credentials written to the CAPI kubeconfig Secret",
			secrets: adminCredentials(secret.Name("test-cluster", secret.Kubeconfig)),
			expectErr: func(g *WithT, err error) {
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
				g.Expect(err).To(MatchError(ContainSubstring("test-cluster-admin-kubeconfig")))
			},
		},
		{
			name: "no credentials",
			expectErr: func(g *WithT, err error) {
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue())
			},
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			var objs []client.Object
			if tc.source != nil {
				objs = append(objs, tc.source)
			}
			aroScope, c := newTestAROControlPlaneScope(t, objs...)
			service := newAROControlPlaneService(aroScope)

			ready, err := service.reconcileKubeconfig(t.Context(), hcpOpenShiftClusterUnstructured(tc.secrets))
			if tc.expectErr != nil {
				g.Expect(err).To(HaveOccurred())
				tc.expectErr(g, err)
				g.Expect(ready).To(BeFalse())
				return
			}
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(ready).To(Equal(tc.expectReady))
			if !tc.expectReady {
				err := c.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: secret.Name("test-cluster", secret.Kubeconfig)}, &corev1.Secret{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the CAPI kubeconfig Secret must not be written before the credentials are usable")
			}
			if tc.check != nil {
				tc.check(g, c)
			}
		})
	}
}

func TestAROControlPlaneService_Pause(t *testing.T) {
	g := NewWithT(t)
	aroScope, _ := newTestAROControlPlaneScope(t)

	g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{}).Pause(t.Context())).To(Succeed())
	g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{pauseErr: errors.New("pause error")}).Pause(t.Context())).To(HaveOccurred())
}

func TestAROControlPlaneService_Delete(t *testing.T) {
	g := NewWithT(t)
	aroScope, _ := newTestAROControlPlaneScope(t)

	g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{}).Delete(t.Context())).To(Succeed())
	g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{deleteErr: errors.New("delete error")}).Delete(t.Context())).To(HaveOccurred())
}

// mockResourceReconciler is a mock implementation of resourceReconciler for testing
type mockResourceReconciler struct {
	reconcileErr error
	pauseErr     error
	deleteErr    error
}

func (m *mockResourceReconciler) Reconcile(_ context.Context) error {
	return m.reconcileErr
}

func (m *mockResourceReconciler) Pause(_ context.Context) error {
	return m.pauseErr
}

func (m *mockResourceReconciler) Delete(_ context.Context) error {
	return m.deleteErr
}
