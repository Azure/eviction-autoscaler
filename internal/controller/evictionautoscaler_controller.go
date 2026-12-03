package controllers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	myappsv1 "github.com/azure/eviction-autoscaler/api/v1"
	"github.com/azure/eviction-autoscaler/internal/metrics"

	//v1 "k8s.io/api/apps/v1"

	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const EvictionSurgeReplicasAnnotationKey = "evictionSurgeReplicas"
const OriginalMinReplicasAnnotationKey = "eviction-autoscaler.azure.com/original-min-replicas"

// EvictionAutoScalerReconciler reconciles a EvictionAutoScaler object
type EvictionAutoScalerReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
	Filter   filter
	// ZeroSurgeOverride lets the controller surge a workload whose maxSurge
	// resolves to 0 — an explicit maxSurge: 0 (common under safe-deployment
	// guidance) or a Recreate strategy — which otherwise cannot surge and
	// would degrade. Note: an unset RollingUpdate strategy is NOT treated as
	// zero — Kubernetes defaults it to 25% at admission time, and GetMaxSurge
	// returns that default. When non-nil, its value is applied as the drain surge for such
	// workloads: an int-or-percentage resolved against minReplicas, mirroring
	// Kubernetes' own maxSurge semantics — e.g. "25%" (rounded up) or an absolute
	// "10". The actual surge stays demand-driven (minReplicas + displaced) and is
	// capped at this amount, so larger drains proceed in waves. It is a fleet-wide,
	// install-time knob (the ZERO_SURGE_OVERRIDE controller env var); nil (the
	// default) preserves today's degrade-on-zero behavior, so Cosmic — not
	// individual workload owners — decides whether it applies.
	ZeroSurgeOverride *intstr.IntOrString
	// ZeroSurgeOverrideNamespaces optionally scopes ZeroSurgeOverride to an explicit
	// set of namespaces (the ZERO_SURGE_OVERRIDE_NAMESPACES controller env var).
	// Empty (the default) ⇒ fleet-wide: the override applies in every EAS-enabled
	// namespace, preserving today's behavior. Non-empty ⇒ the override applies ONLY
	// in the listed namespaces; workloads elsewhere keep the degrade-on-zero
	// behavior. Like ZeroSurgeOverride itself this is operator-owned and install-time,
	// so the fleet operator — not workload owners — decides where it applies.
	// Populated once at construction and read-only thereafter (safe for concurrent
	// reconciles).
	ZeroSurgeOverrideNamespaces map[string]struct{}
	// PDBFloorMutationEnabled is the master switch for the PDB-floor pinning feature.
	// It ships OFF (dormant) and is wired from the ENABLE_PDB_FLOOR_MUTATION controller
	// env var at startup (main.go). Held as a per-reconciler field (not a package var)
	// so config is declared at construction and tests set it per instance.
	PDBFloorMutationEnabled bool
}

const cooldown = 1 * time.Minute

// +kubebuilder:rbac:groups=eviction-autoscaler.azure.com,resources=evictionautoscalers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=eviction-autoscaler.azure.com,resources=evictionautoscalers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=eviction-autoscaler.azure.com,resources=evictionautoscalers/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=watch;get;list;update
// +kubebuilder:rbac:groups=core,resources=pods,verbs=watch;get;list
// Retain legacy status-write permissions for mixed-version rollouts and rollbacks.
// +kubebuilder:rbac:groups=core,resources=pods/status,verbs=patch;update
// +kubebuilder:rbac:groups=core,resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch;update

// recordPanic counts a recovered reconcile panic against the namespace and target that caused
// it, then re-panics so controller-runtime still handles it as before.
func recordPanic(controller, namespace string, target *string) {
	rec := recover()
	if rec == nil {
		return
	}
	targetName := ""
	if target != nil {
		targetName = *target
	}
	metrics.PanicCounter.WithLabelValues(namespace, targetName, controller).Inc()
	panic(rec)
}

func (r *EvictionAutoScalerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	panicTarget := req.Name
	defer recordPanic("evictionautoscaler", req.Namespace, &panicTarget)
	logger := log.FromContext(ctx)

	// Fetch the EvictionAutoScaler instance
	EvictionAutoScaler := &myappsv1.EvictionAutoScaler{}
	err := r.Get(ctx, req.NamespacedName, EvictionAutoScaler)
	if err != nil {
		//should we use a finalizer to scale back down on deletion?
		if apierrors.IsNotFound(err) {
			// Clear any Degraded series for a now-deleted object so an alert can't linger forever.
			metrics.ClearDegraded(req.Namespace, req.Name)
			return ctrl.Result{}, nil // EvictionAutoScaler not found, could be deleted, nothing to do
		}
		return ctrl.Result{}, err // Error fetching EvictionAutoScaler
	}
	EvictionAutoScaler = EvictionAutoScaler.DeepCopy() //don't mutate the cache

	// Re-assert the Degraded gauge from the DURABLE status read above, on every reconcile. This
	// self-heals the series after a controller restart even on paths that never write status
	// (namespace-disabled, StatefulSet-skipped), and re-derives (never blindly clears) so a
	// transient early-return can't wipe a still-persisted-Degraded object. Deriving from the
	// just-read persisted status is safe here (unlike mutating from unpersisted in-memory changes);
	// persistStatus re-syncs from the new condition after any status write this pass makes, and the
	// NotFound path above clears the series once the object is gone.
	syncDegradedMetric(EvictionAutoScaler)

	// Teardown-first: a terminating EAS that still owns an active surge must revert it
	// before any other early-return below (namespace-disabled, degrade, etc.), so a
	// mid-drain CR delete — or a namespace opt-out/uninstall that deletes the CR and never
	// recreates it — can never strand the target permanently surged. Held by
	// EASSurgeFinalizer, which this reconciler owns (single-writer: we write the target).
	if !EvictionAutoScaler.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.reconcileSurgeTeardown(ctx, EvictionAutoScaler)
	}

	// Flag-off clear: if the master switch is off but a pinned-floor policy is still
	// recorded, clear it unconditionally. Placed before namespace/target/surge lookups
	// (all of which can early-return) so turning the flag off always un-pins.
	if r.clearPinnedFloorIfDisabled(EvictionAutoScaler) {
		logger.Info("PDB floor mutation disabled, clearing pinned PDB floor policy")
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
	}

	// Check if eviction autoscaler should be enabled for this namespace
	isEnabled, err := r.Filter.Filter(ctx, r.Client, EvictionAutoScaler.Namespace)
	if err != nil {
		logger.Error(err, "Failed to check if eviction autoscaler is enabled", "namespace", EvictionAutoScaler.Namespace)
		return ctrl.Result{}, err
	}
	if !isEnabled {
		logger.V(1).Info("Eviction autoscaler not enabled for namespace", "namespace", EvictionAutoScaler.Namespace)
		// Namespace disabled while we hold a pin: drop it so the PDB actuator restores the
		// partner. Persist only when there was one, to avoid a status write on every pass.
		if EvictionAutoScaler.Status.PDBFloorPinned {
			clearPinIfHeld(EvictionAutoScaler)
			return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
		}
		// Don't process evictions for namespaces without the annotation
		return ctrl.Result{}, nil
	}

	// Fetch the PDB using a 1:1 name mapping
	pdb := &policyv1.PodDisruptionBudget{}
	err = r.Get(ctx, types.NamespacedName{Name: EvictionAutoScaler.Name, Namespace: EvictionAutoScaler.Namespace}, pdb)
	if err != nil {
		if apierrors.IsNotFound(err) {
			degraded(EvictionAutoScaler, "NoPdb", "PDB of same name not found")
			logger.Error(err, "no matching pdb", "namespace", EvictionAutoScaler.Namespace, "name", EvictionAutoScaler.Name)
			return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
		}
		return ctrl.Result{}, err
	}

	if EvictionAutoScaler.Spec.TargetName == "" {
		degraded(EvictionAutoScaler, "EmptyTarget", "no specified target")
		logger.Error(err, "no specified target name", "targetname", EvictionAutoScaler.Spec.TargetName)
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
	}
	panicTarget = EvictionAutoScaler.Spec.TargetName

	// StatefulSets are intentionally skipped — their ordered pod management
	// semantics conflict with the eviction surge strategy.
	if strings.EqualFold(EvictionAutoScaler.Spec.TargetKind, statefulSetKind) {
		logger.V(1).Info("skipping StatefulSet target, not supported for eviction surge",
			"targetname", EvictionAutoScaler.Spec.TargetName)
		return ctrl.Result{}, nil
	}

	// Fetch the Deployment target
	// TODO enum validation https://book.kubebuilder.io/reference/generating-crd#validation
	target, err := GetSurger(EvictionAutoScaler.Spec.TargetKind)
	if err != nil {
		logger.Error(err, "invalid target kind", "kind", EvictionAutoScaler.Spec.TargetKind)
		degraded(EvictionAutoScaler, "InvalidTarget", "Invalid Target Kind: "+EvictionAutoScaler.Spec.TargetKind)
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
	}
	err = r.Get(ctx, types.NamespacedName{Name: EvictionAutoScaler.Spec.TargetName, Namespace: EvictionAutoScaler.Namespace}, target.Obj())
	if err != nil {
		if apierrors.IsNotFound(err) {
			logger.Error(err, "pdb watcher target does not exist", "kind", EvictionAutoScaler.Spec.TargetKind, "targetname", EvictionAutoScaler.Spec.TargetName)
			// The target is gone, so the surge marker went with it: clear the surge gauges here,
			// since this path returns before reconcileSurgeActiveMetric (which needs a live
			// target) can run.
			clearSurgeGauges(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName)
			degraded(EvictionAutoScaler, "MissingTarget", "Misssing  Target "+EvictionAutoScaler.Spec.TargetName)
			return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
		}
		return ctrl.Result{}, err
	}

	// Track whether this workload's rollout maxSurge resolves to 0 (an explicit
	// maxSurge: 0 or a Recreate strategy). An unset RollingUpdate defaults to
	// 25% (the Kubernetes default) and is NOT counted as zero. Set per reconcile
	// so the series sum reflects the current count of maxSurge:0 workloads in the cluster.
	recordZeroMaxSurge(target, EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName)

	// Reconcile surge_active from the durable surge marker, BEFORE detectSurgeApplier can return
	// early (e.g. unsupported-config degrade). Keying off marker ownership makes the gauge the
	// single source of truth for "is this workload surged right now" regardless of the reconcile
	// path taken this pass. See reconcileSurgeActiveMetric for the full rationale.
	r.reconcileSurgeActiveMetric(ctx, EvictionAutoScaler, target)

	// TODO: Move PDB configuration tracking to PDB controller with aggregate labels
	// Consider tracking: maxUnavailable==0 and minAvailable==replicas as PDBGauge labels

	// Detect surge strategy based on KEDA, HPA, or plain deployment
	surgeApplier, err := detectSurgeApplier(ctx, r.Client, EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName, EvictionAutoScaler.Spec.TargetKind, target)
	if err != nil {
		if errors.Is(err, errUnsupportedAutoscalerConfig) {
			// The topology became unsupported (KEDA + standalone HPA). If we still own an
			// active surge from before the change, degradeWithOwnedSurgeRevert tears it down
			// (by marker, topology-independent) so it isn't stranded — detectSurgeApplier can't
			// give us a usable applier here. No-op when we don't own a surge.
			logger.Error(err, "unsupported autoscaler configuration, not requeueing")
			return ctrl.Result{}, r.degradeWithOwnedSurgeRevert(ctx, EvictionAutoScaler, target, "UnsupportedAutoscalerConfiguration", err.Error())
		}
		logger.Error(err, "failed to detect surge strategy")
		return ctrl.Result{}, err
	}

	// Bail-on-replica-change: if policy says a pinned floor is active and the target's
	// replica count changed externally, clear the policy and end the pass. Returning here
	// is required so the pin condition further down cannot re-pin in the same reconcile.
	// The PDB actuator restores the partner PDB async.
	if bailPinnedFloorOnExternalChange(EvictionAutoScaler, target, surgeApplier) {
		logger.Info("External replica change detected while holding a pinned PDB floor policy, bailing", "pdb", pdb.Name)
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
	}

	// Check if the resource version has changed or if it's empty (initial state)
	if EvictionAutoScaler.Status.TargetGeneration == 0 || EvictionAutoScaler.Status.TargetGeneration != target.Obj().GetGeneration() {
		EvictionAutoScaler.Status.TargetGeneration = target.Obj().GetGeneration()
		// Don't reset MinReplicas if a surge is in progress (e.g., HPA/KEDA-driven scaling
		// changes the deployment generation as part of the surge, not a user change).
		if surgeApplier.IsSurgeActive() {
			r.recoverBaselineForActiveSurge(ctx, EvictionAutoScaler, surgeApplier)
			logger.Info("Target generation changed during active surge, preserving min replicas", "kind", EvictionAutoScaler.Spec.TargetKind, "targetname", EvictionAutoScaler.Spec.TargetName, "currentGeneration", target.Obj().GetGeneration(), "previousGeneration", EvictionAutoScaler.Status.TargetGeneration, "minReplicas", EvictionAutoScaler.Status.MinReplicas)
		} else {
			logger.Info("Target resource version changed resetting min replicas", "kind", EvictionAutoScaler.Spec.TargetKind, "targetname", EvictionAutoScaler.Spec.TargetName, "currentGeneration", target.Obj().GetGeneration(), "previousGeneration", EvictionAutoScaler.Status.TargetGeneration)
			// The resource version has changed, which means someone else has modified the Target.
			// To avoid conflicts, we update our status to reflect the new state and avoid making further changes.
			// Use ResolveMinReplicas to track the effective floor (HPA minReplicas, KEDA minReplicaCount, or deployment replicas).
			minReplicas, _, resolveErr := ResolveMinReplicas(ctx, r.Client, EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName, EvictionAutoScaler.Spec.TargetKind, target.GetReplicas())
			if resolveErr != nil {
				return ctrl.Result{}, resolveErr
			}
			EvictionAutoScaler.Status.MinReplicas = minReplicas
		}
		ready(EvictionAutoScaler, "TargetSpecChange", fmt.Sprintf("resetting min replicas to %d", EvictionAutoScaler.Status.MinReplicas))
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler) //should we go rety in case there is also an eviction or just wait till the next eviction
	}

	// Log current state before checks
	logger.Info(fmt.Sprintf("Checking PDB for %s: DisruptionsAllowed=%d, MinReplicas=%d", pdb.Name, pdb.Status.DisruptionsAllowed, EvictionAutoScaler.Status.MinReplicas))

	// Have we processed all evictions okay don't do anything else
	if EvictionAutoScaler.Spec.LastEviction == EvictionAutoScaler.Status.LastEviction {
		clearPinIfHeld(EvictionAutoScaler)
		logger.Info("No unhandled eviction ", "pdbname", pdb.Name)
		ready(EvictionAutoScaler, "Reconciled", "no unhandled eviction")
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
	}

	// Last eviction already tracked above so we can just log it
	logger.V(1).Info("Detected new eviction",
		"podName", EvictionAutoScaler.Spec.LastEviction.PodName,
		"evictionTime", EvictionAutoScaler.Spec.LastEviction.EvictionTime)
	metrics.EvictionCounter.WithLabelValues(EvictionAutoScaler.Namespace).Inc()

	// calculateSurge returns the surge ceiling: minReplicas + maxSurge, or — when maxSurge
	// resolves to 0 and ZeroSurgeOverride is set — minReplicas + the override. surgeTarget
	// below is demand-driven (minReplicas + displaced), clamped to this ceiling.
	zeroSurgeOverride := r.zeroSurgeOverrideForNamespace(EvictionAutoScaler.Namespace)
	maxSurgeTarget, surgeErr := calculateSurge(ctx, target, EvictionAutoScaler.Status.MinReplicas, zeroSurgeOverride)
	if surgeErr != nil {
		switch {
		case errors.Is(surgeErr, errMaxSurgeZero):
			// maxSurge resolves to 0 and no ZeroSurgeOverride applies here (never set, or the
			// namespace is outside ZeroSurgeOverrideNamespaces). If we still own an active surge
			// (e.g. the override was turned off, or the namespace left the override scope
			// mid-cycle) degradeWithOwnedSurgeRevert tears it down before degrading so we don't
			// strand a scaled-up workload. Ownership is checked by surge marker (not current
			// topology), so it is a no-op in the common fresh-degrade case and safe against an
			// external takeover of the replica count.
			return ctrl.Result{}, r.degradeWithOwnedSurgeRevert(ctx, EvictionAutoScaler, target, "UnsupportedAutoscalerConfiguration", surgeErr.Error())
		default:
			// Parse error or unexpected — degrade.
			degraded(EvictionAutoScaler, "InvalidSurgeConfiguration", surgeErr.Error())
			return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
		}
	} else if pdb.Status.DisruptionsAllowed == 0 {
		return r.handleBlockedDrain(ctx, EvictionAutoScaler, target, pdb, surgeApplier, maxSurgeTarget)
	}

	//what if we're allowed disruptions >0 and minreplicas == replicas? Could argue that we should mark the eviction as handled
	//BUT maybe PDB is slow to update? so just letting it requeue anyways

	//Cool down time makes sure we're not still getting more evictions
	//we could substantially reduce this if we looked at pods and knew that none remaining (not already evicted) had been an eviction target but that means tracking more data in EvictionAutoScaler
	// or using pod conditons which we're not doing.....yet
	if time.Since(EvictionAutoScaler.Spec.LastEviction.EvictionTime.Time) < cooldown {
		logger.Info(fmt.Sprintf("Giving %s/%s cooldown of  %s after last eviction %s ", target.Obj().GetNamespace(), target.Obj().GetName(), cooldown, EvictionAutoScaler.Spec.LastEviction.EvictionTime))
		return ctrl.Result{RequeueAfter: cooldown}, nil
	}

	//still at a scaled out state check if we can scale back down
	if target.GetReplicas() > EvictionAutoScaler.Status.MinReplicas {

		// Track scaling opportunity
		metrics.ScalingOpportunityCounter.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName, metrics.ScaleDownAction, metrics.CooldownElapsedSignal).Inc()

		//okay we have allowed disruptions, revert target to the original state
		err = surgeApplier.RevertSurge(ctx, EvictionAutoScaler.Status.MinReplicas)
		if err != nil {
			return ctrl.Result{}, err
		}

		clearPinIfHeld(EvictionAutoScaler)

		// Track actual scaling action
		metrics.ActualScalingCounter.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName, metrics.ScaleDownAction).Inc()

		// Surge reverted: drop the surge gauges for this target.
		clearSurgeGauges(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName)

		// Log the scaling action
		logger.Info(fmt.Sprintf("Reverted surge on %s %s/%s (via %s)", EvictionAutoScaler.Spec.TargetKind, target.Obj().GetNamespace(), target.Obj().GetName(), surgeApplier.Name()))
		// Save ResourceVersion to EvictionAutoScaler status this will cause another reconcile.
		logger.Info(fmt.Sprintf("TargetGeneration moving from %d->%d", EvictionAutoScaler.Status.TargetGeneration, target.Obj().GetGeneration()))
		EvictionAutoScaler.Status.TargetGeneration = target.Obj().GetGeneration()
		EvictionAutoScaler.Status.LastEviction = EvictionAutoScaler.Spec.LastEviction //we could still keep a log here if thats useful
		logger.Info(fmt.Sprintf("Handled eviction %s", EvictionAutoScaler.Spec.LastEviction))

		ready(EvictionAutoScaler, "Reconciled", "evictions hit cooldown so scaled down")
		// Note: the surge-revert finalizer is intentionally NOT released here. It only gates
		// deletion-time teardown (reconcileSurgeTeardown), so leaving it on an idle, already-
		// reverted EAS is harmless — on delete, teardown finds no owned surge and simply
		// removes it. Keeping finalizer changes out of this hot path keeps status and metadata
		// writes independent (no clobber, fully retry-convergent).
		return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
	}

	//could get here if a scale up/down was not needed because we never hit allowed diruptios == 0.
	clearPinIfHeld(EvictionAutoScaler)
	EvictionAutoScaler.Status.LastEviction = EvictionAutoScaler.Spec.LastEviction //we could still keep a log here if thats useful
	ready(EvictionAutoScaler, "Reconciled", "last eviction did not need scaling")
	logger.Info(fmt.Sprintf("Handled eviction %s", EvictionAutoScaler.Spec.LastEviction))
	return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler) //should we go rety in case there is also an eviction or just wait till the next eviction
}

// handleBlockedDrain runs the DisruptionsAllowed==0 surge path: it counts displaced pods,
// computes the demand-driven surge target (capped at the maxSurge ceiling), pins the PDB
// floor policy when we are driving our own surge, and either waits (already surged) or
// applies the surge. Extracted from Reconcile to keep its cyclomatic complexity in check.
func (r *EvictionAutoScalerReconciler) handleBlockedDrain(ctx context.Context, EvictionAutoScaler *myappsv1.EvictionAutoScaler, target Surger, pdb *policyv1.PodDisruptionBudget, surgeApplier SurgeApplier, maxSurgeTarget int32) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Ensure the surge-revert finalizer is durably present BEFORE we surge, so a delete of
	// this CR at any point after the surge can always revert it. r.Update persists the
	// finalizer synchronously here, before ApplySurge writes the surge later in this same
	// pass — so the ordering guarantee holds without a separate reconcile. On update failure
	// we return the error (nothing surged yet) and retry.
	if controllerutil.AddFinalizer(EvictionAutoScaler, EASSurgeFinalizer) {
		if err := r.Update(ctx, EvictionAutoScaler); err != nil {
			// A forbidden write (e.g. Deployment Safeguards on an AKS-owned namespace) is
			// terminal, not transient: record it and stop rather than hot-looping. Nothing
			// has surged yet, so there is nothing to revert. Mirrors the ApplySurge path.
			if apierrors.IsForbidden(err) {
				logger.Error(err, "forbidden to add surge-revert finalizer; recording Degraded and not retrying")
				meta.RemoveStatusCondition(&EvictionAutoScaler.Status.Conditions, "Ready")
				degraded(EvictionAutoScaler, "SurgeForbidden", err.Error())
				return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
			}
			return ctrl.Result{}, err
		}
	}

	displaced, countErr := countPodsOnCordoned(ctx, r.Client, pdb)
	if countErr != nil {
		logger.Error(countErr, "failed to count displaced pods on cordoned nodes")
		return ctrl.Result{}, countErr
	}

	surgeTarget := EvictionAutoScaler.Status.MinReplicas + displaced
	if surgeTarget > maxSurgeTarget {
		logger.Info("Displaced pods exceed maxSurge capacity, capping surge", "pdb", pdb.Name, "displaced", displaced, "maxSurgeTarget", maxSurgeTarget)
		surgeTarget = maxSurgeTarget
	}

	// Pin the PDB floor whenever WE are driving the surge (baseline OR our recorded surge).
	if r.shouldPinFloorForOwnSurge(EvictionAutoScaler, target, surgeApplier, pdb) {
		EvictionAutoScaler.Status.PDBFloorPinned = true
	}

	if target.GetReplicas() >= surgeTarget {
		//we've scaled up but pdb is still blockign may just be waiting for new pods to become ready
		logger.Info("Have already scaled up to handle evictions, waiting for PDB to allow disruptions before reverting",
			"pdb", pdb.Name,
			"target", EvictionAutoScaler.Spec.TargetName)
		ready(EvictionAutoScaler, "Reconciled", "Have already scaled up to handle evictions, waiting for PDB to allow disruptions before reverting")
		return ctrl.Result{RequeueAfter: cooldown}, r.persistStatus(ctx, EvictionAutoScaler)
	}

	logger.Info("No disruptions allowed, scaling up", "pdb", pdb.Name, "lastEviction", EvictionAutoScaler.Spec.LastEviction, "strategy", surgeApplier.Name(), "displaced", displaced, "surgeTarget", surgeTarget)

	// Surface when the fleet-wide zero-maxSurge override drives a surge — we are
	// deliberately surging a workload whose author set an explicit (often 0)
	// rollout maxSurge. Logged only when a surge actually fires.
	r.logZeroSurgeOverride(ctx, target, surgeTarget)

	// Track blocked eviction if the PDB is blocking the eviction
	metrics.BlockedEvictionCounter.WithLabelValues(EvictionAutoScaler.Namespace, pdb.Name).Inc()

	// Track scaling opportunity with signal label
	signalLabel := metrics.GetScalingSignal(pdb)
	metrics.ScalingOpportunityCounter.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName, metrics.ScaleUpAction, signalLabel).Inc()

	if err := surgeApplier.ApplySurge(ctx, surgeTarget); err != nil {
		logger.Error(err, "failed to apply surge", "kind", EvictionAutoScaler.Spec.TargetKind, "targetname", EvictionAutoScaler.Spec.TargetName, "strategy", surgeApplier.Name())
		if apierrors.IsForbidden(err) {
			meta.RemoveStatusCondition(&EvictionAutoScaler.Status.Conditions, "Ready")
			degraded(EvictionAutoScaler, "SurgeForbidden", err.Error())
			return ctrl.Result{}, r.persistStatus(ctx, EvictionAutoScaler)
		}
		return ctrl.Result{}, err
	}

	// Track actual scaling action
	metrics.ActualScalingCounter.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName, metrics.ScaleUpAction).Inc()

	// Surge applied: mark active and record the cost gauges. The earlier reconcileSurgeActiveMetric
	// ran before the marker existed (so it cleared them), and this apply pass requeues via
	// RequeueAfter: cooldown — a status-only change the event filter drops — so on a 2nd+ drain
	// (finalizer already present) there may be no follow-up reconcile to fill them in. Setting them
	// here eliminates that gap. surgeApplier carries the freshly-stamped surge/baseline annotations
	// post-ApplySurge; ReadyReplicas is still the pre-surge count, so realized starts ~0 and climbs
	// on later reconciles as surged pods become Ready.
	metrics.SurgeActive.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName).Set(1)
	if desired, realized, ok := surgeReplicaCounts(surgeApplier, target); ok {
		metrics.SurgeReplicas.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName).Set(float64(desired))
		metrics.SurgeReplicasReady.WithLabelValues(EvictionAutoScaler.Namespace, EvictionAutoScaler.Spec.TargetName).Set(float64(realized))
	}

	// Log the scaling action
	logger.Info(fmt.Sprintf("Scaled up %s %s/%s to %d replicas (via %s)", EvictionAutoScaler.Spec.TargetKind, target.Obj().GetNamespace(), target.Obj().GetName(), surgeTarget, surgeApplier.Name()))
	logger.Info(fmt.Sprintf("TargetGeneration moving from %d->%d", EvictionAutoScaler.Status.TargetGeneration, target.Obj().GetGeneration()))
	// Save ResourceVersion to EvictionAutoScaler status this will cause another reconcile.
	EvictionAutoScaler.Status.TargetGeneration = target.Obj().GetGeneration()
	//Do not update EvictionAutoScaler.Status.LastEviction because we need to keep reconciling till scale down
	ready(EvictionAutoScaler, "Reconciled", "eviction with scale up")
	return ctrl.Result{RequeueAfter: cooldown}, r.persistStatus(ctx, EvictionAutoScaler)
}

// recoverBaselineForActiveSurge recovers the pre-surge baseline for an EvictionAutoScaler
// that observed an active surge but has Status.MinReplicas==0. A freshly (re)created EAS
// starts at 0; if a surge is already active on the target (an orphaned surge that outlived a
// prior EAS), preserving 0 would make a later RevertSurge scale the workload to zero. The
// applier stamped the true baseline as a durable annotation on the object it owns.
func (r *EvictionAutoScalerReconciler) recoverBaselineForActiveSurge(ctx context.Context, eas *myappsv1.EvictionAutoScaler, surgeApplier SurgeApplier) {
	if eas.Status.MinReplicas != 0 {
		return
	}
	if baseline, ok := surgeApplier.RecordedBaseline(); ok {
		log.FromContext(ctx).Info("Recovered pre-surge baseline from durable annotation for surging target",
			"kind", eas.Spec.TargetKind, "targetname", eas.Spec.TargetName, "baseline", baseline)
		eas.Status.MinReplicas = baseline
	}
}

// reconcileSurgeTeardown reverts a surge still owned by a terminating EvictionAutoScaler,
// then releases the surge finalizer for garbage collection. It runs before every other
// reconcile early-return so a mid-drain CR delete — or a namespace opt-out/uninstall that
// deletes the CR without recreating it — can never strand the target permanently surged.
// Single-writer: only this reconciler reverts the surge (the PDB actuator restores the
// partner PDB under its own PDBFloorFinalizer). Revert is conditional (ownsActiveSurge) so a
// partner that has since taken over the target's replica count is never fought.
func (r *EvictionAutoScalerReconciler) reconcileSurgeTeardown(ctx context.Context, eas *myappsv1.EvictionAutoScaler) error {
	logger := log.FromContext(ctx)
	// Proceed with best-effort revert even when the surge finalizer is absent: an active surge
	// with no finalizer (a legacy object, an externally-removed finalizer, or a historical
	// crash window between surge and finalizer) is exactly what teardown must still revert. The
	// finalizer release below is idempotent, so it no-ops when there is nothing to remove.

	// Resolve the target + applier to check ownership and revert. A missing target, an
	// unsupported target kind, or an unsupported autoscaler config means there is nothing we
	// surged to revert — fall through and release the finalizer.
	if eas.Spec.TargetName != "" && !strings.EqualFold(eas.Spec.TargetKind, statefulSetKind) {
		if target, err := GetSurger(eas.Spec.TargetKind); err == nil {
			getErr := r.Get(ctx, types.NamespacedName{Name: eas.Spec.TargetName, Namespace: eas.Namespace}, target.Obj())
			switch {
			case getErr == nil:
				// Resolve the applier that actually surged by which object still carries our
				// marker (ScaledObject -> HPA -> Deployment), independent of current topology:
				// apply-time detection keys off live topology, which may have changed since the
				// surge, so it can mis-select and strand the surged object on teardown.
				surgeApplier, resErr := resolveSurgeOwner(ctx, r.Client, eas.Namespace, eas.Spec.TargetName, eas.Spec.TargetKind, target)
				switch {
				case resErr != nil:
					return resErr // transient — keep finalizer, retry
				case surgeApplier == nil:
					// Nothing carries our surge marker — nothing to revert.
				case ownsActiveSurge(target, surgeApplier):
					if err := surgeApplier.RevertSurge(ctx, eas.Status.MinReplicas); err != nil {
						return err // keep finalizer, retry
					}
					logger.Info("Reverted surge on EvictionAutoScaler deletion, releasing surge finalizer",
						"kind", eas.Spec.TargetKind, "targetname", eas.Spec.TargetName, "namespace", eas.Namespace)
					clearSurgeGauges(eas.Namespace, eas.Spec.TargetName)
				}
			case apierrors.IsNotFound(getErr):
				// Target already gone — nothing to revert.
			default:
				return getErr // transient — keep finalizer, retry
			}
		}
	}

	// Terminal teardown: the EAS is being deleted, so drop its surge gauges entirely rather than
	// leaving a stuck value behind. The branches above only clear when we still own an active
	// surge, so a target that was already gone (e.g. the workload and EAS deleted together
	// mid-surge) would otherwise leak these series against a GC'd object. Idempotent, and guarded
	// on a non-empty target so an EAS that never surged does not touch an empty-label series.
	if eas.Spec.TargetName != "" {
		clearSurgeGauges(eas.Namespace, eas.Spec.TargetName)
	}

	if controllerutil.RemoveFinalizer(eas, EASSurgeFinalizer) {
		return r.Update(ctx, eas)
	}
	return nil
}

// externalReplicaChange reports whether the target's replica count changed outside our
// surge: a generation mismatch, or live desired replicas != the recorded surge count. Unlike
// ownsActiveSurge (a pure Surger/SurgeApplier predicate that lives in surge_strategy.go), this
// is coupled to the CR — it reads eas.Status.TargetGeneration — so it stays with the reconciler.
func externalReplicaChange(eas *myappsv1.EvictionAutoScaler, target Surger, surgeApplier SurgeApplier) bool {
	if eas.Status.TargetGeneration != 0 && eas.Status.TargetGeneration != target.Obj().GetGeneration() {
		return true
	}
	recorded, ok := surgeApplier.RecordedSurge()
	return ok && target.GetReplicas() != recorded
}

// desiredHealthyAt computes a PDB's desired-healthy count at a replica count, mirroring
// the built-in disruption controller (minAvailable, or replicas-maxUnavailable, %
// rounded up, clamped ≥0). Lets the floor be derived synchronously instead of from the
// async Status.DesiredHealthy. No budget → 0.
func desiredHealthyAt(spec policyv1.PodDisruptionBudgetSpec, replicas int32) (int32, error) {
	switch {
	case spec.MaxUnavailable != nil:
		maxUnavailable, err := intstr.GetScaledValueFromIntOrPercent(spec.MaxUnavailable, int(replicas), true)
		if err != nil {
			return 0, fmt.Errorf("resolving maxUnavailable: %w", err)
		}
		desired := int(replicas) - maxUnavailable
		if desired < 0 {
			desired = 0
		}
		return int32(desired), nil
	case spec.MinAvailable != nil:
		minAvailable, err := intstr.GetScaledValueFromIntOrPercent(spec.MinAvailable, int(replicas), true)
		if err != nil {
			return 0, fmt.Errorf("resolving minAvailable: %w", err)
		}
		return int32(minAvailable), nil
	default:
		return 0, nil
	}
}

func ready(eas *myappsv1.EvictionAutoScaler, reason string, message string) {
	meta.SetStatusCondition(&eas.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
	meta.RemoveStatusCondition(&eas.Status.Conditions, "Degraded")
	// The Degraded series is reconciled from the persisted condition by persistStatus after the
	// status write succeeds — not cleared here — so a failed Status().Update can't drop the gauge
	// while the stored object is still Degraded.
}

// degraded marks the EAS Degraded and drops any held pinned-floor policy: a degraded path means
// we can no longer manage the surge, so the PDB actuator must be allowed to restore the partner.
func degraded(eas *myappsv1.EvictionAutoScaler, reason string, message string) {
	clearPinIfHeld(eas)
	meta.SetStatusCondition(&eas.Status.Conditions, metav1.Condition{
		Type:               "Degraded",
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: metav1.Now(),
	})
	// Metric is not set here: the Degraded gauge is reconciled from the *persisted* condition by
	// persistStatus after a successful Status().Update, so a failed write can't leave the gauge
	// asserting a reason the durable object doesn't carry (and a reason change can't leak a stale label).
}

// persistStatus writes the EAS status and, only on success, reconciles the Degraded gauge from the
// now-persisted condition. Metric mutation must follow the durable write: clearing/setting the gauge
// before Status().Update means a failed update leaves the gauge diverged from the stored condition.
func (r *EvictionAutoScalerReconciler) persistStatus(ctx context.Context, eas *myappsv1.EvictionAutoScaler) error {
	if err := r.Status().Update(ctx, eas); err != nil {
		return err
	}
	syncDegradedMetric(eas)
	return nil
}

// syncDegradedMetric makes the Degraded gauge mirror the persisted condition exactly: it deletes all
// reason-labelled series for this EAS, then re-sets only the current reason when the object is still
// Degraded. Deriving from the condition (not ad-hoc set/clear per path) means a reason transition
// drops the previous reason's series and a recovered object clears cleanly.
func syncDegradedMetric(eas *myappsv1.EvictionAutoScaler) {
	metrics.ClearDegraded(eas.Namespace, eas.Name)
	if c := meta.FindStatusCondition(eas.Status.Conditions, "Degraded"); c != nil && c.Status == metav1.ConditionTrue {
		metrics.Degraded.WithLabelValues(eas.Namespace, eas.Name, c.Reason).Set(1)
	}
}

// reconcileSurgeActiveMetric makes eviction_autoscaler_surge_active track the durable surge
// marker exactly, so the gauge is the single source of truth for "is this workload surged right
// now" regardless of which reconcile path runs. It keys off which object actually OWNS the marker
// (resolveSurgeOwner, topology-independent) rather than the topology-selected detectSurgeApplier:
// if an HPA/ScaledObject is added or removed mid-surge, detectSurgeApplier would select a
// different object whose IsSurgeActive() reads no marker and falsely report the surge inactive.
// It self-heals to 1 across a controller restart AND clears the gauge on any path that ended the
// surge without an explicit revert (marker externally removed). On a resolve error we leave the
// gauge untouched rather than risk a wrong delete.
func (r *EvictionAutoScalerReconciler) reconcileSurgeActiveMetric(ctx context.Context, eas *myappsv1.EvictionAutoScaler, target Surger) {
	surgeOwner, err := resolveSurgeOwner(ctx, r.Client, eas.Namespace, eas.Spec.TargetName, eas.Spec.TargetKind, target)
	if err != nil {
		return
	}
	if surgeOwner != nil {
		metrics.SurgeActive.WithLabelValues(eas.Namespace, eas.Spec.TargetName).Set(1)
		// Also record how many extra replicas this surge added (desired vs actually-realized),
		// keyed off the same marker so it is EAS-only. ok is false only when the durable
		// baseline/surge annotations are missing, in which case we leave the gauges untouched.
		if desired, realized, ok := surgeReplicaCounts(surgeOwner, target); ok {
			metrics.SurgeReplicas.WithLabelValues(eas.Namespace, eas.Spec.TargetName).Set(float64(desired))
			metrics.SurgeReplicasReady.WithLabelValues(eas.Namespace, eas.Spec.TargetName).Set(float64(realized))
		} else {
			// Durable surge/baseline annotations couldn't be parsed: drop any prior replica
			// series so we don't retain a stale count from an earlier valid observation, while
			// keeping surge_active == 1 (the surge marker is still present).
			metrics.SurgeReplicas.DeleteLabelValues(eas.Namespace, eas.Spec.TargetName)
			metrics.SurgeReplicasReady.DeleteLabelValues(eas.Namespace, eas.Spec.TargetName)
		}
		return
	}
	clearSurgeGauges(eas.Namespace, eas.Spec.TargetName)
}

// surgeReplicaCounts derives, for an active EAS-owned surge, the extra replicas the surge added.
// desired = recorded surged count − recorded baseline (what EAS wrote into spec.replicas for a
// direct Deployment surge, or the floor delta it raised for an HPA/KEDA surge). realized =
// currently-Ready replicas above the baseline, clamped to [0, desired] so a mid-drain dip below
// baseline reads 0 and it never exceeds what EAS requested. ok is false when the durable surge/
// baseline annotations are absent (nothing trustworthy to report). Both derive from the
// marker-owning object, so this is the EAS-driven surge.
//
// Accuracy note: the baseline reference differs by strategy. For a direct Deployment surge the
// baseline is the true pre-surge spec.replicas, so realized is exactly the pods EAS added. For an
// HPA/KEDA surge the baseline is the autoscaler's min floor (not the pre-surge running count), so
// realized is "Ready above that floor" — an UPPER BOUND that can include load-driven replicas the
// autoscaler was already running above its floor when the surge began. Treat HPA/KEDA realized as
// an upper bound on EAS-attributable capacity, not an exact figure.
func surgeReplicaCounts(surgeOwner SurgeApplier, target Surger) (desired, realized int32, ok bool) {
	surge, okS := surgeOwner.RecordedSurge()
	baseline, okB := surgeOwner.RecordedBaseline()
	if !okS || !okB {
		return 0, 0, false
	}
	desired = surge - baseline
	if desired < 0 {
		desired = 0
	}
	realized = target.ReadyReplicas() - baseline
	if realized < 0 {
		realized = 0
	}
	if realized > desired {
		realized = desired
	}
	return desired, realized, true
}

// clearSurgeGauges drops every per-target surge gauge for a workload whose surge has ended or gone
// away, so none leaks a stale value. Keep in sync with reconcileSurgeActiveMetric's set side.
func clearSurgeGauges(namespace, targetName string) {
	metrics.SurgeActive.DeleteLabelValues(namespace, targetName)
	metrics.SurgeReplicas.DeleteLabelValues(namespace, targetName)
	metrics.SurgeReplicasReady.DeleteLabelValues(namespace, targetName)
}

func (r *EvictionAutoScalerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&myappsv1.EvictionAutoScaler{}).
		WithEventFilter(predicate.Funcs{
			// ignore status updates as we make those.
			UpdateFunc: func(ue event.UpdateEvent) bool {
				// React to spec (generation) changes as before.
				if ue.ObjectOld.GetGeneration() != ue.ObjectNew.GetGeneration() {
					return true
				}
				// Also react to a delete transition (DeletionTimestamp set) and finalizer
				// changes — neither bumps generation, but the surge-teardown finalizer
				// handler must run on them, otherwise a mid-drain CR delete would be filtered
				// out and never revert the surge.
				if ue.ObjectOld.GetDeletionTimestamp().IsZero() != ue.ObjectNew.GetDeletionTimestamp().IsZero() {
					return true
				}
				return !slices.Equal(ue.ObjectOld.GetFinalizers(), ue.ObjectNew.GetFinalizers())
			},
		}).
		Complete(r)
}

var (
	errMaxSurgeZero      = errors.New("maxSurge is 0; eviction autoscaler cannot surge")
	errInvalidPercentage = errors.New("invalid surge percentage")
	errNegativeSurge     = errors.New("surge value is negative")
)

// calculateSurge returns the maximum replica count after surge (minReplicas + surge).
// The surge amount is normally taken from the target's maxSurge (via GetMaxSurge,
// which returns the Kubernetes default 25% for an unset RollingUpdate strategy).
// When maxSurge resolves to 0 (an explicit maxSurge: 0 or a Recreate strategy) and
// a fleet-wide zeroSurgeOverride is configured, that override — an int-or-percentage
// resolved against minReplicas — is applied instead of refusing to surge.
// Note: workloads with an unset strategy (or unset maxSurge within RollingUpdate)
// get the Kubernetes default 25% and are NOT eligible for the override.
// The underlying error unwraps to a sentinel:
//   - errMaxSurgeZero: the surge amount resolves to 0 and no override applies
//   - errInvalidPercentage: percentage string could not be parsed or lacks a "%" suffix
//   - errNegativeSurge: the surge amount is negative
func calculateSurge(_ context.Context, target Surger, minReplicas int32, zeroSurgeOverride *intstr.IntOrString) (int32, error) {
	result, err := surgeFromValue(target.GetMaxSurge(), minReplicas)
	// When the workload cannot surge on its own (maxSurge resolves to 0) and a
	// fleet-wide override is configured, substitute the override surge (an
	// int-or-percentage of minReplicas). The actual surge stays demand-driven
	// (minReplicas + displaced) and is capped at this amount, so larger drains
	// proceed in waves.
	if errors.Is(err, errMaxSurgeZero) && zeroSurgeOverride != nil {
		return surgeFromValue(*zeroSurgeOverride, minReplicas)
	}
	return result, err
}

// ParseZeroSurgeOverride parses the fleet-wide zero-maxSurge override value (the
// ZERO_SURGE_OVERRIDE controller env var). The value is an int-or-percentage
// resolved against minReplicas at drain time, mirroring Kubernetes maxSurge — e.g.
// "25%" or an absolute "10". An empty string, or a value that resolves to zero
// ("0"/"0%"), returns (nil, nil) so the feature stays off; a negative or malformed
// value returns an error so startup fails fast rather than misbehaving mid-drain.
func ParseZeroSurgeOverride(raw string) (*intstr.IntOrString, error) {
	if raw == "" {
		return nil, nil //nolint:nilnil // a nil pointer signals the override is disabled; not an error
	}
	v := intstr.Parse(raw)
	// Validate against a representative base so a bad percentage/negative surfaces
	// now rather than on the first drain; the base value itself is irrelevant.
	switch _, err := surgeFromValue(v, 100); {
	case errors.Is(err, errMaxSurgeZero):
		return nil, nil //nolint:nilnil // a value that resolves to zero disables the override; not an error
	case err != nil:
		return nil, err
	}
	return &v, nil
}

// zeroSurgeOverrideForNamespace returns the zero-maxSurge override that applies to
// ns, honoring the optional namespace scope:
//   - nil when the feature is off (ZeroSurgeOverride == nil);
//   - the configured override when no scope is set (fleet-wide, back-compat) or
//     when ns is in ZeroSurgeOverrideNamespaces;
//   - nil when a scope is set and ns is outside it (degrade-on-zero preserved).
//
// The map is populated once at construction and only read here, so no locking is
// needed for concurrent reconciles.
func (r *EvictionAutoScalerReconciler) zeroSurgeOverrideForNamespace(ns string) *intstr.IntOrString {
	if r.ZeroSurgeOverride == nil {
		return nil
	}
	if len(r.ZeroSurgeOverrideNamespaces) == 0 {
		return r.ZeroSurgeOverride // fleet-wide (back-compat)
	}
	if _, ok := r.ZeroSurgeOverrideNamespaces[ns]; ok {
		return r.ZeroSurgeOverride
	}
	return nil
}

// revertOwnedSurgeIfHeld reverts a surge this EvictionAutoScaler still owns, used by the
// degrade-and-return paths (the override no longer applies, or the autoscaler config became
// unsupported) so a workload we surged is not stranded scaled-up once we stop managing it.
//
// It mirrors reconcileSurgeTeardown's ownership discipline rather than reusing the
// topology-derived applier from detectSurgeApplier: the owner is resolved by which object still
// carries our surge marker (resolveSurgeOwner), so a topology change since the surge cannot
// mis-select the object to revert, and ownsActiveSurge additionally refuses to revert a
// plain-Deployment surge whose live replicas no longer match what we recorded (a partner took
// over — reverting would fight them).
//
// RevertSurge can deliberately no-op (returning nil) when the baseline is lost/non-positive,
// leaving the workload safely over-provisioned rather than scaling it to a bad floor. A nil
// error therefore does NOT prove the surge was removed, so we check the owner's marker (kept
// reliable because each applier updates its in-memory owner on a real revert) and only report a
// revert (true) — the signal on which the caller drops the surge gauges — once the marker is
// actually gone. A refused revert returns (false, nil): the surge is intentionally still active,
// so its gauges stay. Returns (false, nil) when nothing is owned (the common fresh-degrade
// case), preserving today's behavior byte-for-byte.
func (r *EvictionAutoScalerReconciler) revertOwnedSurgeIfHeld(ctx context.Context, eas *myappsv1.EvictionAutoScaler, target Surger) (bool, error) {
	owner, err := resolveSurgeOwner(ctx, r.Client, eas.Namespace, eas.Spec.TargetName, eas.Spec.TargetKind, target)
	if err != nil {
		return false, err
	}
	if owner == nil || !ownsActiveSurge(target, owner) {
		return false, nil
	}
	if err := owner.RevertSurge(ctx, eas.Status.MinReplicas); err != nil {
		return false, err
	}
	// RevertSurge can deliberately no-op (returning nil) when the baseline is lost/non-positive,
	// leaving the workload safely over-provisioned rather than scaling it to a bad floor. On a
	// real revert each applier removes the marker AND updates its in-memory owner (Deployment
	// mutates target in place; HPA/KEDA reassign after Update), so a still-active marker here
	// means the revert was refused. In that case the surge is intentionally still live — report
	// no revert (the caller must not log/clear on it) and leave the surge gauges in place. We
	// don't error-retry: a lost baseline doesn't self-correct, so retrying would wedge.
	if owner.IsSurgeActive() {
		return false, nil
	}
	clearSurgeGauges(eas.Namespace, eas.Spec.TargetName)
	return true, nil
}

// degradeWithOwnedSurgeRevert reverts any surge this EvictionAutoScaler still owns (so it isn't
// stranded scaled-up once we stop managing it), marks the EAS Degraded with the given
// reason/message, and persists. Shared by the surge-impossible degrade paths (an unsupported
// autoscaler config, or the zero-maxSurge override no longer applying). Extracted so Reconcile's
// two degrade branches stay single-statement (keeps its cyclomatic complexity in check).
func (r *EvictionAutoScalerReconciler) degradeWithOwnedSurgeRevert(ctx context.Context, eas *myappsv1.EvictionAutoScaler, target Surger, reason, message string) error {
	reverted, err := r.revertOwnedSurgeIfHeld(ctx, eas, target)
	if err != nil {
		return err
	}
	if reverted {
		// degraded() below clears any pin; only the informational log is needed here.
		log.FromContext(ctx).Info("Reverted owned surge before degrading",
			"namespace", eas.Namespace, "target", eas.Spec.TargetName, "reason", reason)
	}
	degraded(eas, reason, message)
	return r.persistStatus(ctx, eas)
}

// recordZeroMaxSurge sets the zero-maxSurge workload gauge for the target: 1 when its
// rollout maxSurge resolves to 0 (an explicit maxSurge: 0 or a Recreate strategy),
// else 0 — so the series sum is the cluster-wide count. Workloads with an unset
// RollingUpdate strategy are NOT counted as zero (Kubernetes defaults to 25%).
func recordZeroMaxSurge(target Surger, namespace, name string) {
	value := 0.0
	if isZeroSurge(target.GetMaxSurge()) {
		value = 1
	}
	metrics.ZeroMaxSurgeWorkloadGauge.WithLabelValues(namespace, name).Set(value)
}

// logZeroSurgeOverride emits a structured log when the fleet-wide zero-maxSurge override
// drives a surge — i.e. the target's rollout maxSurge resolves to 0 and an override is set.
func (r *EvictionAutoScalerReconciler) logZeroSurgeOverride(ctx context.Context, target Surger, surgeTarget int32) {
	maxSurge := target.GetMaxSurge()
	if r.zeroSurgeOverrideForNamespace(target.Obj().GetNamespace()) != nil && isZeroSurge(maxSurge) {
		log.FromContext(ctx).Info(fmt.Sprintf("zero-maxSurge override surging %s/%s during drain (rollout maxSurge %q)",
			target.Obj().GetNamespace(), target.Obj().GetName(), maxSurge.String()), "surgeTarget", surgeTarget)
	}
}

// isZeroSurge reports whether a maxSurge value resolves to no surge — an int 0 or
// a 0% (e.g. an explicit maxSurge: 0 or a Recreate strategy). An unset RollingUpdate
// strategy returns 25% (the Kubernetes default) and is NOT considered zero surge.
func isZeroSurge(maxSurge intstr.IntOrString) bool {
	_, err := surgeFromValue(maxSurge, 1)
	return errors.Is(err, errMaxSurgeZero)
}

// surgeFromValue resolves an int-or-percentage surge value against minReplicas.
// An int is added directly; a percentage (a string ending in "%") is applied to
// minReplicas and rounded up. A zero value yields errMaxSurgeZero; a negative value
// yields errNegativeSurge; a string that is not a valid "<n>%" percentage yields
// errInvalidPercentage.
func surgeFromValue(surge intstr.IntOrString, minReplicas int32) (int32, error) {
	if surge.Type == intstr.Int {
		switch {
		case surge.IntVal < 0:
			return minReplicas, fmt.Errorf("%w: %d", errNegativeSurge, surge.IntVal)
		case surge.IntVal == 0:
			return minReplicas, errMaxSurgeZero
		}
		return minReplicas + surge.IntVal, nil
	}

	if surge.Type == intstr.String {
		// A string surge value must be a percentage, e.g. "10%". Kubernetes stores a
		// numeric maxSurge as an intstr Int (handled above), so a String type is always
		// a percentage — reject a bare number like "10" as malformed.
		if !strings.HasSuffix(surge.StrVal, "%") {
			return minReplicas, fmt.Errorf("%w: %q is not a percentage (missing %% suffix)", errInvalidPercentage, surge.StrVal)
		}
		percentage, err := strconv.Atoi(strings.TrimSuffix(surge.StrVal, "%"))
		if err != nil {
			return minReplicas, fmt.Errorf("%w: %q: %w", errInvalidPercentage, surge.StrVal, err)
		}
		switch {
		case percentage < 0:
			return minReplicas, fmt.Errorf("%w: %q", errNegativeSurge, surge.StrVal)
		case percentage == 0:
			return minReplicas, errMaxSurgeZero
		}
		return minReplicas + int32(math.Ceil((float64(minReplicas)*float64(percentage))/100.0)), nil
	}

	// Unreachable for well-formed intstr values, but handle gracefully
	return minReplicas, errMaxSurgeZero
}
