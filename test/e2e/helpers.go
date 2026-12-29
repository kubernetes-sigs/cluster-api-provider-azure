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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/compute/armcompute/v5"
	"github.com/blang/semver"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/pkg/errors"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	typedappsv1 "k8s.io/client-go/kubernetes/typed/apps/v1"
	typedbatchv1 "k8s.io/client-go/kubernetes/typed/batch/v1"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	capi_e2e "sigs.k8s.io/cluster-api/test/e2e"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/test/framework/clusterctl"
	"sigs.k8s.io/cluster-api/test/framework/kubernetesversions"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "sigs.k8s.io/cluster-api-provider-azure/api/v1beta1"
	"sigs.k8s.io/cluster-api-provider-azure/azure"
	"sigs.k8s.io/cluster-api-provider-azure/test/e2e/internal/kubeversion"
)

const (
	sshPort                               = "22"
	deleteOperationTimeout                = 20 * time.Minute
	retryableOperationTimeout             = 30 * time.Second
	retryableDeleteOperationTimeout       = 3 * time.Minute
	retryableOperationSleepBetweenRetries = 3 * time.Second
	helmInstallTimeout                    = 3 * time.Minute
	sshConnectionTimeout                  = 30 * time.Second
)

// deploymentsClientAdapter adapts a Deployment to work with WaitForDeploymentsAvailable.
type deploymentsClientAdapter struct {
	client typedappsv1.DeploymentInterface
}

// Get fetches the deployment named by the key and updates the provided object.
func (c deploymentsClientAdapter) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	deployment, err := c.client.Get(ctx, key.Name, metav1.GetOptions{})
	if deployObj, ok := obj.(*appsv1.Deployment); ok {
		deployment.DeepCopyInto(deployObj)
	}
	return err
}

// WaitForDeploymentsAvailableInput is the input for WaitForDeploymentsAvailable.
type WaitForDeploymentsAvailableInput struct {
	Getter     framework.Getter
	Deployment *appsv1.Deployment
	Clientset  *kubernetes.Clientset
}

// WaitForDeploymentsAvailable waits until the Deployment has status.Available = True, that signals that
// all the desired replicas are in place.
// This can be used to check if Cluster API controllers installed in the management cluster are working.
func WaitForDeploymentsAvailable(ctx context.Context, input WaitForDeploymentsAvailableInput, intervals ...interface{}) {
	start := time.Now()
	namespace, name := input.Deployment.GetNamespace(), input.Deployment.GetName()
	Byf("waiting for deployment %s/%s to be available", namespace, name)
	Log("starting to wait for deployment to become available")
	Eventually(func() bool {
		key := client.ObjectKey{Namespace: namespace, Name: name}
		if err := input.Getter.Get(ctx, key, input.Deployment); err == nil {
			for _, c := range input.Deployment.Status.Conditions {
				if c.Type == appsv1.DeploymentAvailable && c.Status == corev1.ConditionTrue {
					return true
				}
			}
		}
		return false
	}, intervals...).Should(BeTrue(), func() string { return DescribeFailedDeployment(ctx, input) })
	Logf("Deployment %s/%s is now available, took %v", namespace, name, time.Since(start))
}

// GetWaitForDeploymentsAvailableInput is a convenience func to compose a WaitForDeploymentsAvailableInput
func GetWaitForDeploymentsAvailableInput(ctx context.Context, clusterProxy framework.ClusterProxy, name, namespace string, specName string) WaitForDeploymentsAvailableInput {
	Expect(clusterProxy).NotTo(BeNil())
	cl := clusterProxy.GetClient()
	clientset := clusterProxy.GetClientSet()
	var d = &appsv1.Deployment{}
	Eventually(func() error {
		return cl.Get(ctx, client.ObjectKey{Name: name, Namespace: namespace}, d)
	}, e2eConfig.GetIntervals(specName, "wait-deployment")...).Should(Succeed(), func() string {
		return describeDeploymentsInNamespace(ctx, clientset, namespace, name)
	})
	return WaitForDeploymentsAvailableInput{
		Deployment: d,
		Clientset:  clientset,
		Getter:     cl,
	}
}

// describeDeploymentsInNamespace returns a string summarizing the deployments and pods that do exist
// in the given namespace, to help debug why an expected deployment never showed up (e.g. when its
// Helm chart install via CAAPH failed).
func describeDeploymentsInNamespace(ctx context.Context, clientset *kubernetes.Clientset, namespace, name string) string {
	b := strings.Builder{}
	b.WriteString(fmt.Sprintf("Deployment %s/%s never appeared", namespace, name))
	if clientset == nil {
		b.WriteString("\nclientset is nil, so skipping output of namespace state")
		return b.String()
	}
	deployments, err := clientset.AppsV1().Deployments(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		b.WriteString(fmt.Sprintf("\nfailed to list deployments in namespace %s: %s\n", namespace, err.Error()))
	} else {
		b.WriteString(fmt.Sprintf("\nDeployments currently in namespace %s: %d\n", namespace, len(deployments.Items)))
		for i := range deployments.Items {
			dep := &deployments.Items[i]
			b.WriteString(fmt.Sprintf("  %s: replicas=%d ready=%d available=%d\n", dep.Name, dep.Status.Replicas, dep.Status.ReadyReplicas, dep.Status.AvailableReplicas))
		}
	}
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		b.WriteString(fmt.Sprintf("failed to list pods in namespace %s: %s\n", namespace, err.Error()))
	} else {
		b.WriteString(fmt.Sprintf("Pods currently in namespace %s: %d\n", namespace, len(pods.Items)))
		for i := range pods.Items {
			pod := &pods.Items[i]
			b.WriteString(fmt.Sprintf("  %s: phase=%s\n", pod.Name, pod.Status.Phase))
			for _, cs := range pod.Status.ContainerStatuses {
				if w := cs.State.Waiting; w != nil {
					b.WriteString(fmt.Sprintf("    container %s waiting: reason=%q message=%q\n", cs.Name, w.Reason, w.Message))
				}
			}
		}
	}
	return b.String()
}

// DescribeFailedDeployment returns detailed output to help debug a deployment failure in e2e.
func DescribeFailedDeployment(ctx context.Context, input WaitForDeploymentsAvailableInput) string {
	namespace, name := input.Deployment.GetNamespace(), input.Deployment.GetName()
	b := strings.Builder{}
	b.WriteString(fmt.Sprintf("Deployment %s/%s failed",
		namespace, name))
	b.WriteString(fmt.Sprintf("\nDeployment:\n%s\n", prettyPrint(input.Deployment)))
	b.WriteString(describeEvents(ctx, input.Clientset, namespace, name))
	b.WriteString(describeDeploymentPods(ctx, input.Clientset, input.Deployment))
	b.WriteString(describeEnvFromConfigMaps(ctx, input.Clientset, input.Deployment))
	return b.String()
}

// describeEnvFromConfigMaps returns a string summarizing the keys of any ConfigMaps referenced via
// envFrom by the deployment's containers. This surfaces misconfigured env sources such as the
// tigera-operator "kubernetes-services-endpoint" ConfigMap being populated with "<no value>" when
// the Helm chart is rendered before the cluster controlPlaneEndpoint is set.
//
// To avoid leaking private configuration or mistakenly stored credentials into test failure output,
// only each key's state is reported ("empty", "<no value>" or "set") and never the actual value.
// Secret envFrom sources are not inspected at all.
func describeEnvFromConfigMaps(ctx context.Context, clientset *kubernetes.Clientset, deployment *appsv1.Deployment) string {
	b := strings.Builder{}
	if clientset == nil {
		return b.String()
	}
	namespace := deployment.GetNamespace()
	seen := map[string]bool{}
	containers := append([]corev1.Container{}, deployment.Spec.Template.Spec.InitContainers...)
	containers = append(containers, deployment.Spec.Template.Spec.Containers...)
	for _, c := range containers {
		for _, ef := range c.EnvFrom {
			if ef.ConfigMapRef == nil || seen[ef.ConfigMapRef.Name] {
				continue
			}
			seen[ef.ConfigMapRef.Name] = true
			name := ef.ConfigMapRef.Name
			cm, err := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				b.WriteString(fmt.Sprintf("\nenvFrom ConfigMap %s/%s: failed to get: %s\n", namespace, name, err.Error()))
				continue
			}
			b.WriteString(fmt.Sprintf("\nenvFrom ConfigMap %s/%s keys:\n", namespace, name))
			for k, v := range cm.Data {
				b.WriteString(fmt.Sprintf("  %s: %s\n", k, envValueState(v)))
			}
		}
	}
	return b.String()
}

// envValueState reports the state of an env value without exposing the value itself, so that private
// configuration or credentials are not copied into test failure output. It distinguishes the
// "<no value>" placeholder (baked in by a Helm render before its templated source was populated) and
// empty values from any other set value.
func envValueState(v string) string {
	switch v {
	case "":
		return "empty"
	case "<no value>":
		return "<no value>"
	default:
		return "set"
	}
}

// describeDeploymentPods returns a string summarizing the pods owned by the given deployment,
// including their phase, container statuses (e.g. ImagePullBackOff, CrashLoopBackOff) and related
// events. This helps debug why a deployment never becomes available.
func describeDeploymentPods(ctx context.Context, clientset *kubernetes.Clientset, deployment *appsv1.Deployment) string {
	b := strings.Builder{}
	if clientset == nil {
		b.WriteString("clientset is nil, so skipping output of deployment pods")
		return b.String()
	}
	namespace := deployment.GetNamespace()
	selector, err := metav1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		b.WriteString(fmt.Sprintf("\nfailed to build pod selector for deployment %s/%s: %s\n", namespace, deployment.GetName(), err.Error()))
		return b.String()
	}
	pods, err := clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		b.WriteString(fmt.Sprintf("\nfailed to list pods for deployment %s/%s: %s\n", namespace, deployment.GetName(), err.Error()))
		return b.String()
	}
	b.WriteString(fmt.Sprintf("\nPods for deployment %s/%s (matching %q):\n", namespace, deployment.GetName(), selector.String()))
	if len(pods.Items) == 0 {
		b.WriteString("no pods found\n")
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		b.WriteString(fmt.Sprintf("\nPod %s/%s: phase=%s node=%q\n", pod.Namespace, pod.Name, pod.Status.Phase, pod.Spec.NodeName))
		for _, cond := range pod.Status.Conditions {
			b.WriteString(fmt.Sprintf("  condition %s=%s reason=%q message=%q\n", cond.Type, cond.Status, cond.Reason, cond.Message))
		}
		for _, cs := range pod.Status.ContainerStatuses {
			b.WriteString(fmt.Sprintf("  container %s: ready=%t restartCount=%d\n", cs.Name, cs.Ready, cs.RestartCount))
			if w := cs.State.Waiting; w != nil {
				b.WriteString(fmt.Sprintf("    waiting: reason=%q message=%q\n", w.Reason, w.Message))
			}
			if t := cs.State.Terminated; t != nil {
				b.WriteString(fmt.Sprintf("    terminated: reason=%q exitCode=%d message=%q\n", t.Reason, t.ExitCode, t.Message))
			}
		}
		b.WriteString(describeEvents(ctx, clientset, pod.Namespace, pod.Name))
	}
	return b.String()
}

// jobsClientAdapter adapts a Job to work with WaitForJobAvailable.
type jobsClientAdapter struct {
	client typedbatchv1.JobInterface
}

// Get fetches the job named by the key and updates the provided object.
func (c jobsClientAdapter) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	job, err := c.client.Get(ctx, key.Name, metav1.GetOptions{})
	if jobObj, ok := obj.(*batchv1.Job); ok {
		job.DeepCopyInto(jobObj)
	}
	return err
}

// WaitForJobCompleteInput is the input for WaitForJobComplete.
type WaitForJobCompleteInput struct {
	Getter    framework.Getter
	Job       *batchv1.Job
	Clientset *kubernetes.Clientset
}

// WaitForJobComplete waits until the Job completes with at least one success.
func WaitForJobComplete(ctx context.Context, input WaitForJobCompleteInput, intervals ...interface{}) {
	start := time.Now()
	namespace, name := input.Job.GetNamespace(), input.Job.GetName()
	Byf("waiting for job %s/%s to be complete", namespace, name)
	Logf("waiting for job %s/%s to be complete", namespace, name)
	Eventually(func() bool {
		key := client.ObjectKey{Namespace: namespace, Name: name}
		if err := input.Getter.Get(ctx, key, input.Job); err == nil {
			for _, c := range input.Job.Status.Conditions {
				if c.Type == batchv1.JobComplete && c.Status == corev1.ConditionTrue {
					return input.Job.Status.Succeeded > 0
				}
			}
		}
		return false
	}, intervals...).Should(BeTrue(), func() string { return DescribeFailedJob(ctx, input) })
	Logf("job %s/%s is complete, took %v", namespace, name, time.Since(start))
}

// DescribeFailedJob returns a string with information to help debug a failed job.
func DescribeFailedJob(ctx context.Context, input WaitForJobCompleteInput) string {
	namespace, name := input.Job.GetNamespace(), input.Job.GetName()
	b := strings.Builder{}
	b.WriteString(fmt.Sprintf("Job %s/%s failed",
		namespace, name))
	b.WriteString(fmt.Sprintf("\nJob:\n%s\n", prettyPrint(input.Job)))
	b.WriteString(describeEvents(ctx, input.Clientset, namespace, name))
	b.WriteString(getJobPodLogs(ctx, input))
	return b.String()
}

func getJobPodLogs(ctx context.Context, input WaitForJobCompleteInput) string {
	podsClient := input.Clientset.CoreV1().Pods(input.Job.GetNamespace())
	pods, err := podsClient.List(ctx, metav1.ListOptions{LabelSelector: fmt.Sprintf("job-name=%s", input.Job.GetName())})
	if err != nil {
		return err.Error()
	}
	logs := make(map[string]string, len(pods.Items))
	for _, pod := range pods.Items {
		logs[pod.Name] = getPodLogs(ctx, input.Clientset, pod)
	}
	b := strings.Builder{}
	var lastLog string
	for podName, log := range logs {
		b.WriteString(fmt.Sprintf("\nLogs for pod %s:\n", podName))
		if logsAreSimilar(lastLog, log) {
			b.WriteString("(Omitted because of similarity to previous pod's logs.)")
		} else {
			b.WriteString(log)
		}
		lastLog = log
	}
	return b.String()
}

// logsAreSimilar compares two multi-line strings and returns true if at least 90% of the lines match.
func logsAreSimilar(a, b string) bool {
	if a == "" {
		return false
	}
	a1 := strings.Split(a, "\n")
	b1 := strings.Split(b, "\n")
	for i := len(a1) - 1; i >= 0; i-- {
		for _, v := range b1 {
			if a1[i] == v {
				a1 = append(a1[:i], a1[i+1:]...)
				break
			}
		}
	}
	return float32(len(a1))/float32(len(b1)) < 0.1
}

// servicesClientAdapter adapts a Service to work with WaitForServicesAvailable.
type servicesClientAdapter struct {
	client typedcorev1.ServiceInterface
}

// Get fetches the service named by the key and updates the provided object.
func (c servicesClientAdapter) Get(ctx context.Context, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	service, err := c.client.Get(ctx, key.Name, metav1.GetOptions{})
	if serviceObj, ok := obj.(*corev1.Service); ok {
		service.DeepCopyInto(serviceObj)
	}
	return err
}

// WaitForDaemonsetInput is the input for WaitForDaemonset.
type WaitForDaemonsetInput struct {
	Getter    framework.Getter
	DaemonSet *appsv1.DaemonSet
	Clientset *kubernetes.Clientset
}

// WaitForDaemonset retries during E2E until a daemonset's pods are all Running.
func WaitForDaemonset(ctx context.Context, input WaitForDaemonsetInput, intervals ...interface{}) {
	start := time.Now()
	namespace, name := input.DaemonSet.GetNamespace(), input.DaemonSet.GetName()
	Eventually(func() bool {
		key := client.ObjectKey{Namespace: namespace, Name: name}
		if err := input.Getter.Get(ctx, key, input.DaemonSet); err == nil {
			if input.DaemonSet.Status.DesiredNumberScheduled > 0 {
				Byf("waiting for %d daemonset %s/%s pods to be Running", input.DaemonSet.Status.DesiredNumberScheduled, namespace, name)
				if input.DaemonSet.Status.DesiredNumberScheduled == input.DaemonSet.Status.NumberReady {
					Logf("%d daemonset %s/%s pods are running, took %v", input.DaemonSet.Status.NumberReady, namespace, name, time.Since(start))
					return true
				}
			} else {
				Byf("daemonset %s/%s has no schedulable nodes, will skip", namespace, name)
				return true
			}
		}
		return false
	}, intervals...).Should(BeTrue(), func() string { return DescribeFailedDaemonset(ctx, input) })
}

// WaitForDaemonsets retries during E2E until all daemonsets pods are all Running.
func WaitForDaemonsets(ctx context.Context, clusterProxy framework.ClusterProxy, _ string, intervals ...interface{}) {
	Expect(clusterProxy).NotTo(BeNil())
	cl := clusterProxy.GetClient()
	var dsList = &appsv1.DaemonSetList{}
	Eventually(func() error {
		return cl.List(ctx, dsList)
	}, intervals...).Should(Succeed())
	for i := range dsList.Items {
		waitForDaemonsetInput := WaitForDaemonsetInput{
			DaemonSet: &dsList.Items[i],
			Clientset: clusterProxy.GetClientSet(),
			Getter:    cl,
		}
		WaitForDaemonset(ctx, waitForDaemonsetInput, intervals...)
	}
}

// DescribeFailedDaemonset returns detailed output to help debug a daemonset failure in e2e.
func DescribeFailedDaemonset(ctx context.Context, input WaitForDaemonsetInput) string {
	namespace, name := input.DaemonSet.GetNamespace(), input.DaemonSet.GetName()
	b := strings.Builder{}
	b.WriteString(fmt.Sprintf("Service %s/%s failed",
		namespace, name))
	b.WriteString(fmt.Sprintf("\nService:\n%s\n", prettyPrint(input.DaemonSet)))
	b.WriteString(describeEvents(ctx, input.Clientset, namespace, name))
	return b.String()
}

// WaitForServiceAvailableInput is the input for WaitForServiceAvailable.
type WaitForServiceAvailableInput struct {
	Getter    framework.Getter
	Service   *corev1.Service
	Clientset *kubernetes.Clientset
}

// WaitForServiceAvailable waits until the Service has an IP address available on each Ingress.
func WaitForServiceAvailable(ctx context.Context, input WaitForServiceAvailableInput, intervals ...interface{}) {
	start := time.Now()
	namespace, name := input.Service.GetNamespace(), input.Service.GetName()
	Byf("waiting for service %s/%s to be available", namespace, name)
	Logf("waiting for service %s/%s to be available", namespace, name)
	Eventually(func() bool {
		key := client.ObjectKey{Namespace: namespace, Name: name}
		if err := input.Getter.Get(ctx, key, input.Service); err == nil {
			ingress := input.Service.Status.LoadBalancer.Ingress
			if len(ingress) > 0 {
				for _, i := range ingress {
					if net.ParseIP(i.IP) == nil {
						return false
					}
				}
				return true
			}
		}
		return false
	}, intervals...).Should(BeTrue(), func() string { return DescribeFailedService(ctx, input) })
	Logf("service %s/%s is available, took %v", namespace, name, time.Since(start))
}

// DescribeFailedService returns a string with information to help debug a failed service.
func DescribeFailedService(ctx context.Context, input WaitForServiceAvailableInput) string {
	namespace, name := input.Service.GetNamespace(), input.Service.GetName()
	b := strings.Builder{}
	b.WriteString(fmt.Sprintf("Service %s/%s failed",
		namespace, name))
	b.WriteString(fmt.Sprintf("\nService:\n%s\n", prettyPrint(input.Service)))
	b.WriteString(describeEvents(ctx, input.Clientset, namespace, name))
	return b.String()
}

// describeEvents returns a string summarizing recent events involving the named object(s).
func describeEvents(ctx context.Context, clientset *kubernetes.Clientset, namespace, name string) string {
	b := strings.Builder{}
	if clientset == nil {
		b.WriteString("clientset is nil, so skipping output of relevant events")
	} else {
		opts := metav1.ListOptions{
			FieldSelector: fmt.Sprintf("involvedObject.name=%s", name),
			Limit:         20,
		}
		evts, err := clientset.CoreV1().Events(namespace).List(ctx, opts)
		if err != nil {
			b.WriteString(err.Error())
		} else {
			w := tabwriter.NewWriter(&b, 0, 4, 2, ' ', tabwriter.FilterHTML)
			fmt.Fprintln(w, "LAST SEEN\tTYPE\tREASON\tOBJECT\tMESSAGE")
			for _, e := range evts.Items {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s/%s\t%s\n", e.LastTimestamp, e.Type, e.Reason,
					strings.ToLower(e.InvolvedObject.Kind), e.InvolvedObject.Name, e.Message)
			}
			if err = w.Flush(); err != nil {
				b.WriteString(err.Error())
			}
		}
	}
	return b.String()
}

// prettyPrint returns a formatted JSON version of the object given.
func prettyPrint(v interface{}) string {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err.Error()
	}
	return string(b)
}

// getAvailabilityZonesForRegion uses zone information in availableZonesPerLocation.json
// and returns the number of availability zones per region that would support the VM type used for e2e tests.
// will return an error if the region isn't recognized
// availableZonesPerLocation.json was generated by
// az vm list-skus -r "virtualMachines"  -z | jq 'map({(.locationInfo[0].location + "_" + .name): .locationInfo[0].zones}) | add' > availableZonesPerLocation.json
func getAvailabilityZonesForRegion(location string, size string) ([]string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	file, err := os.ReadFile(filepath.Join(wd, "data", "availableZonesPerLocation.json"))
	if err != nil {
		return nil, err
	}
	var data map[string][]string

	if err := json.Unmarshal(file, &data); err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%s_%s", location, size)

	return data[key], nil
}

// logCheckpoint prints a message indicating the start or end of the current test spec,
// including which Ginkgo node it's running on.
//
// Example output:
//
//	INFO: "With 1 worker node" started at Tue, 22 Sep 2020 13:19:08 PDT on Ginkgo node 2 of 3
//	INFO: "With 1 worker node" ran for 18m34s on Ginkgo node 2 of 3
func logCheckpoint(specTimes map[string]time.Time) {
	text := CurrentSpecReport().LeafNodeText
	start, started := specTimes[text]
	suiteConfig, reporterConfig := GinkgoConfiguration()
	if !started {
		start = time.Now()
		specTimes[text] = start
		fmt.Fprintf(GinkgoWriter, "INFO: \"%s\" started at %s on Ginkgo node %d of %d and junit test report to file %s\n", text,
			start.Format(time.RFC1123), GinkgoParallelProcess(), suiteConfig.ParallelTotal, reporterConfig.JUnitReport)
	} else {
		elapsed := time.Since(start)
		fmt.Fprintf(GinkgoWriter, "INFO: \"%s\" ran for %s on Ginkgo node %d of %d and reported junit test to file %s\n", text,
			elapsed.Round(time.Second), GinkgoParallelProcess(), suiteConfig.ParallelTotal, reporterConfig.JUnitReport)
	}
}

// getClusterName gets the cluster name for the test cluster
// and sets the environment variables that depend on it.
func getClusterName(prefix, specName string) string {
	clusterName := os.Getenv("CLUSTER_NAME")
	if clusterName == "" {
		clusterName = fmt.Sprintf("%s-%s", prefix, specName)
	}
	fmt.Fprintf(GinkgoWriter, "INFO: Cluster name is %s\n", clusterName)

	Expect(os.Setenv(AzureResourceGroup, clusterName)).To(Succeed())
	Expect(os.Setenv(AzureVNetName, fmt.Sprintf("%s-vnet", clusterName))).To(Succeed())
	return clusterName
}

// getProxiedSSHClient creates a SSH client object that connects to a target node
// proxied through a control plane node.
func getProxiedSSHClient(controlPlaneEndpoint, hostname, port string, ioTimeout time.Duration) (*ssh.Client, error) {
	config, err := newSSHConfig()
	if err != nil {
		return nil, err
	}

	// Init a client connection to a control plane node via the public load balancer
	dialer := &net.Dialer{Timeout: config.Timeout}
	c, err := dialer.DialContext(context.Background(), "tcp", fmt.Sprintf("%s:%s", controlPlaneEndpoint, port))
	if err != nil {
		return nil, errors.Wrapf(err, "dialing public load balancer at %s", controlPlaneEndpoint)
	}
	err = c.SetDeadline(time.Now().Add(ioTimeout))
	if err != nil {
		return nil, errors.Wrapf(err, "setting timeout for connection to public load balancer at %s", controlPlaneEndpoint)
	}
	conn, chans, reqs, err := ssh.NewClientConn(c, fmt.Sprintf("%s:%s", controlPlaneEndpoint, port), config)
	if err != nil {
		return nil, errors.Wrapf(err, "connecting to public load balancer at %s", controlPlaneEndpoint)
	}
	lbClient := ssh.NewClient(conn, chans, reqs)

	// Init a connection from the control plane to the target node
	c, err = lbClient.Dial("tcp", fmt.Sprintf("%s:%s", hostname, port))
	if err != nil {
		return nil, errors.Wrapf(err, "dialing from control plane to target node at %s", hostname)
	}

	// Establish an authenticated SSH conn over the client -> control plane -> target transport
	conn, chans, reqs, err = ssh.NewClientConn(c, hostname, config)
	if err != nil {
		return nil, errors.Wrap(err, "getting a new SSH client connection")
	}
	client := ssh.NewClient(conn, chans, reqs)
	return client, nil
}

// execOnHost runs the specified command directly on a node's host, using a SSH connection
// proxied through a control plane host and copies the output to a file.
func execOnHost(controlPlaneEndpoint, hostname, port string, ioTimeout time.Duration, f io.Writer, command string,
	args ...string) error {
	client, err := getProxiedSSHClient(controlPlaneEndpoint, hostname, port, ioTimeout)
	if err != nil {
		return err
	}

	session, err := client.NewSession()
	if err != nil {
		return errors.Wrap(err, "opening SSH session")
	}
	defer session.Close()

	// Run the command and write the captured stdout to the file
	var stderrBuf bytes.Buffer
	session.Stdout = f
	session.Stderr = &stderrBuf
	if len(args) > 0 {
		command += " " + strings.Join(args, " ")
	}
	if err = session.Run(command); err != nil {
		return fmt.Errorf("running command %q: %w, stderr: %s", command, err, strings.TrimSpace(stderrBuf.String()))
	}

	return nil
}

// sftpCopyFile copies a file from a node to the specified destination, using a SSH connection
// proxied through a control plane node.
func sftpCopyFile(controlPlaneEndpoint, hostname, port string, ioTimeout time.Duration, sourcePath, destPath string) error {
	Logf("Attempting to copy file %s on node %s to %s", sourcePath, hostname, destPath)

	client, err := getProxiedSSHClient(controlPlaneEndpoint, hostname, port, ioTimeout)
	if err != nil {
		return err
	}

	sftp, err := sftp.NewClient(client)
	if err != nil {
		return errors.Wrapf(err, "getting a new sftp client connection")
	}
	defer sftp.Close()

	// copy file
	sourceFile, err := sftp.Open(sourcePath)
	if err != nil {
		return errors.Wrapf(err, "opening file %s on node %s", sourcePath, hostname)
	}
	defer sourceFile.Close()

	destFile, err := os.Create(destPath)
	if err != nil {
		return errors.Wrapf(err, "creating file %s on locally", sourcePath)
	}
	defer destFile.Close()

	_, err = sourceFile.WriteTo(destFile)
	if err != nil {
		return errors.Wrapf(err, "writing to %s", destPath)
	}

	return nil
}

// fileOnHost creates the specified path, including parent directories if needed.
func fileOnHost(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), os.ModePerm); err != nil {
		return nil, err
	}
	return os.Create(path)
}

// newSSHConfig returns an SSH config for a workload cluster in the current e2e test run.
func newSSHConfig() (*ssh.ClientConfig, error) {
	// find private key file used for e2e workload cluster
	keyfile := os.Getenv("AZURE_SSH_PUBLIC_KEY_FILE")
	if len(keyfile) > 4 && strings.HasSuffix(keyfile, "pub") {
		keyfile = keyfile[:(len(keyfile) - 4)]
	}
	if keyfile == "" {
		keyfile = ".sshkey"
	}
	if _, err := os.Stat(keyfile); os.IsNotExist(err) {
		if !filepath.IsAbs(keyfile) {
			// current working directory may be test/e2e, so look in the project root
			keyfile = filepath.Join("..", "..", keyfile)
		}
	}

	pubkey, err := publicKeyFile(keyfile)
	if err != nil {
		return nil, err
	}
	sshConfig := ssh.ClientConfig{
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // Non-production code
		User:            azure.DefaultUserName,
		Auth:            []ssh.AuthMethod{pubkey},
		Timeout:         sshConnectionTimeout,
	}
	return &sshConfig, nil
}

// publicKeyFile parses and returns the public key from the specified private key file.
func publicKeyFile(file string) (ssh.AuthMethod, error) {
	buffer, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(buffer)
	if err != nil {
		return nil, err
	}
	return ssh.PublicKeys(signer), nil
}

// resolveCIVersion resolves kubernetes version labels (e.g. latest, latest-1.xx) to the corresponding CI version numbers.
// Go implementation of https://github.com/kubernetes-sigs/cluster-api/blob/d1dc87d5df3ab12a15ae5b63e50541a191b7fec4/scripts/ci-e2e-lib.sh#L75-L95.
func resolveCIVersion(label string) (string, error) {
	if ciVersion, ok := os.LookupEnv("CI_VERSION"); ok {
		return ciVersion, nil
	}
	if strings.HasPrefix(label, "latest") {
		if kubernetesVersion, err := latestCIVersion(label); err == nil {
			return kubernetesVersion, nil
		}
	}

	// default to https://dl.k8s.io/ci/latest.txt if the label can't be resolved
	return kubernetesversions.LatestCIRelease()
}

// latestCIVersion returns the latest CI version of a given label in the form of latest-1.xx.
func latestCIVersion(label string) (string, error) {
	ctx := context.TODO()
	ciVersionURL := fmt.Sprintf("https://dl.k8s.io/ci/%s.txt", label)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ciVersionURL, http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(b)), nil
}

// resolveKubetestRepoListPath will set the correct repo list for Windows:
// - if WIN_REPO_URL is set use the custom file downloaded via makefile
// - if CI version is "latest" do not set repo list since they are not needed K8s v1.24+
// - if CI version is  "latest-1.xx" will compare values and use correct repoList
// - if standard version will compare values and use correct repoList
// - if unable to determine version falls back to using latest
func resolveKubetestRepoListPath(version string, path string) (string, error) {
	if _, ok := os.LookupEnv("WIN_REPO_URL"); ok {
		return filepath.Join(path, "custom-repo-list.yaml"), nil
	}

	if version == "latest" {
		return "", nil
	}

	version = strings.TrimPrefix(version, "latest-")
	currentVersion, err := semver.ParseTolerant(version)
	if err != nil {
		return "", err
	}

	v124, err := semver.Make("1.24.0-alpha.0.0")
	if err != nil {
		return "", err
	}

	if currentVersion.GT(v124) {
		return "", nil
	}

	// - prior to K8s v1.21 repo-list-k8sprow.yaml should be used
	//   since all test images need to come from k8sprow.azurecr.io
	// - starting with K8s v1.24 repo lists repo list is not needed
	// - use repo-list.yaml for everything in between which has only
	//   some images in k8sprow.azurecr.io

	return filepath.Join(path, "repo-list.yaml"), nil
}

// resolveKubernetesVersions looks at Kubernetes versions set as variables in the e2e config and sets them to a valid k8s version
// that has an existing capi offer image available. For example, if the version is "stable-1.22", the function will set it to the latest 1.22 version that has a published reference image.
func resolveKubernetesVersions(config *clusterctl.E2EConfig) {
	ctx := context.TODO()
	galleryLocation := os.Getenv("CAPZ_GALLERY_LOCATION")
	if galleryLocation == "" {
		galleryLocation = os.Getenv(AzureLocation)
	}
	linuxVersions := getVersionsInCommunityGallery(ctx, galleryLocation, azure.DefaultPublicGalleryName, azure.DefaultLinuxGalleryImageName)

	var versions semver.Versions

	// Check if Windows testing is explicitly disabled via TEST_WINDOWS environment variable
	testWindows := os.Getenv("TEST_WINDOWS")
	windowsRequired := testWindows == "true"

	if windowsRequired {
		windowsVersions := getVersionsInCommunityGallery(ctx, galleryLocation, azure.DefaultPublicGalleryName, azure.DefaultWindowsGalleryImageName)
		for k, v := range linuxVersions {
			if _, ok := windowsVersions[k]; ok {
				versions = append(versions, v)
			}
		}
		Logf("Windows machines required, using intersection of Linux and Windows versions")
	} else {
		for _, v := range linuxVersions {
			versions = append(versions, v)
		}
		Logf("No Windows machines required, using Linux versions only")
	}

	// Skip KUBERNETES_VERSION validation against gallery images when CAPZ_GALLERY_VERSION is set.
	// This allows testing custom-built Kubernetes components (e.g., DALEC builds) with a version
	// that doesn't exist in the community gallery, while using a different base node image.
	if config.HasVariable(capi_e2e.KubernetesVersion) {
		if _, hasGalleryVersion := os.LookupEnv("CAPZ_GALLERY_VERSION"); !hasGalleryVersion {
			resolveKubernetesVersion(config, versions, capi_e2e.KubernetesVersion)
		} else {
			Logf("Skipping KUBERNETES_VERSION validation: CAPZ_GALLERY_VERSION is set, using explicit gallery image version")
		}
	}
	if config.HasVariable(capi_e2e.KubernetesVersionUpgradeFrom) {
		resolveKubernetesVersion(config, versions, capi_e2e.KubernetesVersionUpgradeFrom)
	}
	if config.HasVariable(capi_e2e.KubernetesVersionUpgradeTo) {
		resolveKubernetesVersion(config, versions, capi_e2e.KubernetesVersionUpgradeTo)
	}
}

func resolveKubernetesVersion(config *clusterctl.E2EConfig, versions semver.Versions, varName string) {
	resolveVariable(config, varName, getLatestVersionForMinor(config.MustGetVariable(varName), versions, "capi offer"))
}

func resolveVariable(config *clusterctl.E2EConfig, varName, v string) {
	oldVersion := config.MustGetVariable(varName)
	if _, ok := os.LookupEnv(varName); ok {
		Expect(os.Setenv(varName, v)).To(Succeed())
	}
	config.Variables[varName] = v
	Logf("Resolved %s (set to %s) to %s", varName, oldVersion, v)
}

func getVersionsInCommunityGallery(ctx context.Context, location, galleryName, image string) map[string]semver.Version {
	versions, err := listVersionsInCommunityGallery(ctx, location, galleryName, image)
	Expect(err).NotTo(HaveOccurred())
	return versions
}

func listVersionsInCommunityGallery(ctx context.Context, location, galleryName, image string) (map[string]semver.Version, error) {
	Logf("Getting versions for image %q in community gallery %q in location %q", image, galleryName, location)
	versions := make(map[string]semver.Version)

	cred, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create a default credential")
	}
	communityGalleryImageVersionsClient, err := armcompute.NewCommunityGalleryImageVersionsClient(getSubscriptionID(Default), cred, nil)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create a community gallery image versions client")
	}

	pager := communityGalleryImageVersionsClient.NewListPager(location, galleryName, image, nil)
	for pager.More() {
		resp, err := pager.NextPage(ctx)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to list versions for image %q in community gallery %q in location %q", image, galleryName, location)
		}
		for _, version := range resp.Value {
			if version == nil || version.Name == nil {
				continue
			}
			parsedVersion, err := semver.Parse(*version.Name)
			if err != nil {
				Logf("Ignoring version %q for image %q in community gallery %q in location %q: %v", *version.Name, image, galleryName, location, err)
				continue
			}
			versions[*version.Name] = parsedVersion
		}
	}

	return versions, nil
}

// getLatestVersionForMinor gets the latest available patch version in the provided list of sku versions that corresponds to the provided k8s version.
func getLatestVersionForMinor(version string, versions semver.Versions, imagesSource string) string {
	isStable, match := kubeversion.ValidateStableReleaseString(version)
	if isStable {
		// if the version is in the format "stable-1.21", we find the latest 1.21.x version.
		major, err := strconv.ParseUint(match[1], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		minor, err := strconv.ParseUint(match[2], 10, 64)
		Expect(err).NotTo(HaveOccurred())
		semver.Sort(versions)
		for i := len(versions) - 1; i >= 0; i-- {
			if versions[i].Major == major && versions[i].Minor == minor {
				version = "v" + versions[i].String()
				break
			}
		}
	} else if v, err := semver.ParseTolerant(version); err == nil {
		if len(v.Pre) == 0 {
			// if the version is in the format "v1.21.2", we make sure we have an existing image for it.
			Expect(versions).To(ContainElement(v), fmt.Sprintf("Provided Kubernetes version %s does not have a corresponding VM image in the %q", version, imagesSource))
		}
	}
	// otherwise, we just return the version as-is. This allows for versions in other formats, such as "latest" or "latest-1.21".
	return version
}

// getPodLogs returns the logs of a pod, or an error in string format.
func getPodLogs(ctx context.Context, clientset *kubernetes.Clientset, pod corev1.Pod) string {
	req := clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{})
	logs, err := req.Stream(ctx)
	if err != nil {
		return fmt.Sprintf("error streaming logs for pod %s: %v", pod.Name, err)
	}
	defer logs.Close()

	b := new(bytes.Buffer)
	if _, err = io.Copy(b, logs); err != nil {
		return fmt.Sprintf("error copying logs for pod %s: %v", pod.Name, err)
	}
	return b.String()
}

func getSubscriptionID(g Gomega) string {
	subscriptionID := os.Getenv("AZURE_SUBSCRIPTION_ID")
	g.Expect(subscriptionID).NotTo(BeEmpty())
	return subscriptionID
}

const (
	caInjectionAnnotation           = "cert-manager.io/inject-ca-from"
	webhookRefreshAnnotation        = "e2e.infrastructure.cluster.x-k8s.io/webhook-refreshed-at"
	azureClusterMutatingWebhook     = "default.azurecluster.infrastructure.cluster.x-k8s.io"
	azureClusterValidatingWebhook   = "validation.azurecluster.infrastructure.cluster.x-k8s.io"
	helmChartProxyMutatingWebhook   = "helmchartproxy.kb.io"
	helmChartProxyValidatingWebhook = "vhelmchartproxy.kb.io"
)

// ensureWebhooksReady refreshes the CA-injected webhook configurations and
// checks AzureCluster and HelmChartProxy admission.
// A populated CA bundle does not mean kube-apiserver is using it yet.
func ensureWebhooksReady(ctx context.Context, c client.Client) {
	refreshWebhooksAfterCAInjection(ctx, c)

	for _, probe := range []struct {
		provider string
		webhooks []string
		run      func(context.Context, client.Client) error
	}{
		{provider: "CAPZ", webhooks: []string{azureClusterMutatingWebhook, azureClusterValidatingWebhook}, run: probeCAPZWebhooks},
		{provider: "CAAPH", webhooks: []string{helmChartProxyMutatingWebhook, helmChartProxyValidatingWebhook}, run: probeCAAPHWebhooks},
	} {
		Byf("Verifying kube-apiserver can call the %s webhooks", probe.provider)
		Eventually(ctx, func(ctx context.Context) error {
			err := probe.run(ctx, c)
			if isWebhookCallError(err, probe.webhooks...) {
				Logf("Refreshing webhook configurations after a failed %s webhook call: %v", probe.provider, err)
				if refreshErr := refreshWebhookConfigurations(ctx, c); refreshErr != nil {
					return fmt.Errorf("%w; refreshing webhook configurations: %w", err, refreshErr)
				}
			}
			return err
		}, 5*time.Minute, 5*time.Second).Should(Succeed(), "kube-apiserver could not call the %s webhooks", probe.provider)
	}
}

// refreshWebhooksAfterCAInjection waits for CA injection and then updates every
// CA-injected webhook configuration once. kube-apiserver can keep calling a
// webhook with the configuration it cached before the CA was injected until
// that configuration is updated again. This covers every provider, including
// the ones whose webhooks are not probed. It does not depend on provider
// versions, so it is safe on management clusters running older releases.
func refreshWebhooksAfterCAInjection(ctx context.Context, c client.Client) {
	waitForWebhookCAInjection(ctx, c)

	By("Refreshing CA-injected webhook configurations in kube-apiserver")
	Eventually(ctx, func(ctx context.Context) error {
		return refreshWebhookConfigurations(ctx, c)
	}, time.Minute, 5*time.Second).Should(Succeed(), "failed to refresh CA-injected webhook configurations")
}

// probeCAPZWebhooks dry-runs an AzureCluster create that the CAPZ validator
// should reject for a missing identityRef.
func probeCAPZWebhooks(ctx context.Context, c client.Client) error {
	probe := &infrav1.AzureCluster{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "webhook-probe-",
			Namespace:    metav1.NamespaceDefault,
		},
	}
	err := c.Create(ctx, probe, client.DryRunAll)
	if err == nil {
		return errors.New("dry-run AzureCluster create unexpectedly succeeded without spec.identityRef")
	}
	var apiStatus apierrors.APIStatus
	if !errors.As(err, &apiStatus) {
		return err
	}
	status := apiStatus.Status()
	if status.Code != http.StatusUnprocessableEntity || status.Reason != metav1.StatusReasonInvalid || status.Details == nil ||
		!strings.HasPrefix(status.Message, fmt.Sprintf("admission webhook %q denied the request:", azureClusterValidatingWebhook)) {
		return err
	}
	for _, cause := range status.Details.Causes {
		if cause.Type == metav1.CauseTypeFieldValueRequired && cause.Field == "spec.identityRef" {
			return nil
		}
	}
	return err
}

// probeCAAPHWebhooks dry-runs a HelmChartProxy create that the CAAPH validator
// should reject for a repoURL that is not a URL.
func probeCAAPHWebhooks(ctx context.Context, c client.Client) error {
	probe := &unstructured.Unstructured{}
	probe.SetAPIVersion("addons.cluster.x-k8s.io/v1alpha1")
	probe.SetKind("HelmChartProxy")
	probe.SetGenerateName("webhook-probe-")
	probe.SetNamespace(metav1.NamespaceDefault)
	if err := unstructured.SetNestedMap(probe.Object, map[string]any{
		"chartName":       "webhook-probe",
		"repoURL":         "not-a-url",
		"clusterSelector": map[string]any{},
	}, "spec"); err != nil {
		return err
	}
	err := c.Create(ctx, probe, client.DryRunAll)
	if err == nil {
		return errors.New("dry-run HelmChartProxy create unexpectedly succeeded with an invalid repoURL")
	}
	var apiStatus apierrors.APIStatus
	if !errors.As(err, &apiStatus) {
		return err
	}
	// The wording of the denial is CAAPH's to change, so only its origin is checked.
	status := apiStatus.Status()
	if status.Code >= http.StatusBadRequest && status.Code < http.StatusInternalServerError &&
		strings.HasPrefix(status.Message, fmt.Sprintf("admission webhook %q denied the request:", helmChartProxyValidatingWebhook)) {
		return nil
	}
	return err
}

// isWebhookCallError reports whether kube-apiserver failed to call one of the named webhooks.
func isWebhookCallError(err error, webhooks ...string) bool {
	if !apierrors.IsInternalError(err) {
		return false
	}
	for _, name := range webhooks {
		if strings.Contains(err.Error(), fmt.Sprintf("failed calling webhook %q", name)) {
			return true
		}
	}
	return false
}

// refreshWebhookConfigurations annotates every CA-injected webhook configuration
// so kube-apiserver reloads it.
func refreshWebhookConfigurations(ctx context.Context, c client.Client) error {
	var mutatingList admissionregistrationv1.MutatingWebhookConfigurationList
	if err := c.List(ctx, &mutatingList); err != nil {
		return err
	}
	var validatingList admissionregistrationv1.ValidatingWebhookConfigurationList
	if err := c.List(ctx, &validatingList); err != nil {
		return err
	}
	configs := make([]client.Object, 0, len(mutatingList.Items)+len(validatingList.Items))
	for i := range mutatingList.Items {
		configs = append(configs, &mutatingList.Items[i])
	}
	for i := range validatingList.Items {
		configs = append(configs, &validatingList.Items[i])
	}

	refreshedAt := time.Now().UTC().Format(time.RFC3339Nano)
	for _, config := range configs {
		annotations := config.GetAnnotations()
		if _, ok := annotations[caInjectionAnnotation]; !ok {
			continue
		}
		patch := client.MergeFrom(config.DeepCopyObject().(client.Object))
		annotations[webhookRefreshAnnotation] = refreshedAt
		config.SetAnnotations(annotations)
		if err := c.Patch(ctx, config, patch); err != nil {
			return errors.Wrapf(err, "failed to refresh %T %s", config, config.GetName())
		}
	}
	return nil
}

// waitForWebhookCAInjection waits for cert-manager to populate CA bundles
// on webhooks marked for injection.
func waitForWebhookCAInjection(ctx context.Context, c client.Client) {
	By("Waiting for webhook CA injection to complete")
	Eventually(func(g Gomega) {
		var validatingList admissionregistrationv1.ValidatingWebhookConfigurationList
		g.Expect(c.List(ctx, &validatingList)).To(Succeed())
		for _, config := range validatingList.Items {
			if _, ok := config.Annotations[caInjectionAnnotation]; !ok {
				continue
			}
			for _, wh := range config.Webhooks {
				g.Expect(wh.ClientConfig.CABundle).ToNot(BeEmpty(),
					"webhook %s in ValidatingWebhookConfiguration %s has no caBundle", wh.Name, config.Name)
			}
		}

		var mutatingList admissionregistrationv1.MutatingWebhookConfigurationList
		g.Expect(c.List(ctx, &mutatingList)).To(Succeed())
		for _, config := range mutatingList.Items {
			if _, ok := config.Annotations[caInjectionAnnotation]; !ok {
				continue
			}
			for _, wh := range config.Webhooks {
				g.Expect(wh.ClientConfig.CABundle).ToNot(BeEmpty(),
					"webhook %s in MutatingWebhookConfiguration %s has no caBundle", wh.Name, config.Name)
			}
		}
	}, 5*time.Minute, 5*time.Second).Should(Succeed(), "cert-manager cainjector did not inject CA bundles into webhook configurations in time")
}
