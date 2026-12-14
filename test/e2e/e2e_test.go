/*
Copyright 2024.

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
	"flag"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	policy "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"

	types "github.com/azure/eviction-autoscaler/api/v1"
	controller "github.com/azure/eviction-autoscaler/internal/controller"
	"github.com/azure/eviction-autoscaler/test/utils"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(appsv1.AddToScheme(scheme))
	utilruntime.Must(autoscalingv2.AddToScheme(scheme))
	utilruntime.Must(policy.AddToScheme(scheme))
	utilruntime.Must(types.AddToScheme(scheme))
}

const kindClusterName = "e2e"

var cleanEnv = true

var _ = Describe("controller", Ordered, func() {
	BeforeAll(func() {
		opts := zap.Options{
			Development: true,
		}
		opts.BindFlags(flag.CommandLine)
		flag.Parse()

		ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))

		//allow to bypass if they have one?

		if cleanEnv {
			By("creating kind cluster")
			cmd := exec.Command("kind", "create", "cluster", "--config", "test/e2e/kind.yaml", "--name", kindClusterName)
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			fmt.Print(string(output))

			cmd = exec.Command("kubectl", "config", "use-context", "kind-"+kindClusterName)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			//By("installing prometheus operator")
			//Expect(utils.InstallPrometheusOperator()).To(Succeed())
		}

	})

	AfterAll(func() {
		By("dumping cluster state for CI artifacts")
		dumpClusterState()

		if cleanEnv {
			By("removing kind cluster")
			cmd := exec.Command("kind", "delete", "cluster", "--name", kindClusterName)
			_, _ = utils.Run(cmd)
		}
	})

	Context("Operator", func() {
		ctx := context.Background()

		// Test 1: Core functionality - PDB creation, eviction handling, ownership
		It("should manage PDB lifecycle and handle evictions correctly", func() {
			var err error

			// projectimage stores the name of the image used in the example
			var projectimage = "evictionautoscaler:e2etest"

			By("building the manager(Operator) image")
			cmd := exec.Command("make", "docker-build", fmt.Sprintf("IMG=%s", projectimage))
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("loading the the manager(Operator) image on Kind")
			err = utils.LoadImageToKindClusterWithName(projectimage, kindClusterName)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("creating ingress-nginx namespace with enable annotation")
			cmd = exec.Command("kubectl", "create", "namespace", "ingress-nginx")
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("annotating ingress-nginx namespace to enable eviction autoscaler")
			cmd = exec.Command("kubectl", "annotate", "namespace", "ingress-nginx",
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("deploying nginx onto the cluster using template")
			err = createDeployment(deploymentConfig{
				Name:           "ingress-nginx",
				Namespace:      "ingress-nginx",
				Replicas:       1,
				MaxUnavailable: 0,
			})
			ExpectWithOffset(1, err).NotTo(HaveOccurred()) // Deploy the controller using the Helm chart

			By("registering KEDA CRDs so the controller cache discovers ScaledObject GVK at startup")
			err = installKEDACRDs()
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("deploying the controller-manager with Helm")

			// Split the image into repository and tag so we can
			// override the chart values accordingly.
			imgParts := strings.Split(projectimage, ":")
			Expect(imgParts).To(HaveLen(2), "expected image to be of the form <repository>:<tag>")

			repo := imgParts[0]
			tag := imgParts[1]

			// Use `helm upgrade --install` so that the test can be re-run without manual cleanup.
			// Not: we use pullPolicy=IfNotPresent is required for Kind e2e testing because
			// We build and load the image locally into Kind cluster
			// the image tag doesn't exist in any remote registry
			// if pullPolicy=Always would fail trying to pull from remote registry
			helmArgs := []string{
				"upgrade", "--install", "eviction-autoscaler", "helm/eviction-autoscaler",
				"--namespace", namespace, "--create-namespace",
				"--set", fmt.Sprintf("image.repository=%s", repo),
				"--set", fmt.Sprintf("image.tag=%s", tag),
				"--set", "image.pullPolicy=IfNotPresent",
				"--set", "pdb.create=true",
			}

			cmd = exec.Command("helm", helmArgs...)
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("annotating the eviction-autoscaler namespace to enable eviction autoscaler")
			cmd = exec.Command("kubectl", "annotate", "namespace", namespace,
				"eviction-autoscaler.azure.com/enable=true", "--overwrite")
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			cmd = exec.Command("kubectl", "wait", "--for=condition=available",
				"deployment/eviction-autoscaler",
				"--namespace", namespace, "--timeout=300s")
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())

			// create the clientset
			clientset, err := client.New(config, client.Options{
				Scheme: scheme,
			})
			Expect(err).NotTo(HaveOccurred())
			// To-Do: try to figure out why usig clientset for evictions results in following err
			// \"no matches for kind "Eviction" in version \"policy/v1\""
			evictionClient, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())
			Expect(clientset).NotTo(BeNil())

			By("validating that the controller-manager pod is running as expected")

			verifyRunningPods := func(namespace string, labels client.MatchingLabels, numberOfPods int) (string, error) {
				var pods = &corev1.PodList{}
				err := clientset.List(ctx, pods, client.InNamespace(namespace),
					labels, client.Limit(1))
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
				if len(pods.Items) != numberOfPods {
					return "", fmt.Errorf("got %s %d pods", pods.Items[0].Name, len(pods.Items))
				}
				if pods.Items[0].Status.Phase != "Running" {
					return "", fmt.Errorf("%s pod in %s status", pods.Items[0].Name, pods.Items[0].Status.Phase)
				}
				fmt.Printf("pod %s running on %s\n", pods.Items[0].Name, pods.Items[0].Spec.NodeName)

				return pods.Items[0].Spec.NodeName, nil
			}
			verifyControllerMgrPods := func() error {
				_, e := verifyRunningPods(namespace, client.MatchingLabels{
					"app.kubernetes.io/name": "eviction-autoscaler",
				}, 1)
				return e
			}
			EventuallyWithOffset(1, verifyControllerMgrPods, time.Minute, time.Second).Should(Succeed())

			By("validating that the nginx pod is running as expected")
			var nodeName string
			verifyNginxPods := func() error {
				nodeName, err = verifyRunningPods("ingress-nginx", client.MatchingLabels{}, 1)
				return err
			}

			EventuallyWithOffset(1,
				verifyNginxPods,
				time.Minute, time.Second).Should(Succeed())

			var deployment = &appsv1.Deployment{}

			err = clientset.Get(ctx, client.ObjectKey{Name: "ingress-nginx", Namespace: "ingress-nginx"}, deployment)
			Expect(err).NotTo(HaveOccurred())
			fmt.Printf("Deployment after create '%s' at generation %d\n", deployment.Name, deployment.Generation)

			//this is different than the eviction-autoscaler manager in that the pdb is generated
			By("Verify PDB and PDBWatcher exist")
			verifyPdbExists := func() error {
				var pdbList = &policy.PodDisruptionBudgetList{}
				err := clientset.List(ctx, pdbList, client.InNamespace("ingress-nginx"), client.Limit(1))
				Expect(err).NotTo(HaveOccurred())
				fmt.Printf("found %d pdbs in namespace ingress-nginx\n", len(pdbList.Items))
				for _, pdb := range pdbList.Items {
					//fmt.Printf("found pdb name: %s \n", pdb.Name)
					if pdb.Name != "ingress-nginx" {
						return fmt.Errorf("nginx pdb is not present on cluster")
					}
					if pdb.Spec.MinAvailable != nil {
						if val := pdb.Spec.MinAvailable.IntValue(); val != 1 {
							return fmt.Errorf("PDB '%s' has MinAvailable set to %d (not 1)\n", pdb.Name, val)
						}
						fmt.Printf("PDB '%s' has MinAvailable set to 1\n", pdb.Name)
					}
				}
				return nil
			}
			verifyEvictionAutoScalerExists := func() error {
				var evictionAutoScalerList = &types.EvictionAutoScalerList{}
				err = clientset.List(ctx, evictionAutoScalerList,
					client.InNamespace("ingress-nginx"), &client.ListOptions{Limit: 1})
				Expect(err).NotTo(HaveOccurred())
				fmt.Printf("found %d evictionautoscalers in namespace ingress-nginx \n", len(evictionAutoScalerList.Items))
				for _, resource := range evictionAutoScalerList.Items {
					fmt.Printf("found evictionautoscaler name: %s \n", resource.GetName())
					if resource.GetName() != "ingress-nginx" {
						return fmt.Errorf("nginx evictionautoscalers is not present on cluster")
					}
					fmt.Printf("custom resource found: %s\n", resource.GetName())
				}
				return nil
			}
			EventuallyWithOffset(1, verifyPdbExists, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, verifyEvictionAutoScalerExists, time.Minute, time.Second).Should(Succeed())

			By("By Cordoning " + nodeName)
			// Cordon and drain the node that the controller-manager pod is running on
			var node = &corev1.Node{}
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, node, &client.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, node, &client.UpdateOptions{})
			Expect(err).NotTo(HaveOccurred())

			By("Verifying annotations are added")
			verifyAnnotationExists := func() error {
				err = clientset.Get(ctx, client.ObjectKey{Name: "ingress-nginx", Namespace: "ingress-nginx"}, deployment)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
				if val, ok := deployment.Annotations["evictionSurgeReplicas"]; !ok {
					return fmt.Errorf("Annotation: \"evictionSurgeReplicas\" is not  added")
				} else {
					fmt.Printf("Annotation evictionSurgeReplicas has value %s set\n", val)
				}
				fmt.Printf("Deployment after cordon '%s' at generation %d\n", deployment.Name, deployment.Generation)
				return nil
			}
			EventuallyWithOffset(1, verifyAnnotationExists, time.Minute, time.Second).Should(Succeed())

			By("By Draining " + nodeName)
			drain := func() error {
				var podsmeta = []v1.ObjectMeta{}
				var namespaces = &corev1.NamespaceList{}
				err := clientset.List(ctx, namespaces)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
				for _, ns := range namespaces.Items {
					var pods = &corev1.PodList{}
					err := clientset.List(ctx, pods, client.InNamespace(ns.Name), client.MatchingFields{"spec.nodeName": nodeName})
					ExpectWithOffset(1, err).NotTo(HaveOccurred())
					for _, p := range pods.Items {
						podsmeta = append(podsmeta, p.ObjectMeta)
					}
				}
				//todo parallize so
				for _, meta := range podsmeta {
					err = evictionClient.PolicyV1().Evictions(meta.Namespace).Evict(ctx, &policy.Eviction{
						ObjectMeta: meta,
					})
					if errors.IsTooManyRequests(err) {
						return fmt.Errorf("failed to evict %s/%s: %v", meta.Namespace, meta.Name, err)
					}
					ExpectWithOffset(1, err).NotTo(HaveOccurred())
					fmt.Printf("evicted %s/%s\n", meta.Namespace, meta.Name)
				}
				return nil
			}
			EventuallyWithOffset(1, drain, time.Minute, time.Second).Should(Succeed())
			//verify there is always one running pod? other might be terminating/creating so need different
			//check that there are two pods temporarily or does that not matter as long as we successfully evicted?
			By("Verifying we scale back down")
			verifyDeploymentReplicas := func() error {
				err = clientset.Get(ctx, client.ObjectKey{Name: "ingress-nginx", Namespace: "ingress-nginx"}, deployment)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
				if *deployment.Spec.Replicas != 1 {
					return fmt.Errorf("got %d controller replicas\n", *deployment.Spec.Replicas)
				}

				if _, ok := deployment.Annotations["evictionSurgeReplicas"]; ok {
					return fmt.Errorf("Annotation \"evictionSurgeReplicas\" is not removed\n")
				}
				fmt.Printf("Deployment after eviction '%s' at generation %d\n", deployment.Name, deployment.Generation)
				return nil
			}
			//have to wait longer than pdbwatchers cooldown
			EventuallyWithOffset(1, verifyDeploymentReplicas, 2*time.Minute, time.Second).Should(Succeed())
			By("Verifying we only have one pod left")
			EventuallyWithOffset(1,
				verifyNginxPods,
				time.Minute, time.Second).Should(Succeed())

			By("Verify PDB MinAvailable is Unchanged")
			verifyMinAvailableUnchanged := func() error {
				var pdbList = &policy.PodDisruptionBudgetList{}
				err := clientset.List(ctx, pdbList, client.InNamespace("ingress-nginx"), client.Limit(1))
				Expect(err).NotTo(HaveOccurred())
				fmt.Printf("found %d pdbs in namespace ingress-nginx\n", len(pdbList.Items))
				for _, pdb := range pdbList.Items {
					fmt.Printf("found pdb name: %s \n", pdb.Name)
					if pdb.Spec.MinAvailable != nil {
						if val := pdb.Spec.MinAvailable.IntValue(); val != 1 {
							return fmt.Errorf("PDB '%s' has MinAvailable set to %d (not 1)\n", pdb.Name, val)
						}
						fmt.Printf("PDB '%s' has MinAvailable set to 1\n", pdb.Name)
					}
				}
				return nil
			}
			EventuallyWithOffset(1, verifyMinAvailableUnchanged, time.Minute, time.Second).Should(Succeed())

			By("Manually scaling Deployment replicas up")
			scaleNginxReplicas := func() error {
				err = clientset.Get(ctx, client.ObjectKey{Name: "ingress-nginx", Namespace: "ingress-nginx"}, deployment)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
				deployment.Spec.Replicas = ptr.To(int32(2))
				err = clientset.Update(ctx, deployment, &client.UpdateOptions{})
				if err != nil {
					return err // 409 conflict: Eventually will retry with a fresh Get above
				}
				return nil
			}
			EventuallyWithOffset(1, scaleNginxReplicas, time.Minute, time.Second).Should(Succeed())

			By("Verify PDB MinAvailable is 2")
			verifyMinAvailableUpdated := func() error {
				var pdbList = &policy.PodDisruptionBudgetList{}
				err := clientset.List(ctx, pdbList, client.InNamespace("ingress-nginx"), client.Limit(1))
				Expect(err).NotTo(HaveOccurred())
				fmt.Printf("found %d pdbs in namespace ingress-nginx\n", len(pdbList.Items))
				for _, pdb := range pdbList.Items {
					fmt.Printf("found pdb name: %s \n", pdb.Name)
					if pdb.Spec.MinAvailable != nil {
						if val := pdb.Spec.MinAvailable.IntValue(); val != 2 {
							return fmt.Errorf("PDB '%s' has MinAvailable set to %d (not 2)\n", pdb.Name, val)
						}
						fmt.Printf("PDB '%s' has MinAvailable set to 2\n", pdb.Name)
					}
				}
				//Eviction Autoscaler minavailable only updates lazily on an eviction or resync so ignore
				return nil
			}
			EventuallyWithOffset(1, verifyMinAvailableUpdated, time.Minute, time.Second).Should(Succeed())

			By("Delete Deployment and verify PDB gets deleted")
			deleteNginxDeployment := func() error {
				err = clientset.Delete(ctx, deployment)
				if err != nil {
					return fmt.Errorf("Error deleting Deployment %s in namespace %s: %v",
						"ingress-nginx", "ingress-nginx", err)
				}

				fmt.Printf("Deployment '%s' deleted successfully in namespace '%s'.\n", "ingress-nginx", "ingress-nginx")
				return nil
			}
			EventuallyWithOffset(1, deleteNginxDeployment, time.Minute, time.Second).Should(Succeed())
			verifyPdbNotExists := func() error {
				var pdbList = &policy.PodDisruptionBudgetList{}
				err := clientset.List(ctx, pdbList, client.InNamespace("ingress-nginx"), client.Limit(1))
				Expect(err).NotTo(HaveOccurred())
				//fmt.Printf("found %d pdbs in namespace ingress-nginx\n", len(pdbList.Items))
				if len(pdbList.Items) != 0 {
					return fmt.Errorf("nginx pdb is still present on cluster")
				}
				return nil
			}
			verifyEvictionAutoScalerNotExists := func() error {
				var evictionAutoScalerList = &types.EvictionAutoScalerList{}
				err = clientset.List(ctx, evictionAutoScalerList, client.InNamespace("ingress-nginx"),
					&client.ListOptions{Limit: 1})
				Expect(err).NotTo(HaveOccurred())
				fmt.Printf("found %d evictionautoscalers in namespace ingress-nginx \n", len(evictionAutoScalerList.Items))
				if len(evictionAutoScalerList.Items) != 0 {
					return fmt.Errorf("nginx evictionautoscaler is still present on cluster")
				}
				return nil
			}
			EventuallyWithOffset(1, verifyPdbNotExists, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, verifyEvictionAutoScalerNotExists, time.Minute, time.Second).Should(Succeed())

			By("creating a test namespace for annotation-based PDB control")
			testNs := "eviction-autoscaler-test"
			cmd = exec.Command("kubectl", "create", "namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("annotating the test namespace to enable eviction autoscaler")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a test deployment in the test namespace with annotation")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-test",
				Namespace:      testNs,
				Replicas:       1,
				MaxUnavailable: 0,
				Annotations: map[string]string{
					"eviction-autoscaler.azure.com/pdb-create": "false",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("removing pdb-create annotation from the deployment and verifying PDB is created")
			cmd = exec.Command("kubectl", "annotate", "deployment/nginx-test", "--namespace", testNs,
				"eviction-autoscaler.azure.com/pdb-create-", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("deleting the test deployment and verifying PDB is deleted")
			cmd = exec.Command("kubectl", "delete", "deployment/nginx-test", "--namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNs, "nginx-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("creating a new deployment with PDB to test annotation removal behavior")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-annotation-test",
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			// Wait for PDB to be created
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-annotation-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("removing ownedBy annotation from PDB")
			cmd = exec.Command("kubectl", "annotate", "pdb/nginx-annotation-test", "--namespace", testNs,
				"ownedBy-", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("scaling deployment to 5 replicas and verifying PDB minAvailable is NOT updated")
			cmd = exec.Command("kubectl", "scale", "deployment/nginx-annotation-test", "--namespace", testNs, "--replicas=5")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			// Wait a bit for controller to potentially react
			time.Sleep(10 * time.Second)

			// Verify PDB minAvailable is still 3 (not updated to 5)
			EventuallyWithOffset(1, func() error {
				return verifyPdbMinAvailable(ctx, clientset, testNs, "nginx-annotation-test", 3)
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying owner reference was removed from PDB after annotation removal")
			EventuallyWithOffset(1, func() error {
				return verifyNoOwnerReference(ctx, clientset, testNs, "nginx-annotation-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("deleting deployment and verifying PDB is NOT deleted (user has taken ownership)")
			cmd = exec.Command("kubectl", "delete", "deployment/nginx-annotation-test", "--namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			// Wait a bit to ensure controller doesn't delete PDB
			time.Sleep(10 * time.Second)

			// PDB should still exist since owner reference was removed
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-annotation-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("cleaning up the orphaned PDB")
			cmd = exec.Command("kubectl", "delete", "pdb/nginx-annotation-test", "--namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("testing bidirectional ownership transfer")
			By("creating a new deployment with PDB")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-ownership-test",
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			// Wait for PDB to be created
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-ownership-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying PDB has owner reference initially")
			EventuallyWithOffset(1, func() error {
				return verifyHasOwnerReference(ctx, clientset, testNs, "nginx-ownership-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("removing ownedBy annotation from PDB (user takes ownership)")
			cmd = exec.Command("kubectl", "annotate", "pdb/nginx-ownership-test", "--namespace", testNs,
				"ownedBy-", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying owner reference was removed after annotation removal")
			EventuallyWithOffset(1, func() error {
				return verifyNoOwnerReference(ctx, clientset, testNs, "nginx-ownership-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("adding ownedBy annotation back to PDB (user returns control)")
			cmd = exec.Command("kubectl", "annotate", "pdb/nginx-ownership-test", "--namespace", testNs,
				"ownedBy=EvictionAutoScaler", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying owner reference was added back after annotation re-added")
			EventuallyWithOffset(1, func() error {
				return verifyHasOwnerReference(ctx, clientset, testNs, "nginx-ownership-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("deleting deployment and verifying PDB is now deleted (controller has control again)")
			cmd = exec.Command("kubectl", "delete", "deployment/nginx-ownership-test", "--namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			// PDB should be deleted since owner reference is back
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNs, "nginx-ownership-test")
			}, time.Minute, time.Second).Should(Succeed())

			By("testing maxUnavailable behavior - deployments with maxUnavailable != 0 should not get PDBs")
			By("creating a deployment with maxUnavailable=1")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-maxunavailable",
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 1,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment with maxUnavailable to be ready")
			err = waitForDeployment("nginx-maxunavailable", testNs)
			Expect(err).NotTo(HaveOccurred())

			By("verifying NO PDB is created for deployment with maxUnavailable != 0")
			time.Sleep(10 * time.Second) // Give controller time to potentially create PDB
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNs, "nginx-maxunavailable")
			}, 30*time.Second, time.Second).Should(Succeed())

			By("cleaning up maxUnavailable test deployment")
			deleteDeployment("nginx-maxunavailable", testNs)

			By("testing existing PDB detection - should not create duplicate PDBs")
			By("manually creating a PDB for a deployment")
			err = createPDB("nginx-existing-pdb", testNs, 2, map[string]string{"app": "nginx-existing-pdb"})
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment that matches the existing PDB")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-existing-pdb",
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-existing-pdb", testNs)
			Expect(err).NotTo(HaveOccurred())

			By("verifying only ONE PDB exists (the manually created one)")
			time.Sleep(10 * time.Second) // Give controller time to potentially create duplicate
			var pdbList = &policy.PodDisruptionBudgetList{}
			err = clientset.List(ctx, pdbList, client.InNamespace(testNs))
			Expect(err).NotTo(HaveOccurred())

			matchingPdbs := 0
			for _, pdb := range pdbList.Items {
				if pdb.Name == "nginx-existing-pdb" {
					matchingPdbs++
				}
			}
			Expect(matchingPdbs).To(Equal(1), "Expected exactly one PDB, found %d", matchingPdbs)

			By("verifying the PDB was not modified by eviction-autoscaler (no ownedBy annotation)")
			var existingPdb policy.PodDisruptionBudget
			err = clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-existing-pdb"}, &existingPdb)
			Expect(err).NotTo(HaveOccurred())
			_, hasOwnedBy := existingPdb.Annotations["ownedBy"]
			Expect(hasOwnedBy).To(BeFalse(), "Existing PDB should not have ownedBy annotation")

			By("cleaning up existing PDB test resources")
			deleteDeployment("nginx-existing-pdb", testNs)
			deletePDB("nginx-existing-pdb", testNs)

			// Cleanup test resources from first test suite
			By("cleaning up eviction-autoscaler-test namespace")
			cmd = exec.Command("kubectl", "delete", "namespace", testNs)
			_, _ = utils.Run(cmd)
		})

		It("should pin and restore percentage PDB floors during drains", func() {
			ctx := context.Background()
			testNs := "test-pdb-floor-pinning"
			depName := "nginx-pdb-floor"
			pdbPercent := "80%"

			setPDBFloorMutation := func(enabled bool) {
				cmd := exec.Command("helm", "upgrade", "eviction-autoscaler", "helm/eviction-autoscaler",
					"--namespace", namespace, "--reuse-values",
					"--set", fmt.Sprintf("controllerConfig.pdbFloorMutation.enabled=%t", enabled))
				_, err := utils.Run(cmd)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "rollout", "status",
					"deployment/eviction-autoscaler",
					"--namespace", namespace, "--timeout=300s")
				_, err = utils.Run(cmd)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "wait", "--for=condition=available",
					"deployment/eviction-autoscaler",
					"--namespace", namespace, "--timeout=300s")
				_, err = utils.Run(cmd)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
			}

			DeferCleanup(func() {
				By("disabling PDB floor mutation for subsequent specs")
				setPDBFloorMutation(false)
			})

			By("enabling PDB floor mutation and waiting for the controller rollout")
			setPDBFloorMutation(true)

			By("uncordoning all nodes to ensure clean state from prior tests")
			cmd := exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			for _, nodeName := range strings.Fields(string(output)) {
				cmd = exec.Command("kubectl", "uncordon", nodeName)
				_, _ = utils.Run(cmd)
			}

			By("creating a test namespace with enable annotation")
			cmd = exec.Command("kubectl", "create", "namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			// Always remove the namespace, even if the spec fails partway, so it can't
			// leak into later Ordered specs.
			DeferCleanup(func() {
				delCmd := exec.Command("kubectl", "delete", "namespace", testNs, "--ignore-not-found")
				_, _ = utils.Run(delCmd)
			})

			By("creating a three-replica deployment")
			err = createDeployment(deploymentConfig{
				Name:           depName,
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 0,
				Annotations: map[string]string{
					"eviction-autoscaler.azure.com/pdb-create": "false",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the deployment to be ready")
			Expect(waitForDeployment(depName, testNs)).To(Succeed())

			By("creating a percentage PDB for the deployment")
			err = createPDBPercent(depName, testNs, pdbPercent, map[string]string{"app": depName})
			Expect(err).NotTo(HaveOccurred())

			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			evictionClient, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the PDB and EvictionAutoScaler are created")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, depName)
			}, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNs, depName)
			}, time.Minute, time.Second).Should(Succeed())

			By("finding a node hosting a target pod")
			var pods corev1.PodList
			EventuallyWithOffset(1, func() error {
				err := clientset.List(ctx, &pods, client.InNamespace(testNs), client.MatchingLabels{"app": depName})
				if err != nil {
					return err
				}
				if len(pods.Items) == 0 {
					return fmt.Errorf("expected at least one pod for %s", depName)
				}
				return nil
			}, time.Minute, time.Second).Should(Succeed())
			nodeName := pods.Items[0].Spec.NodeName

			By("cordoning the node to trigger an eviction surge")
			var node corev1.Node
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			// Always uncordon the node, even if the spec fails before the explicit
			// uncordon below, so a cordoned node can't break later specs.
			DeferCleanup(func() {
				var n corev1.Node
				if getErr := clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &n); getErr != nil {
					return
				}
				if n.Spec.Unschedulable {
					n.Spec.Unschedulable = false
					_ = clientset.Update(ctx, &n)
				}
			})

			By("verifying the deployment gets the evictionSurgeReplicas annotation")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: depName}, &dep); err != nil {
					return err
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; !ok {
					return fmt.Errorf("evictionSurgeReplicas annotation not added yet")
				}
				return nil
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the percentage PDB is pinned to an absolute floor during the drain")
			EventuallyWithOffset(1, func() error {
				return verifyPdbPinnedFloor(ctx, clientset, testNs, depName)
			}, time.Minute, time.Second).Should(Succeed())

			By("draining the node to complete the eviction")
			drain := func() error {
				var podList corev1.PodList
				if err := clientset.List(ctx, &podList, client.InNamespace(testNs),
					client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
					return err
				}
				for _, pod := range podList.Items {
					if pod.Labels["app"] != depName || pod.DeletionTimestamp != nil {
						continue
					}
					err := evictionClient.PolicyV1().Evictions(pod.Namespace).Evict(ctx, &policy.Eviction{
						ObjectMeta: pod.ObjectMeta,
					})
					if errors.IsTooManyRequests(err) {
						return fmt.Errorf("failed to evict %s/%s: %w", pod.Namespace, pod.Name, err)
					}
					if err != nil && !errors.IsNotFound(err) {
						return fmt.Errorf("failed to evict %s/%s: %w", pod.Namespace, pod.Name, err)
					}
				}
				return nil
			}
			EventuallyWithOffset(1, drain, time.Minute, time.Second).Should(Succeed())

			By("verifying the deployment scales back down and clears the surge annotation")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: depName}, &dep); err != nil {
					return err
				}
				if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 3 {
					return fmt.Errorf("expected 3 replicas after cooldown, got %v", dep.Spec.Replicas)
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; ok {
					return fmt.Errorf("evictionSurgeReplicas annotation not removed")
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the PDB is restored to the original percentage policy")
			EventuallyWithOffset(1, func() error {
				return verifyPdbRestoredPercent(ctx, clientset, testNs, depName, pdbPercent)
			}, time.Minute, time.Second).Should(Succeed())
		})

		It("should revert the surge and restore the PDB when the EvictionAutoScaler is deleted mid-drain", func() {
			ctx := context.Background()
			testNs := "test-pdb-floor-teardown"
			depName := "nginx-pdb-teardown"
			pdbPercent := "80%"

			setPDBFloorMutation := func(enabled bool) {
				cmd := exec.Command("helm", "upgrade", "eviction-autoscaler", "helm/eviction-autoscaler",
					"--namespace", namespace, "--reuse-values",
					"--set", fmt.Sprintf("controllerConfig.pdbFloorMutation.enabled=%t", enabled))
				_, err := utils.Run(cmd)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "rollout", "status",
					"deployment/eviction-autoscaler",
					"--namespace", namespace, "--timeout=300s")
				_, err = utils.Run(cmd)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())

				cmd = exec.Command("kubectl", "wait", "--for=condition=available",
					"deployment/eviction-autoscaler",
					"--namespace", namespace, "--timeout=300s")
				_, err = utils.Run(cmd)
				ExpectWithOffset(1, err).NotTo(HaveOccurred())
			}

			DeferCleanup(func() {
				By("disabling PDB floor mutation for subsequent specs")
				setPDBFloorMutation(false)
			})

			By("enabling PDB floor mutation and waiting for the controller rollout")
			setPDBFloorMutation(true)

			By("uncordoning all nodes to ensure clean state from prior tests")
			cmd := exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			for _, nodeName := range strings.Fields(string(output)) {
				cmd = exec.Command("kubectl", "uncordon", nodeName)
				_, _ = utils.Run(cmd)
			}

			By("creating a test namespace with enable annotation")
			cmd = exec.Command("kubectl", "create", "namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				delCmd := exec.Command("kubectl", "delete", "namespace", testNs, "--ignore-not-found")
				_, _ = utils.Run(delCmd)
			})

			By("creating a three-replica deployment")
			err = createDeployment(deploymentConfig{
				Name:           depName,
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 0,
				Annotations: map[string]string{
					"eviction-autoscaler.azure.com/pdb-create": "false",
				},
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the deployment to be ready")
			Expect(waitForDeployment(depName, testNs)).To(Succeed())

			By("creating a percentage PDB for the deployment")
			err = createPDBPercent(depName, testNs, pdbPercent, map[string]string{"app": depName})
			Expect(err).NotTo(HaveOccurred())

			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())

			By("verifying the PDB and EvictionAutoScaler are created")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, depName)
			}, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNs, depName)
			}, time.Minute, time.Second).Should(Succeed())

			By("finding a node hosting a target pod")
			var pods corev1.PodList
			EventuallyWithOffset(1, func() error {
				err := clientset.List(ctx, &pods, client.InNamespace(testNs), client.MatchingLabels{"app": depName})
				if err != nil {
					return err
				}
				if len(pods.Items) == 0 {
					return fmt.Errorf("expected at least one pod for %s", depName)
				}
				return nil
			}, time.Minute, time.Second).Should(Succeed())
			nodeName := pods.Items[0].Spec.NodeName

			By("cordoning the node to trigger an eviction surge")
			var node corev1.Node
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() {
				var n corev1.Node
				if getErr := clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &n); getErr != nil {
					return
				}
				if n.Spec.Unschedulable {
					n.Spec.Unschedulable = false
					_ = clientset.Update(ctx, &n)
				}
			})

			By("verifying the deployment gets the evictionSurgeReplicas annotation (surge active)")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: depName}, &dep); err != nil {
					return err
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; !ok {
					return fmt.Errorf("evictionSurgeReplicas annotation not added yet")
				}
				return nil
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the percentage PDB is pinned to an absolute floor (pin active)")
			EventuallyWithOffset(1, func() error {
				return verifyPdbPinnedFloor(ctx, clientset, testNs, depName)
			}, time.Minute, time.Second).Should(Succeed())

			By("capturing the EvictionAutoScaler UID, then deleting it mid-surge")
			var ea types.EvictionAutoScaler
			Expect(clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: depName}, &ea)).To(Succeed())
			originalUID := ea.UID
			Expect(clientset.Delete(ctx, &ea)).To(Succeed())

			By("uncordoning the node so a freshly-recreated EAS does not re-surge")
			var n corev1.Node
			Expect(clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &n)).To(Succeed())
			if n.Spec.Unschedulable {
				n.Spec.Unschedulable = false
				Expect(clientset.Update(ctx, &n)).To(Succeed())
			}

			By("verifying finalizer teardown reverts the surge: 3 replicas, surge annotation cleared")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: depName}, &dep); err != nil {
					return err
				}
				if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 3 {
					return fmt.Errorf("expected 3 replicas after teardown, got %v", dep.Spec.Replicas)
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; ok {
					return fmt.Errorf("evictionSurgeReplicas annotation not removed")
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the PDB is restored to the original percentage policy")
			EventuallyWithOffset(1, func() error {
				return verifyPdbRestoredPercent(ctx, clientset, testNs, depName, pdbPercent)
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the original EvictionAutoScaler was garbage-collected (finalizers released, not wedged Terminating)")
			EventuallyWithOffset(1, func() error {
				var cur types.EvictionAutoScaler
				getErr := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: depName}, &cur)
				if errors.IsNotFound(getErr) {
					return nil // fully gone
				}
				if getErr != nil {
					return getErr
				}
				if cur.UID == originalUID {
					return fmt.Errorf("original EAS (UID %s) still present — finalizers not released", originalUID)
				}
				return nil // a fresh EAS was recreated with a new UID; the original was GC'd
			}, 2*time.Minute, time.Second).Should(Succeed())
		})

		// Test 2: Namespace filtering modes - enabled_by_default configuration
		It("should respect enabledByDefault and actionedNamespaces configuration", func() {
			ctx := context.Background()

			By("uninstalling the existing eviction-autoscaler to reconfigure")
			cmd := exec.Command("helm", "uninstall", "eviction-autoscaler", "--namespace", namespace)
			_, _ = utils.Run(cmd)

			// Wait for resources to be cleaned up
			time.Sleep(10 * time.Second)

			By("reinstalling eviction-autoscaler with enabled_by_default=true (enabledByDefault=true)")
			// Use the same image that was built in the first test
			projectimage := "evictionautoscaler:e2etest"
			imgParts := strings.Split(projectimage, ":")
			Expect(imgParts).To(HaveLen(2), "expected image to be of the form <repository>:<tag>")
			repo := imgParts[0]
			tag := imgParts[1]

			helmArgs := []string{
				"upgrade", "--install", "eviction-autoscaler", "helm/eviction-autoscaler",
				"--namespace", namespace, "--create-namespace",
				"--set", fmt.Sprintf("image.repository=%s", repo),
				"--set", fmt.Sprintf("image.tag=%s", tag),
				"--set", "image.pullPolicy=IfNotPresent",
				"--set", "controllerConfig.pdb.create=true",
				"--set", "controllerConfig.namespaces.enabledByDefault=true",
			}
			cmd = exec.Command("helm", helmArgs...)
			_, err := utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			cmd = exec.Command("kubectl", "wait", "--for=condition=available",
				"deployment/eviction-autoscaler",
				"--namespace", namespace, "--timeout=300s")
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())

			clientset, err := client.New(config, client.Options{
				Scheme: scheme,
			})
			Expect(err).NotTo(HaveOccurred())

			// Test 1: enabled_by_default=true - namespace without annotation should be enabled
			testNsOptOut := "test-opt-out-mode"
			By("creating a namespace without annotation (should be enabled when enabled_by_default=true)")
			cmd = exec.Command("kubectl", "create", "namespace", testNsOptOut)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment in namespace with enabled_by_default=true")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-opt-out",
				Namespace:      testNsOptOut,
				Replicas:       2,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-opt-out", testNsOptOut)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB IS created when enabled_by_default=true without annotation")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNsOptOut, "nginx-opt-out")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 2: enabled_by_default=true - namespace with enable=false should be disabled
			By("disabling the namespace with annotation enable=false")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNsOptOut,
				"eviction-autoscaler.azure.com/enable=false")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB is deleted after setting enable=false")
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNsOptOut, "nginx-opt-out")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 3: Actioned namespace when enabled_by_default=true - should be enabled regardless of annotation
			testNsActioned := "actioned-test"
			By("creating the actioned-test namespace")
			cmd = exec.Command("kubectl", "create", "namespace", testNsActioned)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment in actioned namespace")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-actioned",
				Namespace:      testNsActioned,
				Replicas:       2,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-actioned", testNsActioned)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB IS created in actioned namespace (enabled_by_default=true, all enabled by default)")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNsActioned, "nginx-actioned")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 4: Switch to enabled_by_default=false and verify behavior
			By("reinstalling eviction-autoscaler with enabled_by_default=false (enabledByDefault=false)")
			cmd = exec.Command("helm", "uninstall", "eviction-autoscaler", "--namespace", namespace)
			_, _ = utils.Run(cmd)
			time.Sleep(10 * time.Second)

			helmArgsOptIn := []string{
				"upgrade", "--install", "eviction-autoscaler", "helm/eviction-autoscaler",
				"--namespace", namespace, "--create-namespace",
				"--set", fmt.Sprintf("image.repository=%s", repo),
				"--set", fmt.Sprintf("image.tag=%s", tag),
				"--set", "image.pullPolicy=IfNotPresent",
				"--set", "controllerConfig.pdb.create=true",
				"--set", "controllerConfig.namespaces.enabledByDefault=false",
				// kube-system is AKS-owned and must NOT be listed here (the controller rejects
				// AKS-owned namespaces in actionedNamespaces); it is always managed regardless.
				"--set", "controllerConfig.namespaces.actionedNamespaces[0]=actioned-test",
			}
			cmd = exec.Command("helm", helmArgsOptIn...)
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			cmd = exec.Command("kubectl", "wait", "--for=condition=available",
				"deployment/eviction-autoscaler",
				"--namespace", namespace, "--timeout=300s")
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			// Test 5: enabled_by_default=false - namespace without annotation should be disabled
			testNsOptIn := "test-opt-in-mode"
			By("creating a namespace without annotation (should be disabled in opt-in mode)")
			cmd = exec.Command("kubectl", "create", "namespace", testNsOptIn)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment in opt-in namespace")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-opt-in",
				Namespace:      testNsOptIn,
				Replicas:       2,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-opt-in", testNsOptIn)
			Expect(err).NotTo(HaveOccurred())

			By("verifying NO PDB is created in opt-in mode without annotation")
			time.Sleep(10 * time.Second)
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNsOptIn, "nginx-opt-in")
			}, 30*time.Second, time.Second).Should(Succeed())

			// Test 6: Actioned namespace in opt-in mode - should be enabled
			By("verifying actioned-test namespace has PDB in opt-in mode")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNsActioned, "nginx-actioned")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 7: kube-system should always be enabled
			By("verifying kube-system deployment has PDB (always enabled)")
			err = createDeployment(deploymentConfig{
				Name:           "test-kube-opt",
				Namespace:      "kube-system",
				Replicas:       1,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready in kube-system")
			err = waitForDeployment("test-kube-opt", "kube-system")
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB IS created in kube-system (always enabled)")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, "kube-system", "test-kube-opt")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 7b: kube-system is AKS-owned, so a disable annotation must be ignored.
			By("annotating kube-system with enable=false (AKS-owned namespaces must ignore it)")
			cmd = exec.Command("kubectl", "annotate", "namespace", "kube-system",
				"eviction-autoscaler.azure.com/enable=false", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB STILL exists in kube-system despite enable=false (AKS-owned override)")
			Consistently(func() error {
				return verifyPdbCreated(ctx, clientset, "kube-system", "test-kube-opt")
			}, 30*time.Second, 5*time.Second).Should(Succeed())

			By("removing the enable=false annotation from kube-system to restore state")
			cmd = exec.Command("kubectl", "annotate", "namespace", "kube-system",
				"eviction-autoscaler.azure.com/enable-")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			// Test 8: Create new deployment with annotation in opt-in mode namespace
			testNsOptInWithAnnotation := "test-opt-in-with-anno"
			By("creating a namespace with enable=true annotation in opt-in mode")
			cmd = exec.Command("kubectl", "create", "namespace", testNsOptInWithAnnotation)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("annotating the namespace to enable eviction autoscaler")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNsOptInWithAnnotation,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment in opt-in namespace with annotation")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-opt-in-anno",
				Namespace:      testNsOptInWithAnnotation,
				Replicas:       2,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-opt-in-anno", testNsOptInWithAnnotation)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB IS created in opt-in mode with annotation")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 9: Dynamic annotation changes in opt-in mode
			By("testing dynamic annotation addition to existing namespace")
			By("annotating the opt-in namespace (that had no annotation) to enable")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNsOptIn,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("scaling deployment to trigger reconciliation")
			cmd = exec.Command("kubectl", "scale", "deployment/nginx-opt-in", "--replicas=3",
				"--namespace", testNsOptIn)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB IS now created after annotation is added")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNsOptIn, "nginx-opt-in")
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying EvictionAutoScaler IS now created after annotation is added")
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNsOptIn, "nginx-opt-in")
			}, time.Minute, time.Second).Should(Succeed())

			// Test 10: Disabling and re-enabling via annotation
			By("testing disable/enable annotation lifecycle")
			By("disabling eviction autoscaler by setting annotation to false")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNsOptInWithAnnotation,
				"eviction-autoscaler.azure.com/enable=false", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB is deleted after setting enable=false")
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying EvictionAutoScaler is deleted after setting enable=false")
			EventuallyWithOffset(1, func() error {
				return verifyNoEvictionAutoScaler(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			By("re-enabling eviction autoscaler by setting annotation back to true")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNsOptInWithAnnotation,
				"eviction-autoscaler.azure.com/enable=true", "--overwrite")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("scaling deployment to trigger reconciliation")
			cmd = exec.Command("kubectl", "scale", "deployment/nginx-opt-in-anno", "--replicas=3",
				"--namespace", testNsOptInWithAnnotation)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB is recreated after annotation is enabled again")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying EvictionAutoScaler is recreated after annotation is enabled again")
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			By("removing the annotation entirely")
			cmd = exec.Command("kubectl", "annotate", "namespace", testNsOptInWithAnnotation,
				"eviction-autoscaler.azure.com/enable-")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB is deleted after annotation is removed")
			EventuallyWithOffset(1, func() error {
				return verifyNoPdb(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying EvictionAutoScaler is deleted after annotation is removed")
			EventuallyWithOffset(1, func() error {
				return verifyNoEvictionAutoScaler(ctx, clientset, testNsOptInWithAnnotation, "nginx-opt-in-anno")
			}, time.Minute, time.Second).Should(Succeed())

			// Cleanup
			By("cleaning up test namespaces")
			cmd = exec.Command("kubectl", "delete", "namespace", testNsOptOut)
			_, _ = utils.Run(cmd)
			cmd = exec.Command("kubectl", "delete", "namespace", testNsOptIn)
			_, _ = utils.Run(cmd)
			cmd = exec.Command("kubectl", "delete", "namespace", testNsActioned)
			_, _ = utils.Run(cmd)
			cmd = exec.Command("kubectl", "delete", "namespace", testNsOptInWithAnnotation)
			_, _ = utils.Run(cmd)
			cmd = exec.Command("kubectl", "delete", "deployment", "test-kube-opt", "--namespace", "kube-system")
			_, _ = utils.Run(cmd)

			By("Scraping controller metrics at the end of the e2e test")

			scrapeMetrics := func() error {
				// Fetch controller-manager pod using clientset and label selector
				var pods = &corev1.PodList{}
				err := clientset.List(ctx, pods, client.InNamespace(namespace),
					client.MatchingLabels{"app.kubernetes.io/name": "eviction-autoscaler"},
					client.Limit(1))
				if err != nil {
					return err
				}
				if len(pods.Items) == 0 {
					return fmt.Errorf("unable to locate controller-manager pod")
				}
				podName := pods.Items[0].Name

				// TODO Use clientset with proxy and HTTP GET instead of kubectl and use a Prometheus client
				// to get structured data for assertions. Try to confirm that we get a
				// MinAvailableEqualsDesiredSignal from nginx ingress pod

				// Scrape metrics directly using the Kubernetes API server proxy
				metricsPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:8080/proxy/metrics", namespace, podName)
				cmd = exec.Command("kubectl", "-n", namespace, "get", "--raw", metricsPath)
				metricsOutput, err := utils.Run(cmd)
				if err != nil {
					return err
				}

				// Print a subset of interesting metrics for visibility
				fmt.Println("===== Eviction Autoscaler Metrics =====")
				metricsLines := strings.Split(string(metricsOutput), "\n")
				for _, line := range metricsLines {
					// Only show our eviction autoscaler and controller runtime metrics, skip comments and empty lines
					if strings.HasPrefix(line, "eviction_autoscaler_") || strings.HasPrefix(line, "controller_runtime_") {
						fmt.Println(line)
					}
				}
				fmt.Println("======================================")
				return nil
			}

			Expect(scrapeMetrics()).To(Succeed())
		})

		// Test 3: HPA surge strategy - when an HPA exists, surge by updating HPA minReplicas instead of deployment replicas
		It("should surge via HPA minReplicas when an HPA targets the deployment", func() {
			ctx := context.Background()
			testNs := "test-hpa-surge"

			By("uncordoning all nodes to ensure clean state from prior tests")
			cmd := exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			for _, nodeName := range strings.Fields(string(output)) {
				cmd = exec.Command("kubectl", "uncordon", nodeName)
				_, _ = utils.Run(cmd) // ignore error if already uncordoned
			}

			By("creating test namespace with enable annotation")
			cmd = exec.Command("kubectl", "create", "namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment with 1 replica and maxUnavailable=0")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-hpa",
				Namespace:      testNs,
				Replicas:       1,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-hpa", testNs)
			Expect(err).NotTo(HaveOccurred())

			By("creating an HPA targeting the deployment")
			err = createHPA("nginx-hpa", testNs, "nginx-hpa", 1, 5)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB and EvictionAutoScaler are created")
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			evictionClient, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())

			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-hpa")
			}, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNs, "nginx-hpa")
			}, time.Minute, time.Second).Should(Succeed())

			By("finding the node the pod runs on")
			var pods corev1.PodList
			err = clientset.List(ctx, &pods, client.InNamespace(testNs))
			Expect(err).NotTo(HaveOccurred())
			Expect(pods.Items).NotTo(BeEmpty())
			nodeName := pods.Items[0].Spec.NodeName
			fmt.Printf("nginx-hpa pod running on node %s\n", nodeName)

			By("cordoning the node to trigger eviction surge")
			var node corev1.Node
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the HPA gets the evictionSurgeReplicas annotation (surge marker)")
			EventuallyWithOffset(1, func() error {
				return verifyHPAAnnotation(ctx, clientset, testNs, "nginx-hpa",
					"evictionSurgeReplicas", "2")
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the HPA minReplicas is surged to 2 (not the deployment replicas)")
			EventuallyWithOffset(1, func() error {
				return verifyHPAMinReplicas(ctx, clientset, testNs, "nginx-hpa", 2)
			}, time.Minute, time.Second).Should(Succeed())

			By("waiting for deployment to scale to 2 available replicas")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-hpa"}, &dep); err != nil {
					return err
				}
				if dep.Status.AvailableReplicas < 2 {
					return fmt.Errorf("expected 2 available replicas, got %d", dep.Status.AvailableReplicas)
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("draining the node to trigger evictions")
			drain := func() error {
				var podList corev1.PodList
				err := clientset.List(ctx, &podList, client.InNamespace(testNs),
					client.MatchingFields{"spec.nodeName": nodeName})
				if err != nil {
					return err
				}
				for _, p := range podList.Items {
					err = evictionClient.PolicyV1().Evictions(p.Namespace).Evict(ctx, &policy.Eviction{
						ObjectMeta: p.ObjectMeta,
					})
					if err != nil {
						return fmt.Errorf("failed to evict %s: %w", p.Name, err)
					}
				}
				return nil
			}
			EventuallyWithOffset(1, drain, time.Minute, time.Second).Should(Succeed())

			By("verifying HPA minReplicas reverts to 1 after cooldown")
			EventuallyWithOffset(1, func() error {
				return verifyHPAMinReplicas(ctx, clientset, testNs, "nginx-hpa", 1)
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the evictionSurgeReplicas annotation is removed from HPA")
			EventuallyWithOffset(1, func() error {
				return verifyHPANoAnnotation(ctx, clientset, testNs, "nginx-hpa",
					"evictionSurgeReplicas")
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("uncordoning the node")
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = false
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			By("cleaning up HPA test resources")
			deleteHPA("nginx-hpa", testNs)
			deleteDeployment("nginx-hpa", testNs)
			cmd = exec.Command("kubectl", "delete", "namespace", testNs)
			_, _ = utils.Run(cmd)
		})

		It("should not crash when Deployment Safeguards blocks the surge write in an AKS-owned namespace", func() {
			ctx := context.Background()
			testNs := "test-ds-block"

			By("uncordoning all nodes to ensure clean state from prior tests")
			cmd := exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			for _, nodeName := range strings.Fields(string(output)) {
				cmd = exec.Command("kubectl", "uncordon", nodeName)
				_, _ = utils.Run(cmd)
			}

			By("creating test namespace with enable annotation and ds-block label")
			cmd = exec.Command("kubectl", "create", "namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "label", "namespace", testNs, "ds-block=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment with 1 replica and maxUnavailable=0")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-ds",
				Namespace:      testNs,
				Replicas:       1,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-ds", testNs)
			Expect(err).NotTo(HaveOccurred())

			By("building a client")
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB and EvictionAutoScaler are created")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-ds")
			}, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNs, "nginx-ds")
			}, time.Minute, time.Second).Should(Succeed())

			By("installing a ValidatingAdmissionPolicy that blocks Deployment writes (simulating DS)")
			err = applyDSBlockPolicy()
			Expect(err).NotTo(HaveOccurred())
			defer deleteDSBlockPolicy()

			By("waiting for the DS policy to become enforced")
			EventuallyWithOffset(1, func() error {
				var deployment appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-ds"}, &deployment); err != nil {
					return err
				}
				if deployment.Annotations == nil {
					deployment.Annotations = map[string]string{}
				}
				deployment.Annotations["ds-probe"] = "1"
				err := clientset.Update(ctx, &deployment)
				if err == nil {
					return fmt.Errorf("expected DS policy to block the deployment write, but it succeeded")
				}
				if !errors.IsForbidden(err) {
					return fmt.Errorf("expected HTTP 403 Forbidden from DS policy, got: %w", err)
				}
				if !strings.Contains(err.Error(), "Deployment Safeguards: writes to Deployments are blocked") {
					return fmt.Errorf("expected DS policy denial message, got: %w", err)
				}
				return nil
			}, time.Minute, 2*time.Second).Should(Succeed())

			By("recording the controller-manager pod baseline before the surge")
			baselineName, baselineRestarts, err := controllerPodStatus(ctx, clientset)
			Expect(err).NotTo(HaveOccurred())
			fmt.Printf("controller pod %s baseline restarts=%d\n", baselineName, baselineRestarts)

			By("finding the node the pod runs on")
			var pods corev1.PodList
			err = clientset.List(ctx, &pods, client.InNamespace(testNs))
			Expect(err).NotTo(HaveOccurred())
			Expect(pods.Items).NotTo(BeEmpty())
			nodeName := pods.Items[0].Spec.NodeName
			fmt.Printf("nginx-ds pod running on node %s\n", nodeName)

			By("cordoning the node to trigger an eviction surge (which DS will block)")
			var node corev1.Node
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the controller records the forbidden surge as terminal")
			EventuallyWithOffset(1, func() error {
				var ea types.EvictionAutoScaler
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-ds"}, &ea); err != nil {
					return err
				}
				condition := meta.FindStatusCondition(ea.Status.Conditions, "Degraded")
				if condition == nil {
					return fmt.Errorf("expected Degraded condition")
				}
				if meta.FindStatusCondition(ea.Status.Conditions, "Ready") != nil {
					return fmt.Errorf("expected Ready condition to be removed")
				}
				if condition.Reason != "SurgeForbidden" {
					return fmt.Errorf("expected SurgeForbidden reason, got %q", condition.Reason)
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the deployment never surges because the write is blocked")
			ConsistentlyWithOffset(1, func() (int32, error) {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-ds"}, &dep); err != nil {
					return 0, err
				}
				if dep.Spec.Replicas == nil {
					return 0, fmt.Errorf("deployment replicas is nil")
				}
				return *dep.Spec.Replicas, nil
			}, time.Minute, 5*time.Second).Should(Equal(int32(1)))

			By("verifying the controller-manager pod stays healthy (no crash, panic, or restart)")
			ConsistentlyWithOffset(1, func() error {
				name, restarts, err := controllerPodStatus(ctx, clientset)
				if err != nil {
					return err
				}
				if restarts > baselineRestarts {
					return fmt.Errorf("controller pod %s restarted (%d -> %d)", name, baselineRestarts, restarts)
				}
				return nil
			}, time.Minute, 5*time.Second).Should(Succeed())

			By("cleaning up: removing DS policy, uncordoning, deleting resources")
			deleteDSBlockPolicy()
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = false
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())
			deleteDeployment("nginx-ds", testNs)
			cmd = exec.Command("kubectl", "delete", "namespace", testNs)
			_, _ = utils.Run(cmd)
		})

		// Test 3b: PDB minAvailable should use HPA minReplicas, not deployment replicas
		It("should create PDB with minAvailable from HPA minReplicas when HPA targets the deployment", func() {
			ctx := context.Background()
			testNs := "test-hpa-pdb-min"

			By("creating test namespace with enable annotation")
			cmd := exec.Command("kubectl", "create", "namespace", testNs)
			_, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment with 3 replicas and maxUnavailable=0")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-hpa-pdb",
				Namespace:      testNs,
				Replicas:       3,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-hpa-pdb", testNs)
			Expect(err).NotTo(HaveOccurred())

			By("creating an HPA targeting the deployment with minReplicas=2")
			err = createHPA("nginx-hpa-pdb", testNs, "nginx-hpa-pdb", 2, 10)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB is created with minAvailable=2 (from HPA minReplicas, not deployment replicas=3)")
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())

			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-hpa-pdb")
			}, time.Minute, time.Second).Should(Succeed())

			EventuallyWithOffset(1, func() error {
				return verifyPdbMinAvailable(ctx, clientset, testNs, "nginx-hpa-pdb", 2)
			}, 30*time.Second, time.Second).Should(Succeed())

			By("scaling deployment replicas to 5 manually (simulating HPA scale-up)")
			cmd = exec.Command("kubectl", "scale", "deployment", "nginx-hpa-pdb",
				"--replicas=5", "--namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to have 5 replicas ready")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-hpa-pdb"}, &dep); err != nil {
					return err
				}
				if dep.Status.AvailableReplicas < 5 {
					return fmt.Errorf("expected 5 available replicas, got %d", dep.Status.AvailableReplicas)
				}
				return nil
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying PDB minAvailable stays at 2 (HPA min), not 5 (deployment replicas)")
			// Give the controller time to reconcile the deployment change
			time.Sleep(5 * time.Second)
			EventuallyWithOffset(1, func() error {
				return verifyPdbMinAvailable(ctx, clientset, testNs, "nginx-hpa-pdb", 2)
			}, 30*time.Second, time.Second).Should(Succeed())

			By("updating HPA minReplicas from 2 to 3 to test AutoscalerToPDBReconciler")
			cmd = exec.Command("kubectl", "patch", "hpa", "nginx-hpa-pdb",
				"--namespace", testNs,
				"--type=merge", "-p", `{"spec":{"minReplicas":3}}`)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB minAvailable updates to 3 (tracks HPA minReplicas change)")
			EventuallyWithOffset(1, func() error {
				return verifyPdbMinAvailable(ctx, clientset, testNs, "nginx-hpa-pdb", 3)
			}, time.Minute, time.Second).Should(Succeed())

			By("cleaning up HPA PDB test resources")
			deleteHPA("nginx-hpa-pdb", testNs)
			deleteDeployment("nginx-hpa-pdb", testNs)
			cmd = exec.Command("kubectl", "delete", "namespace", testNs)
			_, _ = utils.Run(cmd)
		})

		// Test 4: KEDA surge strategy - when a ScaledObject exists, surge by updating minReplicaCount
		It("should surge via KEDA ScaledObject minReplicaCount when a ScaledObject targets the deployment", func() {
			ctx := context.Background()
			testNs := "test-keda-surge"

			By("uncordoning all nodes to ensure clean state from prior tests")
			cmd := exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}")
			output, err := utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())
			for _, nodeName := range strings.Fields(string(output)) {
				cmd = exec.Command("kubectl", "uncordon", nodeName)
				_, _ = utils.Run(cmd)
			}

			By("installing KEDA on the cluster")
			err = installKEDA()
			Expect(err).NotTo(HaveOccurred())

			By("verifying KEDA operator is running")
			EventuallyWithOffset(1, func() error {
				var pods corev1.PodList
				config, cErr := clientcmd.BuildConfigFromFlags("",
					filepath.Join(homedir.HomeDir(), ".kube", "config"))
				if cErr != nil {
					return cErr
				}
				cs, cErr := client.New(config, client.Options{Scheme: scheme})
				if cErr != nil {
					return cErr
				}
				if err := cs.List(ctx, &pods, client.InNamespace("keda"),
					client.MatchingLabels{"app": "keda-operator"}); err != nil {
					return err
				}
				for _, p := range pods.Items {
					if p.Status.Phase == corev1.PodRunning {
						fmt.Printf("KEDA operator pod %s running on %s\n", p.Name, p.Spec.NodeName)
						return nil
					}
				}
				return fmt.Errorf("no running KEDA operator pod found")
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("creating test namespace with enable annotation")
			cmd = exec.Command("kubectl", "create", "namespace", testNs)
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			cmd = exec.Command("kubectl", "annotate", "namespace", testNs,
				"eviction-autoscaler.azure.com/enable=true")
			_, err = utils.Run(cmd)
			Expect(err).NotTo(HaveOccurred())

			By("creating a deployment with 1 replica and maxUnavailable=0")
			err = createDeployment(deploymentConfig{
				Name:           "nginx-keda",
				Namespace:      testNs,
				Replicas:       1,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for deployment to be ready")
			err = waitForDeployment("nginx-keda", testNs)
			Expect(err).NotTo(HaveOccurred())

			By("creating a KEDA ScaledObject targeting the deployment")
			err = createKEDAScaledObject("nginx-keda", testNs, "nginx-keda", 1, 5)
			Expect(err).NotTo(HaveOccurred())

			By("verifying PDB and EvictionAutoScaler are created")
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			evictionClient, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())

			By("verifying KEDA ScaledObject is ready")
			EventuallyWithOffset(1, func() error {
				soCmd := exec.Command("kubectl", "get", "scaledobject", "nginx-keda",
					"-n", testNs, "-o",
					"jsonpath={.status.conditions[?(@.type=='Ready')].status}")
				soOut, err := utils.Run(soCmd)
				if err != nil {
					return err
				}
				status := strings.TrimSpace(string(soOut))
				if status != "True" {
					// Dump full status for debugging
					dCmd := exec.Command("kubectl", "get", "scaledobject", "nginx-keda",
						"-n", testNs, "-o", "jsonpath={.status}")
					dOut, _ := utils.Run(dCmd)
					return fmt.Errorf("ScaledObject not ready (status=%s), full: %s", status, string(dOut))
				}
				fmt.Println("KEDA ScaledObject is Ready")
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying controller pod location")
			var ctrlPods corev1.PodList
			err = clientset.List(ctx, &ctrlPods, client.InNamespace(namespace),
				client.MatchingLabels{"app.kubernetes.io/name": "eviction-autoscaler"})
			Expect(err).NotTo(HaveOccurred())
			for _, p := range ctrlPods.Items {
				fmt.Printf("controller pod %s running on node %s\n", p.Name, p.Spec.NodeName)
			}

			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, testNs, "nginx-keda")
			}, time.Minute, time.Second).Should(Succeed())
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, testNs, "nginx-keda")
			}, time.Minute, time.Second).Should(Succeed())

			By("finding the node the pod runs on")
			var nodeName string
			EventuallyWithOffset(1, func() error {
				var pods corev1.PodList
				err = clientset.List(ctx, &pods, client.InNamespace(testNs))
				if err != nil {
					return err
				}
				for _, p := range pods.Items {
					if p.Status.Phase == corev1.PodRunning && p.Spec.NodeName != "" {
						nodeName = p.Spec.NodeName
						return nil
					}
				}
				return fmt.Errorf("no running pod found in namespace %s", testNs)
			}, time.Minute, time.Second).Should(Succeed())
			fmt.Printf("nginx-keda pod running on node %s\n", nodeName)

			By("ensuring controller pod is NOT on the same node as nginx-keda pod")
			for _, p := range ctrlPods.Items {
				if p.Spec.NodeName == nodeName {
					fmt.Printf("WARNING: controller pod %s is on same node %s as nginx-keda pod\n",
						p.Name, nodeName)
				}
			}

			By("cordoning the node to trigger eviction surge")
			var node corev1.Node
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the ScaledObject gets the evictionSurgeReplicas annotation (surge marker)")
			EventuallyWithOffset(1, func() error {
				return verifyKEDAScaledObjectAnnotation("nginx-keda", testNs,
					"evictionSurgeReplicas", "2")
			}, 2*time.Minute, time.Second).Should(Succeed(), func() string {
				// On failure, dump controller logs and ScaledObject state for diagnosis
				logCmd := exec.Command("kubectl", "logs", "-n", namespace,
					"-l", "app.kubernetes.io/name=eviction-autoscaler",
					"--tail=50")
				logOut, _ := utils.Run(logCmd)
				soCmd := exec.Command("kubectl", "get", "scaledobject", "nginx-keda",
					"-n", testNs, "-o", "yaml")
				soOut, _ := utils.Run(soCmd)
				depCmd := exec.Command("kubectl", "get", "deployment", "nginx-keda",
					"-n", testNs, "-o", "jsonpath={.metadata.annotations}")
				depOut, _ := utils.Run(depCmd)
				return fmt.Sprintf(
					"=== Controller logs (last 50) ===\n%s\n"+
						"=== ScaledObject ===\n%s\n"+
						"=== Deployment annotations ===\n%s",
					string(logOut), string(soOut), string(depOut))
			})

			By("verifying the ScaledObject minReplicaCount is surged to 2")
			EventuallyWithOffset(1, func() error {
				return verifyKEDAScaledObjectMinReplicas("nginx-keda", testNs, 2)
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying original-min-replicas annotation is set on ScaledObject during surge")
			EventuallyWithOffset(1, func() error {
				return verifyKEDAScaledObjectAnnotation("nginx-keda", testNs,
					"eviction-autoscaler.azure.com/original-min-replicas", "1")
			}, 30*time.Second, time.Second).Should(Succeed())

			By("verifying deployment does NOT have evictionSurgeReplicas annotation (should be on ScaledObject only)")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-keda"}, &dep); err != nil {
					return err
				}
				if _, ok := dep.Annotations["evictionSurgeReplicas"]; ok {
					return fmt.Errorf("deployment should NOT have evictionSurgeReplicas annotation during KEDA surge")
				}
				if _, ok := dep.Annotations["eviction-autoscaler.azure.com/original-min-replicas"]; ok {
					return fmt.Errorf("deployment should NOT have original-min-replicas annotation during KEDA surge")
				}
				return nil
			}, 30*time.Second, time.Second).Should(Succeed())

			By("waiting for deployment to scale to 2 available replicas")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: testNs, Name: "nginx-keda"}, &dep); err != nil {
					return err
				}
				if dep.Status.AvailableReplicas < 2 {
					return fmt.Errorf("expected 2 available replicas, got %d", dep.Status.AvailableReplicas)
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("draining the node to trigger evictions")
			drain := func() error {
				var podList corev1.PodList
				err := clientset.List(ctx, &podList, client.InNamespace(testNs),
					client.MatchingFields{"spec.nodeName": nodeName})
				if err != nil {
					return err
				}
				for _, p := range podList.Items {
					err = evictionClient.PolicyV1().Evictions(p.Namespace).Evict(ctx, &policy.Eviction{
						ObjectMeta: p.ObjectMeta,
					})
					if err != nil {
						return fmt.Errorf("failed to evict %s: %w", p.Name, err)
					}
				}
				return nil
			}
			EventuallyWithOffset(1, drain, time.Minute, time.Second).Should(Succeed())

			By("verifying ScaledObject minReplicaCount reverts to 1 after cooldown")
			EventuallyWithOffset(1, func() error {
				return verifyKEDAScaledObjectMinReplicas("nginx-keda", testNs, 1)
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying the evictionSurgeReplicas annotation is removed from ScaledObject")
			EventuallyWithOffset(1, func() error {
				return verifyKEDAScaledObjectNoAnnotation("nginx-keda", testNs,
					"evictionSurgeReplicas")
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("verifying original-min-replicas annotation is removed from ScaledObject after revert")
			EventuallyWithOffset(1, func() error {
				return verifyKEDAScaledObjectNoAnnotation("nginx-keda", testNs,
					"eviction-autoscaler.azure.com/original-min-replicas")
			}, 30*time.Second, time.Second).Should(Succeed())

			By("verifying PDB minAvailable tracks ScaledObject minReplicaCount (back to 1)")
			EventuallyWithOffset(1, func() error {
				return verifyPdbMinAvailable(ctx, clientset, testNs, "nginx-keda", 1)
			}, time.Minute, time.Second).Should(Succeed())

			By("uncordoning the node")
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = false
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			// Keep KEDA and its CRDs until AfterAll deletes the shared cluster.
			// Later specs reuse controller replicas with registered ScaledObject informers.
			By("cleaning up KEDA test workload resources")
			deleteKEDAScaledObject("nginx-keda", testNs)
			deleteDeployment("nginx-keda", testNs)
			cmd = exec.Command("kubectl", "delete", "namespace", testNs)
			_, _ = utils.Run(cmd)
		})

		It("should surge and scale back down for an AKS-owned namespace (kube-system)", func() {
			ctx := context.Background()
			const aksNs = "kube-system"
			const depName = "nginx-aks-surge"

			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			evictionClient, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())

			By("uncordoning all nodes to ensure a clean starting state")
			nodesOut, err := utils.Run(exec.Command("kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}"))
			Expect(err).NotTo(HaveOccurred())
			for _, n := range strings.Fields(string(nodesOut)) {
				_, _ = utils.Run(exec.Command("kubectl", "uncordon", n))
			}

			By("creating a deployment in kube-system with no enable annotation (AKS-owned is always managed)")
			err = createDeployment(deploymentConfig{
				Name:           depName,
				Namespace:      aksNs,
				Replicas:       1,
				MaxUnavailable: 0,
			})
			Expect(err).NotTo(HaveOccurred())

			By("waiting for the deployment to be ready")
			Expect(waitForDeployment(depName, aksNs)).To(Succeed())

			By("verifying EA manages it: a PDB is created even without an enable annotation")
			EventuallyWithOffset(1, func() error {
				return verifyPdbCreated(ctx, clientset, aksNs, depName)
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the EvictionAutoScaler CR is created")
			EventuallyWithOffset(1, func() error {
				return verifyEvictionAutoScalerCreated(ctx, clientset, aksNs, depName)
			}, time.Minute, time.Second).Should(Succeed())

			By("finding the node the pod runs on")
			var pods corev1.PodList
			err = clientset.List(ctx, &pods, client.InNamespace(aksNs), client.MatchingLabels{"app": depName})
			Expect(err).NotTo(HaveOccurred())
			Expect(pods.Items).NotTo(BeEmpty())
			nodeName := pods.Items[0].Spec.NodeName

			By("cordoning the node to trigger an eviction surge")
			var node corev1.Node
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = true
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the deployment gets the evictionSurgeReplicas annotation (surge happened)")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: aksNs, Name: depName}, &dep); err != nil {
					return err
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; !ok {
					return fmt.Errorf("evictionSurgeReplicas annotation not added yet")
				}
				return nil
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the deployment surges to 2 available replicas")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: aksNs, Name: depName}, &dep); err != nil {
					return err
				}
				if dep.Status.AvailableReplicas < 2 {
					return fmt.Errorf("expected 2 available replicas, got %d", dep.Status.AvailableReplicas)
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("draining the node to complete the eviction")
			drain := func() error {
				var podList corev1.PodList
				if err := clientset.List(ctx, &podList, client.InNamespace(aksNs),
					client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
					return err
				}
				for _, pod := range podList.Items {
					if pod.Labels["app"] != depName {
						continue
					}
					if err := evictionClient.PolicyV1().Evictions(pod.Namespace).Evict(ctx, &policy.Eviction{
						ObjectMeta: pod.ObjectMeta,
					}); err != nil {
						return fmt.Errorf("failed to evict %s: %w", pod.Name, err)
					}
				}
				return nil
			}
			EventuallyWithOffset(1, drain, time.Minute, time.Second).Should(Succeed())

			By("verifying the deployment scales back down to 1 and clears the surge annotation")
			EventuallyWithOffset(1, func() error {
				var dep appsv1.Deployment
				if err := clientset.Get(ctx, client.ObjectKey{Namespace: aksNs, Name: depName}, &dep); err != nil {
					return err
				}
				if dep.Spec.Replicas == nil || *dep.Spec.Replicas != 1 {
					return fmt.Errorf("expected 1 replica after cooldown, got %v", dep.Spec.Replicas)
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; ok {
					return fmt.Errorf("evictionSurgeReplicas annotation not removed")
				}
				return nil
			}, 2*time.Minute, time.Second).Should(Succeed())

			By("uncordoning the node")
			err = clientset.Get(ctx, client.ObjectKey{Name: nodeName}, &node)
			Expect(err).NotTo(HaveOccurred())
			node.Spec.Unschedulable = false
			err = clientset.Update(ctx, &node)
			Expect(err).NotTo(HaveOccurred())

			By("cleaning up the kube-system test deployment")
			deleteDeployment(depName, aksNs)
		})

		It("should reject an AKS-owned namespace in actionedNamespaces and refuse to start", func() {
			ctx := context.Background()
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())

			By("uninstalling the existing eviction-autoscaler to reconfigure")
			cmd := exec.Command("helm", "uninstall", "eviction-autoscaler", "--namespace", namespace)
			_, _ = utils.Run(cmd)
			time.Sleep(10 * time.Second)

			By("installing eviction-autoscaler with kube-system (AKS-owned) in actionedNamespaces")
			projectimage := "evictionautoscaler:e2etest"
			imgParts := strings.Split(projectimage, ":")
			Expect(imgParts).To(HaveLen(2), "expected image to be of the form <repository>:<tag>")
			repo := imgParts[0]
			tag := imgParts[1]
			helmArgs := []string{
				"upgrade", "--install", "eviction-autoscaler", "helm/eviction-autoscaler",
				"--namespace", namespace, "--create-namespace",
				"--set", fmt.Sprintf("image.repository=%s", repo),
				"--set", fmt.Sprintf("image.tag=%s", tag),
				"--set", "image.pullPolicy=IfNotPresent",
				"--set", "controllerConfig.pdb.create=true",
				// kube-system is AKS-owned; the controller must reject it and exit rather than start.
				"--set", "controllerConfig.namespaces.actionedNamespaces[0]=kube-system",
			}
			cmd = exec.Command("helm", helmArgs...)
			_, err = utils.Run(cmd)
			ExpectWithOffset(1, err).NotTo(HaveOccurred())

			By("verifying the controller never becomes available (it exits on the rejected config)")
			cmd = exec.Command("kubectl", "wait", "--for=condition=available",
				"deployment/eviction-autoscaler", "--namespace", namespace, "--timeout=60s")
			_, err = utils.Run(cmd)
			Expect(err).To(HaveOccurred(),
				"deployment must not become available with an AKS-owned namespace in actionedNamespaces")

			By("verifying a controller pod is crashlooping because the config was rejected")
			Eventually(func() (bool, error) {
				pods := &corev1.PodList{}
				if err := clientset.List(ctx, pods, client.InNamespace(namespace),
					client.MatchingLabels{"app.kubernetes.io/name": "eviction-autoscaler"}); err != nil {
					return false, err
				}
				for _, pod := range pods.Items {
					for _, cs := range pod.Status.ContainerStatuses {
						if cs.RestartCount > 0 {
							return true, nil
						}
						if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
							return true, nil
						}
					}
				}
				return false, nil
			}, 2*time.Minute, 5*time.Second).Should(BeTrue(), "expected a crashlooping controller pod")

			By("confirming the rejection reason is logged")
			Eventually(func() (string, error) {
				pods := &corev1.PodList{}
				if err := clientset.List(ctx, pods, client.InNamespace(namespace),
					client.MatchingLabels{"app.kubernetes.io/name": "eviction-autoscaler"}); err != nil {
					return "", err
				}
				if len(pods.Items) == 0 {
					return "", fmt.Errorf("no controller pod found")
				}
				logCmd := exec.Command("kubectl", "logs", pods.Items[0].Name,
					"--namespace", namespace, "--all-containers", "--tail=-1")
				out, _ := utils.Run(logCmd)
				return string(out), nil
			}, 2*time.Minute, 5*time.Second).Should(ContainSubstring("may not contain an AKS-owned namespace"))
		})
	})

	Context("ZeroSurgeOverride namespace scope", func() {
		const projectimage = "evictionautoscaler:e2etest"

		// installWithScope (re)installs the controller with the zero-maxSurge override set to an
		// absolute 2 and the given namespace allowlist (empty ⇒ fleet-wide). enabledByDefault=true
		// so freshly-created test namespaces are EAS-managed without needing an enable annotation.
		installWithScope := func(scopeNamespaces ...string) error {
			imgParts := strings.Split(projectimage, ":")
			if len(imgParts) != 2 {
				return fmt.Errorf("expected image of the form <repository>:<tag>, got %q", projectimage)
			}
			args := []string{
				"upgrade", "--install", "eviction-autoscaler", "helm/eviction-autoscaler",
				"--namespace", namespace, "--create-namespace",
				"--set", fmt.Sprintf("image.repository=%s", imgParts[0]),
				"--set", fmt.Sprintf("image.tag=%s", imgParts[1]),
				"--set", "image.pullPolicy=IfNotPresent",
				"--set", "controllerConfig.pdb.create=true",
				"--set", "controllerConfig.namespaces.enabledByDefault=true",
				"--set", "controllerConfig.zeroSurgeOverride=2",
			}
			for i, ns := range scopeNamespaces {
				args = append(args, "--set", fmt.Sprintf("controllerConfig.zeroSurgeOverrideNamespaces[%d]=%s", i, ns))
			}
			_, err := utils.Run(exec.Command("helm", args...))
			return err
		}

		It("should refuse to start when the override scope contains an invalid namespace name", func() {
			ctx := context.Background()
			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())

			By("uninstalling the existing eviction-autoscaler to reconfigure")
			_, _ = utils.Run(exec.Command("helm", "uninstall", "eviction-autoscaler", "--namespace", namespace))
			time.Sleep(10 * time.Second)

			By("installing with an invalid namespace (uppercase) in zeroSurgeOverrideNamespaces")
			// "Bad_NS" is not a valid DNS-1123 label; ParseNamespaceList must reject it at startup.
			Expect(installWithScope("Bad_NS")).To(Succeed())

			By("verifying the controller never becomes available (it exits on the rejected config)")
			_, err = utils.Run(exec.Command("kubectl", "wait", "--for=condition=available",
				"deployment/eviction-autoscaler", "--namespace", namespace, "--timeout=60s"))
			Expect(err).To(HaveOccurred(),
				"deployment must not become available with an invalid namespace in the override scope")

			By("verifying a controller pod is crashlooping because the config was rejected")
			Eventually(func() (bool, error) {
				pods := &corev1.PodList{}
				if err := clientset.List(ctx, pods, client.InNamespace(namespace),
					client.MatchingLabels{"app.kubernetes.io/name": "eviction-autoscaler"}); err != nil {
					return false, err
				}
				for _, pod := range pods.Items {
					for _, cs := range pod.Status.ContainerStatuses {
						if cs.RestartCount > 0 {
							return true, nil
						}
						if cs.State.Waiting != nil && cs.State.Waiting.Reason == "CrashLoopBackOff" {
							return true, nil
						}
					}
				}
				return false, nil
			}, 2*time.Minute, 5*time.Second).Should(BeTrue(), "expected a crashlooping controller pod")

			By("confirming the rejection reason is logged")
			Eventually(func() (string, error) {
				pods := &corev1.PodList{}
				if err := clientset.List(ctx, pods, client.InNamespace(namespace),
					client.MatchingLabels{"app.kubernetes.io/name": "eviction-autoscaler"}); err != nil {
					return "", err
				}
				if len(pods.Items) == 0 {
					return "", fmt.Errorf("no controller pod found")
				}
				out, _ := utils.Run(exec.Command("kubectl", "logs", pods.Items[0].Name,
					"--namespace", namespace, "--all-containers", "--tail=-1"))
				return string(out), nil
			}, 2*time.Minute, 5*time.Second).Should(ContainSubstring("invalid namespace"))
		})

		It("surges an in-scope maxSurge:0 workload during a drain but degrades an out-of-scope one", func() {
			ctx := context.Background()
			inScopeNs := "zso-e2e-in-scope"
			outScopeNs := "zso-e2e-out-scope"

			By("reinstalling the controller scoped to only the in-scope namespace")
			_, _ = utils.Run(exec.Command("helm", "uninstall", "eviction-autoscaler", "--namespace", namespace))
			time.Sleep(10 * time.Second)
			Expect(installWithScope(inScopeNs)).To(Succeed())

			_, err := utils.Run(exec.Command("kubectl", "wait", "--for=condition=available",
				"deployment/eviction-autoscaler", "--namespace", namespace, "--timeout=300s"))
			Expect(err).NotTo(HaveOccurred())

			config, err := clientcmd.BuildConfigFromFlags("", filepath.Join(homedir.HomeDir(), ".kube", "config"))
			Expect(err).NotTo(HaveOccurred())
			clientset, err := client.New(config, client.Options{Scheme: scheme})
			Expect(err).NotTo(HaveOccurred())
			evictionClient, err := kubernetes.NewForConfig(config)
			Expect(err).NotTo(HaveOccurred())

			for _, ns := range []string{inScopeNs, outScopeNs} {
				_, _ = utils.Run(exec.Command("kubectl", "create", "namespace", ns))
				// A Recreate-strategy workload resolves maxSurge to 0 (only the override can
				// drive it) AND still gets an EAS-created PDB — unlike a RollingUpdate maxSurge:0,
				// which is either rejected by Kubernetes (maxUnavailable must be >0) or has its
				// PDB skipped (shouldSkipPDBCreation skips maxUnavailable!=0).
				Expect(createDeployment(deploymentConfig{
					Name: "nginx-zso", Namespace: ns, Replicas: 2, Recreate: true,
				})).To(Succeed())
				Expect(waitForDeployment("nginx-zso", ns)).To(Succeed())
			}

			By("waiting for the controller to create the PDB and EvictionAutoScaler in both namespaces")
			for _, ns := range []string{inScopeNs, outScopeNs} {
				EventuallyWithOffset(1, func() error { return verifyPdbCreated(ctx, clientset, ns, "nginx-zso") },
					2*time.Minute, time.Second).Should(Succeed())
				EventuallyWithOffset(1, func() error { return verifyEvictionAutoScalerCreated(ctx, clientset, ns, "nginx-zso") },
					2*time.Minute, time.Second).Should(Succeed())
			}

			By("cordoning every node that hosts either workload's pods")
			// Kind runs multiple workers, so the two workloads may land on different nodes. Cordon
			// all nodes hosting either workload so the out-of-scope pods are genuinely drained too —
			// otherwise the negative assertion below would pass vacuously.
			cordonedNodes := map[string]struct{}{}
			for _, ns := range []string{inScopeNs, outScopeNs} {
				list := &corev1.PodList{}
				Expect(clientset.List(ctx, list, client.InNamespace(ns))).To(Succeed())
				Expect(list.Items).NotTo(BeEmpty())
				for _, p := range list.Items {
					cordonedNodes[p.Spec.NodeName] = struct{}{}
				}
			}
			for nodeName := range cordonedNodes {
				node := &corev1.Node{}
				Expect(clientset.Get(ctx, client.ObjectKey{Name: nodeName}, node)).To(Succeed())
				node.Spec.Unschedulable = true
				Expect(clientset.Update(ctx, node)).To(Succeed())
			}

			By("evicting both workloads' pods on the cordoned nodes to trigger blocked drains")
			evictOnCordoned := func(ns string) error {
				list := &corev1.PodList{}
				if err := clientset.List(ctx, list, client.InNamespace(ns)); err != nil {
					return err
				}
				for _, p := range list.Items {
					if _, cordoned := cordonedNodes[p.Spec.NodeName]; !cordoned {
						continue
					}
					err := evictionClient.PolicyV1().Evictions(ns).Evict(ctx, &policy.Eviction{
						ObjectMeta: v1.ObjectMeta{Name: p.Name, Namespace: ns},
					})
					// A PDB legitimately blocks the eviction (429) — that is exactly the blocked
					// drain we want; only other errors are real failures.
					if err != nil && !errors.IsTooManyRequests(err) {
						return fmt.Errorf("evict %s/%s: %w", ns, p.Name, err)
					}
				}
				return nil
			}
			Eventually(func() error {
				if e := evictOnCordoned(inScopeNs); e != nil {
					return e
				}
				return evictOnCordoned(outScopeNs)
			}, time.Minute, time.Second).Should(Succeed())

			By("verifying the in-scope workload is surged (override applied)")
			EventuallyWithOffset(1, func() error {
				dep := &appsv1.Deployment{}
				if err := clientset.Get(ctx, client.ObjectKey{Name: "nginx-zso", Namespace: inScopeNs}, dep); err != nil {
					return err
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; !ok {
					return fmt.Errorf("expected in-scope workload to be surged")
				}
				return nil
			}, 2*time.Minute, 2*time.Second).Should(Succeed())

			By("verifying the out-of-scope EvictionAutoScaler goes Degraded and the workload is not surged")
			EventuallyWithOffset(1, func() error {
				ea := &types.EvictionAutoScaler{}
				if err := clientset.Get(ctx, client.ObjectKey{Name: "nginx-zso", Namespace: outScopeNs}, ea); err != nil {
					return err
				}
				cond := meta.FindStatusCondition(ea.Status.Conditions, "Degraded")
				if cond == nil || cond.Reason != "UnsupportedAutoscalerConfiguration" {
					return fmt.Errorf("expected Degraded=UnsupportedAutoscalerConfiguration, got %v", cond)
				}
				return nil
			}, 2*time.Minute, 2*time.Second).Should(Succeed())

			By("confirming the out-of-scope workload is never surged")
			ConsistentlyWithOffset(1, func() error {
				dep := &appsv1.Deployment{}
				if err := clientset.Get(ctx, client.ObjectKey{Name: "nginx-zso", Namespace: outScopeNs}, dep); err != nil {
					return err
				}
				if _, ok := dep.Annotations[controller.EvictionSurgeReplicasAnnotationKey]; ok {
					return fmt.Errorf("out-of-scope workload must not be surged")
				}
				if dep.Spec.Replicas != nil && *dep.Spec.Replicas != 2 {
					return fmt.Errorf("out-of-scope replicas changed to %d", *dep.Spec.Replicas)
				}
				return nil
			}, 20*time.Second, 5*time.Second).Should(Succeed())

			By("uncordoning the nodes")
			for nodeName := range cordonedNodes {
				node := &corev1.Node{}
				Expect(clientset.Get(ctx, client.ObjectKey{Name: nodeName}, node)).To(Succeed())
				node.Spec.Unschedulable = false
				Expect(clientset.Update(ctx, node)).To(Succeed())
			}
		})
	})
})

