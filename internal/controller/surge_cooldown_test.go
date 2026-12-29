package controllers

import (
	"context"
	"testing"
	"time"

	v1 "github.com/azure/eviction-autoscaler/api/v1"
	"github.com/azure/eviction-autoscaler/internal/namespacefilter"
	kedav1alpha1 "github.com/kedacore/keda/v2/apis/keda/v1alpha1"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// allowAllNamespaces lets a unit test reach the cooldown path without a Namespace object.
type allowAllNamespaces struct{}

func (allowAllNamespaces) Filter(context.Context, namespacefilter.Reader, string) (bool, error) {
	return true, nil
}

// TestReconcileCooldownDeploymentMarkerWins: a Deployment surge is marked on the
// Deployment. An HPA created afterward makes detectSurgeApplier select the HPA.
// Cooldown scale-down must revert the Deployment that holds the marker and leave
// the new HPA's minReplicas alone.
func TestReconcileCooldownDeploymentMarkerWins(t *testing.T) {
	g := NewWithT(t)
	ctx := context.Background()
	const name, ns = "cd-app", "cd-ns"
	key := client.ObjectKey{Name: name, Namespace: ns}

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: ns, Generation: 2,
			Annotations: map[string]string{
				EvictionSurgeReplicasAnnotationKey: "3",
				OriginalMinReplicasAnnotationKey:   "1",
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(3)),
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxSurge: ptr.To(intstr.FromInt(1)),
				},
			},
		},
	}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			MinReplicas:    ptr.To(int32(2)),
			MaxReplicas:    5,
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{Kind: "Deployment", Name: name, APIVersion: "apps/v1"},
		},
	}
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Status:     policyv1.PodDisruptionBudgetStatus{DisruptionsAllowed: 1},
	}
	ea := &v1.EvictionAutoScaler{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: v1.EvictionAutoScalerSpec{
			TargetName: name,
			TargetKind: "deployment",
			LastEviction: v1.Eviction{
				PodName:      "pod-a",
				EvictionTime: metav1.NewTime(time.Now().Add(-2 * time.Minute)),
			},
		},
		Status: v1.EvictionAutoScalerStatus{MinReplicas: 1, TargetGeneration: 2},
	}

	scheme := runtime.NewScheme()
	g.Expect(v1.AddToScheme(scheme)).To(Succeed())
	g.Expect(appsv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(autoscalingv2.AddToScheme(scheme)).To(Succeed())
	g.Expect(policyv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(kedav1alpha1.AddToScheme(scheme)).To(Succeed())
	fc := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&v1.EvictionAutoScaler{}).WithObjects(dep, hpa, pdb, ea).Build()
	r := &EvictionAutoScalerReconciler{Client: fc, Scheme: scheme, Filter: allowAllNamespaces{}}

	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	g.Expect(err).NotTo(HaveOccurred())

	var gotDep appsv1.Deployment
	g.Expect(r.Get(ctx, key, &gotDep)).To(Succeed())
	g.Expect(gotDep.Spec.Replicas).ToNot(BeNil())
	g.Expect(*gotDep.Spec.Replicas).To(Equal(int32(1)))
	g.Expect(gotDep.Annotations).ToNot(HaveKey(EvictionSurgeReplicasAnnotationKey))
	g.Expect(gotDep.Annotations).ToNot(HaveKey(OriginalMinReplicasAnnotationKey))

	var gotHPA autoscalingv2.HorizontalPodAutoscaler
	g.Expect(r.Get(ctx, key, &gotHPA)).To(Succeed())
	g.Expect(gotHPA.Spec.MinReplicas).ToNot(BeNil())
	g.Expect(*gotHPA.Spec.MinReplicas).To(Equal(int32(2)))
}
