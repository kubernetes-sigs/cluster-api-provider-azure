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
	"time"

	asoredhatopenshiftv2026 "github.com/Azure/azure-service-operator/v2/api/redhatopenshift/v20260901preview"
	asoannotations "github.com/Azure/azure-service-operator/v2/pkg/common/annotations"
	asoconditions "github.com/Azure/azure-service-operator/v2/pkg/genruntime/conditions"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/secret"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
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

const (
	testAROAPIVersion    = "redhatopenshift.azure.com/v20260901preview"
	testExternalAuthName = "test-external-auth"
)

func aroControlPlaneTestScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	_ = clusterv1.AddToScheme(scheme)
	_ = infrav1beta2.AddToScheme(scheme)
	_ = cplane.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = asoredhatopenshiftv2026.AddToScheme(scheme)
	return scheme
}

// hcpOpenShiftClusterResource returns the JSON of an HcpOpenShiftCluster for AROControlPlane.spec.resources.
func hcpOpenShiftClusterResource() runtime.RawExtension {
	return runtime.RawExtension{Raw: []byte(`{
		"apiVersion": "` + testAROAPIVersion + `",
		"kind": "HcpOpenShiftCluster",
		"metadata": {"name": "` + testHcpClusterName + `"},
		"spec": {"location": "eastus", "properties": {"version": {"id": "4.21"}}}
	}`)}
}

// externalAuthResource returns the JSON of an HcpOpenShiftClustersExternalAuth for AROControlPlane.spec.resources.
func externalAuthResource(name string) runtime.RawExtension {
	return runtime.RawExtension{Raw: []byte(`{"apiVersion": "` + testAROAPIVersion + `", "kind": "HcpOpenShiftClustersExternalAuth", "metadata": {"name": "` + name + `"}}`)}
}

// hcpOpenShiftClusterUnstructured returns the HcpOpenShiftCluster as the mutators leave it, with the given
// spec.operatorSpec.secrets.
func hcpOpenShiftClusterUnstructured(secrets map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": testAROAPIVersion,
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

// asoReady returns an ASO Ready condition observed at observedGeneration.
func asoReady(status metav1.ConditionStatus, observedGeneration int64, severity asoconditions.ConditionSeverity, reason, message string) map[string]interface{} {
	return map[string]interface{}{
		"type":               asoconditions.ConditionTypeReady,
		"status":             string(status),
		"observedGeneration": observedGeneration,
		"severity":           string(severity),
		"reason":             reason,
		"message":            message,
	}
}

// liveASOResource returns a live ASO resource of the given kind at generation 1 with the given status conditions.
func liveASOResource(kind, name string, spec map[string]interface{}, statusConditions ...map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": testAROAPIVersion,
		"kind":       kind,
		"metadata":   map[string]interface{}{"name": name, "namespace": "default", "generation": int64(1)},
		"spec":       spec,
	}}
	if len(statusConditions) > 0 {
		list := make([]interface{}, 0, len(statusConditions))
		for _, c := range statusConditions {
			list = append(list, c)
		}
		u.Object["status"] = map[string]interface{}{"conditions": list}
	}
	return u
}

func readyHcpOpenShiftCluster() *unstructured.Unstructured {
	return liveASOResource(scope.HcpClusterKindName, testHcpClusterName, map[string]interface{}{},
		asoReady(metav1.ConditionTrue, 1, "", "", ""))
}

// nodePool returns an HcpOpenShiftClustersNodePool of the HcpOpenShiftCluster owner.
func nodePool(name, owner string, ready bool) *unstructured.Unstructured {
	status := metav1.ConditionFalse
	if ready {
		status = metav1.ConditionTrue
	}
	return liveASOResource("HcpOpenShiftClustersNodePool", name, map[string]interface{}{"owner": map[string]interface{}{"name": owner}},
		asoReady(status, 1, "", "", ""))
}

func externalAuth(name string, statusConditions ...map[string]interface{}) *unstructured.Unstructured {
	return liveASOResource(hcpOpenShiftClustersExternalAuthKind, name, map[string]interface{}{"owner": map[string]interface{}{"name": testHcpClusterName}}, statusConditions...)
}

func testAROCluster(resourcesReady *metav1.ConditionStatus, resources ...runtime.RawExtension) *infrav1beta2.AROCluster {
	aroCluster := &infrav1beta2.AROCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "test-arocluster", Namespace: "default"},
		Spec:       infrav1beta2.AROClusterSpec{Resources: resources},
	}
	if resourcesReady != nil {
		aroCluster.Status.Conditions = []metav1.Condition{{Type: infrav1beta2.ResourcesReadyCondition, Status: *resourcesReady, Reason: "Test", Message: "infrastructure message"}}
	}
	return aroCluster
}

var testResourceGroupResource = runtime.RawExtension{Raw: []byte(`{"apiVersion":"resources.azure.com/v1api20200601","kind":"ResourceGroup","metadata":{"name":"rg"}}`)}

// aroControlPlaneTest describes the objects of a service test.
type aroControlPlaneTest struct {
	// resources is spec.resources of the AROControlPlane; an HcpOpenShiftCluster when nil.
	resources []runtime.RawExtension
	// aroCluster is the AROCluster; one with ready infrastructure when nil, none when noAROCluster is set.
	aroCluster   *infrav1beta2.AROCluster
	noAROCluster bool
	objs         []client.Object
	funcs        *interceptor.Funcs
}

// newTestAROControlPlaneScope returns a scope for an AROControlPlane whose AROCluster infrastructure is ready and
// whose spec.resources holds an HcpOpenShiftCluster, and a fake client with those objects and objs.
func newTestAROControlPlaneScope(t *testing.T, objs ...client.Object) (*scope.AROControlPlaneScope, client.Client) {
	t.Helper()
	return aroControlPlaneTest{objs: objs}.scope(t)
}

func (tc aroControlPlaneTest) scope(t *testing.T) (*scope.AROControlPlaneScope, client.Client) {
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
	resources := tc.resources
	if resources == nil {
		resources = []runtime.RawExtension{hcpOpenShiftClusterResource()}
	}
	controlPlane := &cplane.AROControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "test-cp", Namespace: "default", UID: "test-cp-uid"},
		Spec: cplane.AROControlPlaneSpec{
			SubscriptionID:   "12345678-1234-1234-1234-123456789012",
			AzureEnvironment: "AzurePublicCloud",
			Resources:        resources,
		},
	}
	objs := append([]client.Object{cluster, controlPlane}, tc.objs...)
	if !tc.noAROCluster {
		aroCluster := tc.aroCluster
		if aroCluster == nil {
			aroCluster = testAROCluster(ptr.To(metav1.ConditionTrue), testResourceGroupResource)
		}
		objs = append(objs, aroCluster)
	}

	builder := fake.NewClientBuilder().WithScheme(aroControlPlaneTestScheme()).WithObjects(objs...)
	if tc.funcs != nil {
		builder = builder.WithInterceptorFuncs(*tc.funcs)
	}
	fakeClient := builder.Build()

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
	service.newResourceReconciler = func(_ *cplane.AROControlPlane, resources []*unstructured.Unstructured) resourceReconciler {
		mock.resources = resources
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

func TestAROControlPlaneService_ValidatedResources(t *testing.T) {
	identity := runtime.RawExtension{Raw: []byte(`{"apiVersion":"managedidentity.azure.com/v1api20230131","kind":"UserAssignedIdentity","metadata":{"name":"identity"}}`)}
	otherNamespace := runtime.RawExtension{Raw: []byte(`{"apiVersion":"` + testAROAPIVersion + `","kind":"HcpOpenShiftCluster","metadata":{"name":"hcp","namespace":"other"}}`)}
	sameNamespace := runtime.RawExtension{Raw: []byte(`{"apiVersion":"` + testAROAPIVersion + `","kind":"HcpOpenShiftCluster","metadata":{"name":"hcp","namespace":"default"}}`)}

	testcases := []struct {
		name      string
		resources []runtime.RawExtension
		wantErr   string
	}{
		{name: "HcpOpenShiftCluster and ExternalAuth", resources: []runtime.RawExtension{hcpOpenShiftClusterResource(), externalAuthResource(testExternalAuthName)}},
		{name: "explicit own namespace", resources: []runtime.RawExtension{sameNamespace}},
		{name: "unsupported kind", resources: []runtime.RawExtension{hcpOpenShiftClusterResource(), identity}, wantErr: "spec.resources[1] is a UserAssignedIdentity.managedidentity.azure.com"},
		{name: "other namespace", resources: []runtime.RawExtension{otherNamespace}, wantErr: `must be in namespace "default", not "other"`},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			for _, pause := range []bool{false, true} {
				g := NewWithT(t)
				aroScope, _ := aroControlPlaneTest{resources: tc.resources}.scope(t)
				mock := &mockResourceReconciler{}
				service := newTestAROControlPlaneService(aroScope, mock)

				var err error
				if pause {
					err = service.Pause(t.Context())
				} else {
					err = service.Reconcile(t.Context())
				}
				if tc.wantErr == "" {
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(conditions.IsTrue(aroScope.ControlPlane, cplane.AROControlPlaneValidCondition)).To(BeTrue())
					continue
				}
				g.Expect(errors.Is(err, reconcile.TerminalError(nil))).To(BeTrue(), "expected a terminal error, got %v", err)
				g.Expect(errors.Is(err, errUnsupportedControlPlaneResource)).To(BeTrue())
				g.Expect(err).To(MatchError(ContainSubstring(tc.wantErr)))
				g.Expect(conditions.IsFalse(aroScope.ControlPlane, cplane.AROControlPlaneValidCondition)).To(BeTrue())
				g.Expect(mock.reconciled+mock.paused).To(BeZero(), "invalid resources must not be applied or paused")
			}
		})
	}
}

func TestAROControlPlaneService_Infrastructure(t *testing.T) {
	testcases := []struct {
		name        string
		test        aroControlPlaneTest
		expectReady bool
		wantMessage string
	}{
		{name: "missing AROCluster", test: aroControlPlaneTest{noAROCluster: true}, wantMessage: "AROCluster test-arocluster doesn't exist"},
		{name: "AROCluster without resources", test: aroControlPlaneTest{aroCluster: testAROCluster(nil)}, expectReady: true},
		{name: "AROCluster without ResourcesReady", test: aroControlPlaneTest{aroCluster: testAROCluster(nil, testResourceGroupResource)}, wantMessage: "doesn't report ResourcesReady yet"},
		{name: "AROCluster infrastructure not ready", test: aroControlPlaneTest{aroCluster: testAROCluster(ptr.To(metav1.ConditionFalse), testResourceGroupResource)}, wantMessage: "infrastructure isn't ready: infrastructure message"},
		{name: "AROCluster infrastructure ready", test: aroControlPlaneTest{}, expectReady: true},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			aroScope, _ := tc.test.scope(t)
			mock := &mockResourceReconciler{}
			service := newTestAROControlPlaneService(aroScope, mock)

			g.Expect(service.Reconcile(t.Context())).To(Succeed())
			g.Expect(service.infrastructureReady).To(Equal(tc.expectReady))
			g.Expect(service.infrastructureMessage).To(ContainSubstring(tc.wantMessage))
			if tc.expectReady {
				g.Expect(mock.reconciled).To(Equal(1))
				return
			}
			g.Expect(mock.reconciled).To(BeZero(), "the resources must not be applied before the infrastructure is ready")
			g.Expect(service.hcpClusterReady).To(BeFalse())
			g.Expect(service.kubeconfigReady).To(BeFalse())
		})
	}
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
		g.Expect(service.hcpClusterReady).To(BeFalse())
		g.Expect(service.kubeconfigReady).To(BeFalse())
		condition := conditions.Get(aroScope.ControlPlane, cplane.HcpClusterReadyCondition)
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(condition.Reason).To(Equal(hcpOpenShiftClusterNotFoundReason))
	})

	t.Run("missing HcpOpenShiftCluster API is an error", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := aroControlPlaneTest{funcs: &interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == scope.HcpClusterKindName {
					return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: aroHCPGroup, Kind: scope.HcpClusterKindName}}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}}.scope(t)
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

		err := service.Reconcile(t.Context())
		g.Expect(meta.IsNoMatchError(err)).To(BeTrue(), "expected a NoKindMatchError, got %v", err)
		g.Expect(conditions.Get(aroScope.ControlPlane, cplane.HcpClusterReadyCondition)).To(BeNil())
	})

	t.Run("HcpOpenShiftCluster ready, waiting for ASO to write the credentials", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := newTestAROControlPlaneScope(t, readyHcpOpenShiftCluster())
		service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		g.Expect(conditions.IsTrue(aroScope.ControlPlane, cplane.HcpClusterReadyCondition)).To(BeTrue())
		g.Expect(service.hcpClusterReady).To(BeTrue())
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

func TestAROControlPlaneService_ResourceTags(t *testing.T) {
	g := NewWithT(t)
	// The HcpOpenShiftCluster has a different name than the CAPI Cluster, and the AROControlPlane and the Cluster are
	// created at different times.
	aroScope, _ := aroControlPlaneTest{resources: []runtime.RawExtension{{Raw: []byte(`{
		"apiVersion": "` + testAROAPIVersion + `",
		"kind": "HcpOpenShiftCluster",
		"metadata": {"name": "` + testHcpClusterName + `"},
		"spec": {"location": "eastus", "properties": {"version": {"id": "4.21"}}, "tags": {"team": "sre"}}
	}`)}}}.scope(t)
	createdAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	aroScope.ControlPlane.CreationTimestamp = metav1.NewTime(createdAt)
	aroScope.Cluster.CreationTimestamp = metav1.NewTime(createdAt.Add(-time.Hour))
	mock := &mockResourceReconciler{}
	service := newTestAROControlPlaneService(aroScope, mock)

	for i := range 2 {
		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		hcpCluster := findResource(mock.resources, scope.HcpClusterKindName)
		g.Expect(hcpCluster).NotTo(BeNil())
		tags, _, err := unstructured.NestedStringMap(hcpCluster.Object, "spec", "tags")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(tags).To(Equal(map[string]string{
			"team": "sre",
			infrav1.ClusterTagKey(aroScope.Cluster.Name): string(infrav1.ResourceLifecycleOwned),
			"createdBy": "cluster-api-provider-azure",
			"createdAt": "2026-07-30T12:00:00Z",
		}), "reconciliation %d", i+1)
	}
}

func TestAROControlPlaneService_HcpOpenShiftClusterStatus(t *testing.T) {
	t.Run("copies the status to the control plane", func(t *testing.T) {
		g := NewWithT(t)
		hcp := readyHcpOpenShiftCluster()
		status := hcp.Object["status"].(map[string]interface{})
		status["id"] = "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.RedHatOpenShift/hcpOpenShiftClusters/test-hcp"
		status["properties"] = map[string]interface{}{
			"console": map[string]interface{}{"url": "https://console.example.com"},
			"api":     map[string]interface{}{"url": "https://api.example.com:443"},
			"version": map[string]interface{}{"id": "4.21.3"},
		}
		aroScope, _ := newTestAROControlPlaneScope(t, hcp)

		g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{}).Reconcile(t.Context())).To(Succeed())
		g.Expect(aroScope.ControlPlane.Status.ID).To(Equal(status["id"]))
		g.Expect(aroScope.ControlPlane.Status.ConsoleURL).To(Equal("https://console.example.com"))
		g.Expect(aroScope.ControlPlane.Status.APIURL).To(Equal("https://api.example.com:443"))
		g.Expect(aroScope.ControlPlane.Status.Version).To(Equal("4.21.3"))
	})

	testcases := []struct {
		name          string
		condition     map[string]interface{}
		expectReady   bool
		expectReason  string
		expectMessage string
	}{
		{name: "ready", condition: asoReady(metav1.ConditionTrue, 1, "", "", ""), expectReady: true, expectReason: scope.ProvisioningStateSucceeded},
		{name: "ready for a previous generation", condition: asoReady(metav1.ConditionTrue, 0, "", "", ""), expectReason: staleConditionReason, expectMessage: "waiting for ASO to reconcile generation 1"},
		{name: "not ready with a warning", condition: asoReady(metav1.ConditionFalse, 1, asoconditions.ConditionSeverityWarning, "Reconciling", "still provisioning"), expectReason: "Reconciling", expectMessage: "[Warning] still provisioning"},
		{name: "not ready with an error", condition: asoReady(metav1.ConditionFalse, 1, asoconditions.ConditionSeverityError, "BadRequest", "invalid version"), expectReason: "BadRequest", expectMessage: "[Error] invalid version"},
		{name: "not ready without details", condition: asoReady(metav1.ConditionFalse, 1, asoconditions.ConditionSeverityInfo, "", ""), expectReason: provisioningReason, expectMessage: "HcpOpenShiftCluster is not yet ready"},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			aroScope, _ := newTestAROControlPlaneScope(t, liveASOResource(scope.HcpClusterKindName, testHcpClusterName, map[string]interface{}{}, tc.condition))
			service := newTestAROControlPlaneService(aroScope, &mockResourceReconciler{})

			g.Expect(service.Reconcile(t.Context())).To(Succeed())
			g.Expect(service.hcpClusterReady).To(Equal(tc.expectReady))
			condition := conditions.Get(aroScope.ControlPlane, cplane.HcpClusterReadyCondition)
			g.Expect(condition).NotTo(BeNil())
			expectedStatus := metav1.ConditionFalse
			if tc.expectReady {
				expectedStatus = metav1.ConditionTrue
			}
			g.Expect(condition.Status).To(Equal(expectedStatus))
			g.Expect(condition.Reason).To(Equal(tc.expectReason))
			g.Expect(condition.Message).To(ContainSubstring(tc.expectMessage))
		})
	}
}

func TestAROControlPlaneService_ExternalAuthDeferral(t *testing.T) {
	withExternalAuth := []runtime.RawExtension{hcpOpenShiftClusterResource(), externalAuthResource(testExternalAuthName)}
	appliedKinds := func(mock *mockResourceReconciler) []string {
		var kinds []string
		for _, u := range mock.resources {
			kinds = append(kinds, u.GetKind())
		}
		return kinds
	}

	t.Run("waits for a ready node pool of its own HcpOpenShiftCluster", func(t *testing.T) {
		g := NewWithT(t)
		// Cluster B (test-hcp) has no ready node pool, while cluster A in the same namespace has one.
		aroScope, c := aroControlPlaneTest{resources: withExternalAuth, objs: []client.Object{
			readyHcpOpenShiftCluster(),
			nodePool("cluster-a-pool", "cluster-a", true),
			nodePool("test-hcp-pool", testHcpClusterName, false),
		}}.scope(t)
		mock := &mockResourceReconciler{}
		service := newTestAROControlPlaneService(aroScope, mock)

		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		g.Expect(appliedKinds(mock)).To(Equal([]string{scope.HcpClusterKindName}), "another cluster's node pool must not unblock the ExternalAuth")
		condition := conditions.Get(aroScope.ControlPlane, cplane.ExternalAuthReadyCondition)
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Reason).To(Equal(waitingForNodePoolReason))

		// B's own node pool becomes ready.
		pool := nodePool("test-hcp-pool", testHcpClusterName, false)
		g.Expect(c.Get(t.Context(), client.ObjectKeyFromObject(pool), pool)).To(Succeed())
		g.Expect(unstructured.SetNestedSlice(pool.Object, []interface{}{asoReady(metav1.ConditionTrue, 1, "", "", "")}, "status", "conditions")).To(Succeed())
		g.Expect(c.Update(t.Context(), pool)).To(Succeed())

		g.Expect(service.Reconcile(t.Context())).To(Succeed())
		g.Expect(appliedKinds(mock)).To(Equal([]string{scope.HcpClusterKindName, hcpOpenShiftClustersExternalAuthKind}))
	})

	t.Run("keeps an existing ExternalAuth without a ready node pool", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := aroControlPlaneTest{resources: withExternalAuth, objs: []client.Object{
			readyHcpOpenShiftCluster(),
			externalAuth(testExternalAuthName, asoReady(metav1.ConditionTrue, 1, "", "", "")),
		}}.scope(t)
		mock := &mockResourceReconciler{}

		g.Expect(newTestAROControlPlaneService(aroScope, mock).Reconcile(t.Context())).To(Succeed())
		g.Expect(appliedKinds(mock)).To(Equal([]string{scope.HcpClusterKindName, hcpOpenShiftClustersExternalAuthKind}), "an existing ExternalAuth must not be deleted")
		g.Expect(conditions.IsTrue(aroScope.ControlPlane, cplane.ExternalAuthReadyCondition)).To(BeTrue())
	})

	t.Run("aborts on an error reading an existing ExternalAuth", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := aroControlPlaneTest{resources: withExternalAuth, objs: []client.Object{readyHcpOpenShiftCluster()}, funcs: &interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if obj.GetObjectKind().GroupVersionKind().Kind == hcpOpenShiftClustersExternalAuthKind {
					return apierrors.NewServiceUnavailable("unavailable")
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}}.scope(t)
		mock := &mockResourceReconciler{}

		g.Expect(newTestAROControlPlaneService(aroScope, mock).Reconcile(t.Context())).To(MatchError(ContainSubstring("unavailable")))
		g.Expect(mock.reconciled).To(BeZero(), "a read error must not drop the ExternalAuth from the desired resources")
	})

	t.Run("clears the condition when the last ExternalAuth is removed", func(t *testing.T) {
		g := NewWithT(t)
		aroScope, _ := newTestAROControlPlaneScope(t, readyHcpOpenShiftCluster())
		conditions.Set(aroScope.ControlPlane, metav1.Condition{Type: cplane.ExternalAuthReadyCondition, Status: metav1.ConditionTrue, Reason: scope.ProvisioningStateSucceeded})

		g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{}).Reconcile(t.Context())).To(Succeed())
		g.Expect(conditions.Get(aroScope.ControlPlane, cplane.ExternalAuthReadyCondition)).To(BeNil())
	})
}

func TestAROControlPlaneService_ExternalAuthCondition(t *testing.T) {
	const second = "second-external-auth"
	readyPool := nodePool("pool", testHcpClusterName, true)
	testcases := []struct {
		name         string
		objs         []client.Object
		getErr       error
		expectStatus metav1.ConditionStatus
		expectReason string
		expectMsg    string
	}{
		{
			name:         "not created yet",
			expectStatus: metav1.ConditionFalse,
			expectReason: externalAuthNotFoundReason,
			expectMsg:    "ExternalAuth resource " + testExternalAuthName + " not yet created",
		},
		{
			name:         "read error",
			getErr:       apierrors.NewServiceUnavailable("unavailable"),
			expectStatus: metav1.ConditionUnknown,
			expectReason: getResourceFailedReason,
			expectMsg:    "unavailable",
		},
		{
			name: "all ready",
			objs: []client.Object{
				externalAuth(testExternalAuthName, asoReady(metav1.ConditionTrue, 1, "", "", "")),
				externalAuth(second, asoReady(metav1.ConditionTrue, 1, "", "", "")),
			},
			expectStatus: metav1.ConditionTrue,
			expectReason: scope.ProvisioningStateSucceeded,
		},
		{
			name: "a ready first entry doesn't mask a pending second one",
			objs: []client.Object{
				externalAuth(testExternalAuthName, asoReady(metav1.ConditionTrue, 1, "", "", "")),
				externalAuth(second, asoReady(metav1.ConditionFalse, 1, asoconditions.ConditionSeverityWarning, "Reconciling", "configuring")),
			},
			expectStatus: metav1.ConditionFalse,
			expectReason: "Reconciling",
			expectMsg:    second + ": [Warning] configuring",
		},
	}
	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			test := aroControlPlaneTest{
				resources: []runtime.RawExtension{hcpOpenShiftClusterResource(), externalAuthResource(testExternalAuthName), externalAuthResource(second)},
				objs:      append([]client.Object{readyHcpOpenShiftCluster(), readyPool.DeepCopy()}, tc.objs...),
			}
			if tc.getErr != nil {
				test.funcs = &interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*unstructured.Unstructured); ok && obj.GetObjectKind().GroupVersionKind().Kind == hcpOpenShiftClustersExternalAuthKind {
							return tc.getErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
				}
			}
			aroScope, _ := test.scope(t)

			g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{}).Reconcile(t.Context())).To(Succeed())
			condition := conditions.Get(aroScope.ControlPlane, cplane.ExternalAuthReadyCondition)
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(tc.expectStatus))
			g.Expect(condition.Reason).To(Equal(tc.expectReason))
			g.Expect(condition.Message).To(ContainSubstring(tc.expectMsg))
		})
	}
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
				// The API server certificate is verified with the system trust store.
				g.Expect(kubeconfig.Clusters["test-cluster"].InsecureSkipTLSVerify).To(BeFalse())
				g.Expect(kubeconfig.Clusters["test-cluster"].CertificateAuthorityData).To(BeEmpty())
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
				g.Expect(kubeconfig.Clusters["test-cluster"].CertificateAuthorityData).NotTo(BeEmpty())
				g.Expect(apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: secret.Name("test-cluster", secret.ClusterCA)}, &corev1.Secret{}))).To(BeTrue(), "CAPZ doesn't write a cluster CA Secret")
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

	// The user asked ASO to skip the HcpOpenShiftCluster.
	aroScope.ControlPlane.Spec.Resources = []runtime.RawExtension{{Raw: []byte(`{
		"apiVersion": "` + testAROAPIVersion + `",
		"kind": "HcpOpenShiftCluster",
		"metadata": {"name": "` + testHcpClusterName + `", "annotations": {"` + asoannotations.ReconcilePolicy + `": "skip"}}
	}`)}}
	mock := &mockResourceReconciler{}
	g.Expect(newTestAROControlPlaneService(aroScope, mock).Delete(t.Context())).To(Succeed())
	g.Expect(mock.deleted).To(Equal(1))
	// The desired resources let the resource reconciler distinguish the skip reconcile policy the user set, which it
	// keeps, from a pause by an earlier CAPZ version, which it removes.
	g.Expect(mock.resources).To(HaveLen(1))
	g.Expect(mock.resources[0].GetKind()).To(Equal(scope.HcpClusterKindName))
	g.Expect(mock.resources[0].GetAnnotations()).To(HaveKeyWithValue(asoannotations.ReconcilePolicy, string(asoannotations.ReconcilePolicySkip)))

	g.Expect(newTestAROControlPlaneService(aroScope, &mockResourceReconciler{deleteErr: errors.New("delete error")}).Delete(t.Context())).To(HaveOccurred())

	// A spec that can't be parsed doesn't block deletion: the resources are deleted without a desired spec, which
	// keeps every skip reconcile policy.
	aroScope.ControlPlane.Spec.Resources = []runtime.RawExtension{{Raw: []byte("not json")}}
	mock = &mockResourceReconciler{}
	g.Expect(newTestAROControlPlaneService(aroScope, mock).Delete(t.Context())).To(Succeed())
	g.Expect(mock.deleted).To(Equal(1))
	g.Expect(mock.resources).To(BeNil())
}

// mockResourceReconciler is a mock implementation of resourceReconciler for testing. It records the resources it
// was created with and how often it was called.
type mockResourceReconciler struct {
	reconcileErr error
	pauseErr     error
	deleteErr    error

	resources                   []*unstructured.Unstructured
	reconciled, paused, deleted int
}

func (m *mockResourceReconciler) Reconcile(_ context.Context) error {
	m.reconciled++
	return m.reconcileErr
}

func (m *mockResourceReconciler) Pause(_ context.Context) error {
	m.paused++
	return m.pauseErr
}

func (m *mockResourceReconciler) Delete(_ context.Context) error {
	m.deleted++
	return m.deleteErr
}
