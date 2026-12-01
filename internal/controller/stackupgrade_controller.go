package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kubeviltrumitev1alpha1 "github.com/jeikeibnaa/kube-viltrumite/api/v1alpha1"
	"github.com/jeikeibnaa/kube-viltrumite/internal/executor"
	"github.com/jeikeibnaa/kube-viltrumite/internal/planner"
)

// stepInterval is when the reconciler looks at a plan again after moving it
// on. The watch event of its own status write usually comes first; the
// requeue is the fallback.
const stepInterval = 5 * time.Second

// Upgrader executes a single Helm release upgrade operation.
type Upgrader interface {
	Upgrade(ctx context.Context, step planner.UpgradeStep) (*executor.UpgradeResult, error)
}

// ClusterInspector reports what pre-flight checks a plan against.
type ClusterInspector interface {
	// KubernetesVersion is the cluster's version, as the API server reports it.
	KubernetesVersion(ctx context.Context) (string, error)
	// InstalledVersions maps each installed knowledge-base tool to its app
	// version.
	InstalledVersions(ctx context.Context) (map[string]string, error)
}

// preflightRetry is how long a plan whose pre-flight is blocked, or could not
// run, waits before the checks run again: the cluster may have changed.
const preflightRetry = 5 * time.Minute

// StackUpgradeReconciler reconciles a StackUpgrade object.
type StackUpgradeReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Matrix   *planner.Matrix
	Executor Upgrader
	// Cluster feeds pre-flight. Nil skips the pre-flight checks.
	Cluster ClusterInspector
}

//+kubebuilder:rbac:groups=kubeviltrumite.io,resources=stackupgrades,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=kubeviltrumite.io,resources=stackupgrades/status,verbs=get;update;patch

func (r *StackUpgradeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var upgrade kubeviltrumitev1alpha1.StackUpgrade
	if err := r.Get(ctx, req.NamespacedName, &upgrade); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	switch upgrade.Status.Phase {
	case "", kubeviltrumitev1alpha1.UpgradePhasePending:
		return r.reconcilePending(ctx, &upgrade)
	case kubeviltrumitev1alpha1.UpgradePhaseApproved:
		return r.reconcileApproved(ctx, &upgrade)
	case kubeviltrumitev1alpha1.UpgradePhaseUpgrading:
		return r.reconcileUpgrading(ctx, &upgrade)
	default:
		// Succeeded, Failed and RolledBack are final: the plan is never carried out again.
		return ctrl.Result{}, nil
	}
}

// reconcilePending checks a new or waiting plan and moves it to Approved once
// spec.approved is set. A plan that waits needs no requeue: approving it, or
// correcting it, is a spec change, which the watch delivers.
func (r *StackUpgradeReconciler) reconcilePending(ctx context.Context, upgrade *kubeviltrumitev1alpha1.StackUpgrade) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhasePending

	if r.Matrix != nil {
		for _, tool := range upgrade.Spec.Tools {
			if _, err := r.Matrix.Resolve(tool.Name, tool.CurrentVersion, tool.TargetVersion); err != nil {
				logger.Info("unknown tool in knowledge base", "tool", tool.Name)
				apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
					Type:               "Ready",
					Status:             metav1.ConditionFalse,
					Reason:             "UnknownTool",
					Message:            fmt.Sprintf("tool %q not found in knowledge base: %v", tool.Name, err),
					LastTransitionTime: metav1.Now(),
				})
				if err := r.Status().Update(ctx, upgrade); err != nil {
					return ctrl.Result{}, err
				}
				return ctrl.Result{}, nil
			}
		}
	}

	if done, result, err := r.preflight(ctx, upgrade); done {
		return result, err
	}

	if !upgrade.Spec.Approved {
		apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "WaitingForApproval",
			Message:            "set spec.approved to carry out the plan",
			LastTransitionTime: metav1.Now(),
		})
		if err := r.Status().Update(ctx, upgrade); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseApproved
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             "Approved",
		Message:            "approved; the upgrade starts next",
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Update(ctx, upgrade); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: stepInterval}, nil
}

// preflight checks the plan against the knowledge base and the cluster, and
// records the outcome in the PreflightPassed condition. done is true when the
// plan must not go on this round: a finding blocks it, or the cluster could
// not be inspected (the check fails closed). Warnings let it go on.
func (r *StackUpgradeReconciler) preflight(ctx context.Context, upgrade *kubeviltrumitev1alpha1.StackUpgrade) (done bool, result ctrl.Result, err error) {
	if r.Cluster == nil || r.Matrix == nil {
		return false, ctrl.Result{}, nil
	}
	logger := log.FromContext(ctx)

	stop := func(reason, message string) (bool, ctrl.Result, error) {
		apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
			Type: "PreflightPassed", Status: metav1.ConditionFalse, Reason: reason, Message: message,
		})
		apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: message,
		})
		if err := r.Status().Update(ctx, upgrade); err != nil {
			return true, ctrl.Result{}, err
		}
		return true, ctrl.Result{RequeueAfter: preflightRetry}, nil
	}

	// The version only feeds the min_kubernetes floor, which warns, so an
	// unreadable version warns too. The installed stack feeds incompatible_with,
	// which blocks, so that one fails closed.
	var warns []string
	version, err := r.Cluster.KubernetesVersion(ctx)
	if err != nil {
		logger.Error(err, "pre-flight: cluster version")
		warns = append(warns, fmt.Sprintf("cannot read the cluster's Kubernetes version, so min_kubernetes was not checked: %v", err))
		version = ""
	}
	installed, err := r.Cluster.InstalledVersions(ctx)
	if err != nil {
		logger.Error(err, "pre-flight: installed stack")
		return stop("PreflightUnavailable", fmt.Sprintf("cannot read the installed stack: %v", err))
	}

	tools := make([]planner.PlannedTool, 0, len(upgrade.Spec.Tools))
	for _, t := range upgrade.Spec.Tools {
		tools = append(tools, planner.PlannedTool{Name: t.Name, TargetVersion: t.TargetVersion})
	}
	findings := r.Matrix.Preflight(tools, version, installed)

	var blocks []string
	for _, f := range findings {
		if f.Severity == planner.SeverityBlock {
			blocks = append(blocks, f.Message)
		} else {
			warns = append(warns, f.Message)
		}
	}
	if len(blocks) > 0 {
		return stop("PreflightBlocked", strings.Join(append(blocks, warns...), "; "))
	}

	cond := metav1.Condition{Type: "PreflightPassed", Status: metav1.ConditionTrue, Reason: "Passed", Message: "no incompatibility found"}
	if len(warns) > 0 {
		cond.Reason, cond.Message = "PassedWithWarnings", strings.Join(warns, "; ")
	}
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, cond)
	return false, ctrl.Result{}, nil
}

// Execution routes. Only a plain Helm release is upgraded by this operator;
// every other source ends the plan in Failed before any step runs.
const (
	reasonNotHelmManaged = "NotHelmManaged"
	reasonGitOpsManaged  = "GitOpsManaged"
)

// route says whether the operator may carry out a step; reason is empty for a
// plain Helm release. A raw install has no Helm release to upgrade. A release
// that Flux or Argo CD owns would be put back by that controller, so a
// `helm upgrade` would only be reverted (until the PR mode of S42-44).
func route(step kubeviltrumitev1alpha1.ToolUpgradeSpec) (reason, message string) {
	switch step.Source {
	case "helm":
		return "", ""
	case "fluxcd", "argocd":
		return reasonGitOpsManaged, fmt.Sprintf("%s is managed by %s: a helm upgrade would be reverted by it; change its source of truth instead. Kube-Viltrumite only executes upgrades of plain Helm releases.", step.Name, step.Source)
	default:
		return reasonNotHelmManaged, fmt.Sprintf("%s is not Helm-managed (source %q): manual upgrade required. Kube-Viltrumite only executes upgrades of plain Helm releases.", step.Name, step.Source)
	}
}

// stopProgress marks the plan as no longer progressing, for a final phase.
func stopProgress(upgrade *kubeviltrumitev1alpha1.StackUpgrade, reason string) {
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
		Type: "Progressing", Status: metav1.ConditionFalse, Reason: reason, Message: "the plan has stopped",
	})
}

// failPlan ends the plan in Failed, a final phase, with a Ready=False reason.
func (r *StackUpgradeReconciler) failPlan(ctx context.Context, upgrade *kubeviltrumitev1alpha1.StackUpgrade, reason, message string) (ctrl.Result, error) {
	now := metav1.Now()
	upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseFailed
	upgrade.Status.FailureReason = message
	upgrade.Status.CompletedAt = &now
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: message,
	})
	stopProgress(upgrade, reason)
	if err := r.Status().Update(ctx, upgrade); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *StackUpgradeReconciler) reconcileApproved(ctx context.Context, upgrade *kubeviltrumitev1alpha1.StackUpgrade) (ctrl.Result, error) {
	// Check every step first, so a plan never upgrades some tools and then
	// stops at one it cannot upgrade.
	for _, tool := range upgrade.Spec.Tools {
		if reason, message := route(tool); reason != "" {
			return r.failPlan(ctx, upgrade, reason, message)
		}
	}
	now := metav1.Now()
	upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseUpgrading
	upgrade.Status.StartedAt = &now
	upgrade.Status.TotalSteps = len(upgrade.Spec.Tools)
	upgrade.Status.CurrentStep = 0
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionFalse,
		Reason:             "Upgrading",
		Message:            "upgrade in progress",
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Update(ctx, upgrade); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: stepInterval}, nil
}

func (r *StackUpgradeReconciler) reconcileUpgrading(ctx context.Context, upgrade *kubeviltrumitev1alpha1.StackUpgrade) (ctrl.Result, error) {
	currentStep := upgrade.Status.CurrentStep
	if currentStep >= len(upgrade.Spec.Tools) {
		now := metav1.Now()
		upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseSucceeded
		upgrade.Status.CompletedAt = &now
		apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionTrue,
			Reason:             "UpgradeComplete",
			Message:            "all tools upgraded successfully",
			LastTransitionTime: metav1.Now(),
		})
		if err := r.Status().Update(ctx, upgrade); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	step := upgrade.Spec.Tools[currentStep]
	if reason, message := route(step); reason != "" {
		return r.failPlan(ctx, upgrade, reason, message)
	}

	// Record the step before running it. The write fails with a conflict when
	// this reconcile read a stale copy of the plan, such as one cached before
	// the write that finished the previous step: running from it would repeat
	// that step.
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
		Type:               "Progressing",
		Status:             metav1.ConditionTrue,
		Reason:             "StepStarted",
		Message:            fmt.Sprintf("Upgrading %s to %s (step %d of %d)", step.Name, step.TargetVersion, currentStep+1, len(upgrade.Spec.Tools)),
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Update(ctx, upgrade); err != nil {
		if apierrors.IsConflict(err) {
			log.FromContext(ctx).V(1).Info("stale copy of the plan, retrying", "step", currentStep)
			return ctrl.Result{RequeueAfter: stepInterval}, nil
		}
		return ctrl.Result{}, err
	}

	result, err := r.Executor.Upgrade(ctx, helmStep(step))
	if err != nil {
		upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseFailed
		upgrade.Status.FailureReason = err.Error()
		apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			Reason:             "UpgradeError",
			Message:            err.Error(),
			LastTransitionTime: metav1.Now(),
		})
		stopProgress(upgrade, "UpgradeError")
		if statusErr := r.Status().Update(ctx, upgrade); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, nil
	}

	if !result.Success {
		if result.RolledBack {
			upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseRolledBack
		} else {
			upgrade.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseFailed
		}
		upgrade.Status.FailureReason = result.FailureReason
		reason := "UpgradeFailed"
		if result.RolledBack {
			reason = "RolledBack"
		}
		apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: result.FailureReason,
		})
		stopProgress(upgrade, reason)
		if statusErr := r.Status().Update(ctx, upgrade); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, nil
	}

	upgrade.Status.CurrentStep++
	apimeta.SetStatusCondition(&upgrade.Status.Conditions, metav1.Condition{
		Type:               "Progressing",
		Status:             metav1.ConditionTrue,
		Reason:             "StepComplete",
		Message:            fmt.Sprintf("Upgraded %s to %s", step.Name, step.TargetVersion),
		LastTransitionTime: metav1.Now(),
	})
	if err := r.Status().Update(ctx, upgrade); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: stepInterval}, nil
}

// helmStep is the executor's view of a plan step: the release to upgrade and
// the chart version to install. An oci:// repository holds the chart under
// its name; any other repository is an index the chart is looked up in.
func helmStep(step kubeviltrumitev1alpha1.ToolUpgradeSpec) planner.UpgradeStep {
	s := planner.UpgradeStep{
		ToolName:    step.Name,
		ReleaseName: step.ReleaseName,
		Namespace:   step.Namespace,
		FromVersion: step.CurrentVersion,
	}
	if c := step.Chart; c != nil {
		s.ChartRef, s.RepoURL, s.ToVersion = c.Name, c.Repository, c.Version
		if strings.HasPrefix(c.Repository, "oci://") {
			s.ChartRef, s.RepoURL = strings.TrimSuffix(c.Repository, "/")+"/"+c.Name, ""
		}
	}
	return s
}

// SetupWithManager sets up the controller with the Manager.
func (r *StackUpgradeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&kubeviltrumitev1alpha1.StackUpgrade{}).
		Complete(r)
}
