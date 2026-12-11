package controller

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/go-logr/zapr"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/release"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	kubeviltrumitev1alpha1 "github.com/jeikeibnaa/kube-viltrumite/api/v1alpha1"
	"github.com/jeikeibnaa/kube-viltrumite/internal/ai"
	"github.com/jeikeibnaa/kube-viltrumite/internal/planner"
	"github.com/jeikeibnaa/kube-viltrumite/internal/scanner"
	"github.com/jeikeibnaa/kube-viltrumite/knowledge"
)

// embeddedKB loads the knowledge base the operator ships and its detection
// rules, converted the way cmd/operator/main.go converts them.
func embeddedKB(t *testing.T) (*planner.Matrix, []scanner.ToolDetection) {
	t.Helper()
	m, err := planner.Load(knowledge.Tools())
	if err != nil {
		t.Fatalf("Load(embedded): %v", err)
	}
	var detections []scanner.ToolDetection
	for tool, spec := range m.Detections() {
		td := scanner.ToolDetection{ToolName: tool, Labels: spec.Labels}
		for _, d := range spec.Deployments {
			td.Deployments = append(td.Deployments, scanner.DeploymentMatch{
				Name: d.Name, NamespaceHint: d.NamespaceHint, Container: d.Container, Image: d.Image, VersionFrom: d.VersionFrom,
			})
		}
		detections = append(detections, td)
	}
	return m, detections
}

func TestResolveInstalled(t *testing.T) {
	m, detections := embeddedKB(t)

	tests := []struct {
		name        string
		found       []scanner.InstalledTool
		wantTool    string
		wantSource  string
		wantVersion string
		wantUnknown []string
	}{
		{
			name:        "Helm chart alias with its app version",
			found:       []scanner.InstalledTool{{Name: "kube-prometheus-stack", ChartName: "kube-prometheus-stack", ChartVersion: "48.0.0", CurrentVersion: "v0.66.0", Source: "helm"}},
			wantTool:    "prometheus-stack",
			wantSource:  "helm",
			wantVersion: "v0.66.0",
		},
		{
			name: "Argo CD: the app version comes from a known image",
			found: []scanner.InstalledTool{{
				Name: "argo-cd", ChartName: "argo-cd", ChartVersion: "5.43.0", Source: "argocd",
				Images: []string{"redis:7.0.11-alpine", "quay.io/argoproj/argocd:v2.8.4"},
			}},
			wantTool:    "argo-cd",
			wantSource:  "argocd",
			wantVersion: "v2.8.4",
		},
		{
			name:        "Argo CD without images: the knowledge base maps the exact chart version",
			found:       []scanner.InstalledTool{{Name: "vault", ChartName: "vault", ChartVersion: "0.28.0", Source: "argocd"}},
			wantTool:    "vault",
			wantSource:  "argocd",
			wantVersion: "1.16.1",
		},
		{
			name:        "a chart version between entries stays unknown",
			found:       []scanner.InstalledTool{{Name: "argo-cd", ChartName: "argo-cd", ChartVersion: "5.46.8", Source: "argocd"}},
			wantTool:    "argo-cd",
			wantSource:  "argocd",
			wantVersion: "",
		},
		{
			name: "istio base counts only with Istio's origin; istiod alone identifies it",
			found: []scanner.InstalledTool{
				{Name: "base", ChartName: "base", CurrentVersion: "1.22.0", Source: "helm", ChartOrigins: []string{"https://istio.io"}},
				{Name: "istiod", ChartName: "istiod", CurrentVersion: "1.22.0", Source: "helm"},
				{Name: "base", ChartName: "base", CurrentVersion: "0.3.0", Source: "helm", ChartOrigins: []string{"https://charts.example.com"}},
			},
			wantTool:    "istio",
			wantSource:  "helm",
			wantVersion: "1.22.0",
			wantUnknown: []string{"base"},
		},
		{
			// As seen on kind in S26: Istio 1.30 deployed by two Argo CD
			// Applications from blob.istio.io. The 1.30 chart runs
			// registry.istio.io/release/pilot, and 1.30.5 is no knowledge-base
			// chart version, so only istiod's image gives the version.
			name: "Argo CD: istio base and istiod, the version from istiod's 1.30 image",
			found: []scanner.InstalledTool{
				{
					Name: "istio-base", ChartName: "base", ChartVersion: "1.30.5", Source: "argocd",
					ChartOrigins: []string{"https://blob.istio.io/istio-release/charts"},
				},
				{
					Name: "istiod", ChartName: "istiod", ChartVersion: "1.30.5", Source: "argocd",
					ChartOrigins: []string{"https://blob.istio.io/istio-release/charts"},
					Images:       []string{"registry.istio.io/release/pilot:1.30.5"},
				},
			},
			wantTool:    "istio",
			wantSource:  "argocd",
			wantVersion: "1.30.5",
		},
		{
			name: "Helm beats a raw detection of the same tool",
			found: []scanner.InstalledTool{
				{Name: "cert-manager", CurrentVersion: "v1.14.0", Source: "raw"},
				{Name: "cert-manager", ChartName: "cert-manager", CurrentVersion: "v1.14.0", Source: "helm"},
			},
			wantTool:    "cert-manager",
			wantSource:  "helm",
			wantVersion: "v1.14.0",
		},
		{
			name: "a GitOps owner beats Helm",
			found: []scanner.InstalledTool{
				{Name: "external-secrets", ChartName: "external-secrets", CurrentVersion: "v0.9.5", Source: "helm"},
				{Name: "external-secrets", ChartName: "external-secrets", CurrentVersion: "v0.9.5", Source: "fluxcd"},
			},
			wantTool:    "external-secrets",
			wantSource:  "fluxcd",
			wantVersion: "v0.9.5",
		},
		{
			name: "between equal sources, a comparable version wins",
			found: []scanner.InstalledTool{
				{Name: "vault", CurrentVersion: "latest", Source: "raw"},
				{Name: "vault", CurrentVersion: "1.16.1", Source: "raw"},
			},
			wantTool:    "vault",
			wantSource:  "raw",
			wantVersion: "1.16.1",
		},
		{
			name: "charts with no knowledge-base entry are listed once, sorted",
			found: []scanner.InstalledTool{
				{Name: "velero", ChartName: "velero", Source: "helm"},
				{Name: "ingress-nginx", ChartName: "ingress-nginx", Source: "argocd"},
				{Name: "velero", ChartName: "velero", Source: "fluxcd"},
			},
			wantUnknown: []string{"ingress-nginx", "velero"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			installed, unknown := resolveInstalled(m, detections, tc.found)
			if !slices.Equal(unknown, tc.wantUnknown) {
				t.Errorf("unknown = %v, want %v", unknown, tc.wantUnknown)
			}
			if tc.wantTool == "" {
				if len(installed) != 0 {
					t.Errorf("installed = %+v, want none", installed)
				}
				return
			}
			if len(installed) != 1 {
				t.Fatalf("installed = %+v, want only %s", installed, tc.wantTool)
			}
			got, ok := installed[tc.wantTool]
			if !ok {
				t.Fatalf("installed = %+v, want %s", installed, tc.wantTool)
			}
			if got.Name != tc.wantTool || got.Source != tc.wantSource || got.CurrentVersion != tc.wantVersion {
				t.Errorf("got Name=%q Source=%q CurrentVersion=%q, want %q, %q, %q",
					got.Name, got.Source, got.CurrentVersion, tc.wantTool, tc.wantSource, tc.wantVersion)
			}
		})
	}
}

// --- Reconcile against a fake API server ---

// policyNamespace is where the test policies live, and so the plans autoplan
// creates.
const policyNamespace = "viltrumite-system"

// watchAll lists every namespace the test clusters install tools into. Flux
// HelmReleases live in flux-system, which no test policy watches.
var watchAll = []string{"argocd", "cert-manager", "external-secrets", "istio-system", "monitoring", "vault"}

// testCluster is what a fake cluster holds besides the policy: API objects
// (workloads, Flux HelmReleases, Argo CD Applications, StackUpgrades) and the
// Helm releases stored in each namespace.
type testCluster struct {
	objects []client.Object
	helm    map[string][]*release.Release
}

// newPolicyReconciler returns a reconciler over a fake API server that holds
// policy (unless nil) and cluster and serves status as a subresource of both
// CRDs, as the real CRDs do (TestEnvtestStatusSubresource). funcs intercept
// client calls.
func newPolicyReconciler(t *testing.T, policy *kubeviltrumitev1alpha1.CompatibilityPolicy, cluster testCluster, funcs interceptor.Funcs) *CompatibilityPolicyReconciler {
	t.Helper()
	objs := slices.Clone(cluster.objects)
	if policy != nil {
		objs = append(objs, policy)
	}
	c := fake.NewClientBuilder().
		WithScheme(newTestScheme(t)).
		WithObjects(objs...).
		WithStatusSubresource(&kubeviltrumitev1alpha1.CompatibilityPolicy{}, &kubeviltrumitev1alpha1.StackUpgrade{}).
		WithInterceptorFuncs(funcs).
		Build()
	return policyReconcilerFor(t, c, cluster.helm)
}

// policyReconcilerFor returns a reconciler over c with the embedded knowledge
// base, wired as cmd/operator/main.go wires it except that Helm releases come
// from helm: a test never reaches the cluster in the current kube-context.
func policyReconcilerFor(t *testing.T, c client.Client, helm map[string][]*release.Release) *CompatibilityPolicyReconciler {
	t.Helper()
	m, detections := embeddedKB(t)
	return &CompatibilityPolicyReconciler{
		Client: c,
		Scheme: c.Scheme(),
		Scanner: &scanner.ClusterScanner{
			Client: c,
			ListHelmReleases: func(_ context.Context, namespace string) ([]*release.Release, error) {
				return helm[namespace], nil
			},
		},
		WorkloadScanner: &scanner.WorkloadScanner{Client: c},
		Matrix:          m,
		Detections:      detections,
	}
}

// reconcilePolicy reconciles policy once and returns the result and the
// policy as stored afterwards.
func reconcilePolicy(t *testing.T, r *CompatibilityPolicyReconciler, policy *kubeviltrumitev1alpha1.CompatibilityPolicy) (ctrl.Result, kubeviltrumitev1alpha1.CompatibilityPolicy) {
	t.Helper()
	ctx := context.Background()
	key := client.ObjectKeyFromObject(policy)
	res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var got kubeviltrumitev1alpha1.CompatibilityPolicy
	if err := r.Client.Get(ctx, key, &got); err != nil {
		t.Fatalf("Get policy: %v", err)
	}
	return res, got
}

// newPolicy returns the policy "platform" in policyNamespace.
func newPolicy(spec kubeviltrumitev1alpha1.CompatibilityPolicySpec) *kubeviltrumitev1alpha1.CompatibilityPolicy {
	return &kubeviltrumitev1alpha1.CompatibilityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: policyNamespace},
		Spec:       spec,
	}
}

// rawDeployment is a Deployment a raw (kubectl apply) install runs, with one
// container named after it.
func rawDeployment(name, namespace, image string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: podTemplate(name, image),
		},
	}
}

// rawStatefulSet is rawDeployment's StatefulSet.
func rawStatefulSet(name, namespace, image string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.StatefulSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": name}},
			Template: podTemplate(name, image),
		},
	}
}

func podTemplate(name, image string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": name}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: name, Image: image}}},
	}
}

// helmRelease is a plain Helm release of a chart; origins are the chart's
// home and then its sources.
func helmRelease(name, namespace, chartName, chartVersion, appVersion string, origins ...string) *release.Release {
	md := &chart.Metadata{Name: chartName, Version: chartVersion, AppVersion: appVersion}
	if len(origins) > 0 {
		md.Home, md.Sources = origins[0], origins[1:]
	}
	return &release.Release{Name: name, Namespace: namespace, Chart: &chart.Chart{Metadata: md}}
}

// fluxHelmRelease is a Flux v2 HelmRelease in flux-system that installed a
// chart into namespace. Its status.history records the deployed release under
// Flux's default name, "<namespace>-<name>".
func fluxHelmRelease(name, namespace, chartName, chartVersion, appVersion string) *unstructured.Unstructured {
	hr := &unstructured.Unstructured{}
	hr.SetGroupVersionKind(schema.GroupVersionKind{Group: "helm.toolkit.fluxcd.io", Version: "v2", Kind: "HelmRelease"})
	hr.SetName(name)
	hr.SetNamespace("flux-system")
	_ = unstructured.SetNestedField(hr.Object, chartName, "spec", "chart", "spec", "chart")
	_ = unstructured.SetNestedField(hr.Object, namespace, "spec", "targetNamespace")
	_ = unstructured.SetNestedSlice(hr.Object, []interface{}{map[string]interface{}{
		"version": int64(1), "status": "deployed", "name": namespace + "-" + name, "namespace": namespace,
		"chartName": chartName, "chartVersion": chartVersion, "appVersion": appVersion,
	}}, "status", "history")
	return hr
}

// fromHelmRepository makes a HelmRelease's chart come from the Flux
// HelmRepository flux-system/name.
func fromHelmRepository(hr *unstructured.Unstructured, name string) *unstructured.Unstructured {
	_ = unstructured.SetNestedMap(hr.Object, map[string]interface{}{"kind": "HelmRepository", "name": name},
		"spec", "chart", "spec", "sourceRef")
	return hr
}

// fluxHelmRepository is a Flux v1 HelmRepository in flux-system.
func fluxHelmRepository(name, url string) *unstructured.Unstructured {
	repo := &unstructured.Unstructured{}
	repo.SetGroupVersionKind(schema.GroupVersionKind{Group: "source.toolkit.fluxcd.io", Version: "v1", Kind: "HelmRepository"})
	repo.SetName(name)
	repo.SetNamespace("flux-system")
	_ = unstructured.SetNestedField(repo.Object, url, "spec", "url")
	return repo
}

// argoApplication is an Argo CD Application in the argocd namespace that
// deploys a chart at revision into namespace and reports running images.
func argoApplication(name, namespace, chartName, revision string, images ...string) *unstructured.Unstructured {
	app := &unstructured.Unstructured{}
	app.SetGroupVersionKind(schema.GroupVersionKind{Group: "argoproj.io", Version: "v1alpha1", Kind: "Application"})
	app.SetName(name)
	app.SetNamespace("argocd")
	_ = unstructured.SetNestedMap(app.Object, map[string]interface{}{
		"repoURL": "https://charts.example.com", "chart": chartName, "targetRevision": revision,
	}, "spec", "source")
	_ = unstructured.SetNestedField(app.Object, namespace, "spec", "destination", "namespace")
	if len(images) > 0 {
		_ = unstructured.SetNestedStringSlice(app.Object, images, "status", "summary", "images")
	}
	return app
}

// TestPolicyReconcile_DiscoveryReport reconciles a policy without
// trackedTools over a cluster that runs five of the six knowledge-base tools
// through every source, and checks the whole report: one status message of
// each kind.
func TestPolicyReconcile_DiscoveryReport(t *testing.T) {
	policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{
		WatchNamespaces: []string{"argocd", "backup", "cert-manager", "external-secrets", "istio-system", "monitoring", "vault"},
	})
	cluster := testCluster{
		objects: []client.Object{
			// A chart version between two knowledge-base entries, and no images.
			argoApplication("argo-cd", "argocd", "argo-cd", "5.46.8"),
			rawDeployment("cert-manager", "cert-manager", "quay.io/jetstack/cert-manager-controller:v1.14.0"),
			fluxHelmRelease("external-secrets", "external-secrets", "external-secrets", "0.9.5", "v0.9.5"),
			rawDeployment("prometheus-operator", "monitoring", "quay.io/prometheus-operator/prometheus-operator:latest"),
		},
		helm: map[string][]*release.Release{
			"backup": {helmRelease("velero", "backup", "velero", "7.2.1", "1.14.0")},
			// The Helm release the Flux HelmRelease manages: reported once, as fluxcd.
			"external-secrets": {helmRelease("external-secrets-external-secrets", "external-secrets", "external-secrets", "0.9.5", "v0.9.5")},
			// A chart named like Istio's base chart that does not come from Istio.
			"istio-system": {helmRelease("base", "istio-system", "base", "0.3.0", "0.3.0", "https://charts.example.com")},
			// The newest vault chart: up to date.
			"vault": {helmRelease("vault", "vault", "vault", "0.34.1", "2.0.4", "https://www.vaultproject.io")},
		},
	}
	r := newPolicyReconciler(t, policy, cluster, interceptor.Funcs{})

	res, got := reconcilePolicy(t, r, policy)

	// riskTolerance is unset, so HIGH: each tool is offered its newest
	// knowledge-base entry, with the risk of the whole path to it.
	want := kubeviltrumitev1alpha1.CompatibilityPolicyStatus{
		Mode: "discovery",
		Tools: []kubeviltrumitev1alpha1.TrackedToolStatus{
			{Name: "argo-cd", Installed: true, Source: "argocd", Namespace: "argocd", Message: "installed version unknown"},
			{Name: "cert-manager", Installed: true, InstalledVersion: "v1.14.0", Source: "raw", Namespace: "cert-manager",
				UpgradeAvailable: true, RecommendedVersion: "1.21.0", Risk: ai.RiskHigh, Message: "upgrade available"},
			{Name: "external-secrets", Installed: true, InstalledVersion: "v0.9.5", Source: "fluxcd", Namespace: "external-secrets",
				UpgradeAvailable: true, RecommendedVersion: "2.11.0", Risk: ai.RiskHigh, Message: "upgrade available"},
			{Name: "istio", Message: "not currently installed in cluster"},
			{Name: "prometheus-stack", Installed: true, InstalledVersion: "latest", Source: "raw", Namespace: "monitoring",
				Message: `installed version "latest" not recognised`},
			{Name: "vault", Installed: true, InstalledVersion: "2.0.4", Source: "helm", Namespace: "vault", Message: "up to date"},
		},
		UnknownInstalled: []string{"base", "velero"},
	}
	if got.Status.LastScanTime == nil {
		t.Error("status.lastScanTime is not set")
	}
	got.Status.LastScanTime = nil
	if !reflect.DeepEqual(got.Status, want) {
		t.Errorf("status:\n got %+v\nwant %+v", got.Status, want)
	}
	if res != (ctrl.Result{RequeueAfter: 5 * time.Minute}) {
		t.Errorf("result = %+v, want RequeueAfter 5m", res)
	}
}

// TestPolicyReconcile_TrackedTools covers discovery and focused mode. Each
// policy starts with a stale status, which the scan replaces.
func TestPolicyReconcile_TrackedTools(t *testing.T) {
	tests := []struct {
		name            string
		tracked         []string
		wantMode        string
		wantTools       []string
		wantUntrackable []string
	}{
		{
			name:      "none: discovery mode evaluates every knowledge-base tool",
			wantMode:  "discovery",
			wantTools: []string{"argo-cd", "cert-manager", "external-secrets", "istio", "prometheus-stack", "vault"},
		},
		{
			name:      "aliases name their tools, kept in the order given",
			tracked:   []string{"kube-prometheus-stack", "argocd", "istiod"},
			wantMode:  "focused",
			wantTools: []string{"prometheus-stack", "argo-cd", "istio"},
		},
		{
			name:      "a tool named twice, directly or by an alias, is evaluated once",
			tracked:   []string{"istio", "cert-manager", "base", "cert-manager"},
			wantMode:  "focused",
			wantTools: []string{"istio", "cert-manager"},
		},
		{
			name:            "names without a knowledge-base entry are untrackable, each listed once",
			tracked:         []string{"velero", "vault", "ingress-nginx", "velero"},
			wantMode:        "focused",
			wantTools:       []string{"vault"},
			wantUntrackable: []string{"velero", "ingress-nginx"},
		},
		{
			name:            "only unknown names: focused mode with nothing to evaluate",
			tracked:         []string{"velero"},
			wantMode:        "focused",
			wantUntrackable: []string{"velero"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{WatchNamespaces: watchAll, TrackedTools: tc.tracked})
			policy.Status = kubeviltrumitev1alpha1.CompatibilityPolicyStatus{
				Mode:             "stale",
				Tools:            []kubeviltrumitev1alpha1.TrackedToolStatus{{Name: "stale"}},
				UntrackableTools: []string{"stale"},
				UnknownInstalled: []string{"stale"},
			}
			r := newPolicyReconciler(t, policy, testCluster{}, interceptor.Funcs{})

			_, got := reconcilePolicy(t, r, policy)

			var tools []string
			for _, ts := range got.Status.Tools {
				tools = append(tools, ts.Name)
				if ts.Installed || ts.Message != "not currently installed in cluster" {
					t.Errorf("%s: %+v, want not installed (the cluster is empty)", ts.Name, ts)
				}
			}
			if got.Status.Mode != tc.wantMode {
				t.Errorf("mode = %q, want %q", got.Status.Mode, tc.wantMode)
			}
			if !slices.Equal(tools, tc.wantTools) {
				t.Errorf("tools = %v, want %v", tools, tc.wantTools)
			}
			if !slices.Equal(got.Status.UntrackableTools, tc.wantUntrackable) {
				t.Errorf("untrackableTools = %v, want %v", got.Status.UntrackableTools, tc.wantUntrackable)
			}
			if got.Status.UnknownInstalled != nil {
				t.Errorf("unknownInstalled = %v, want none", got.Status.UnknownInstalled)
			}
		})
	}
}

// TestPolicyReconcile_ToolStatus reconciles a focused policy that tracks one
// tool and checks the tool's record, for each way a tool can be installed.
func TestPolicyReconcile_ToolStatus(t *testing.T) {
	tests := []struct {
		name    string
		tracked string
		cluster testCluster
		want    kubeviltrumitev1alpha1.TrackedToolStatus
	}{
		{
			name:    "nothing installed",
			tracked: "cert-manager",
			want:    kubeviltrumitev1alpha1.TrackedToolStatus{Name: "cert-manager", Message: "not currently installed in cluster"},
		},
		{
			name:    "Helm release of a chart named by an alias",
			tracked: "kube-prometheus-stack",
			cluster: testCluster{helm: map[string][]*release.Release{
				"monitoring": {helmRelease("kube-prometheus-stack", "monitoring", "kube-prometheus-stack", "48.0.0", "v0.66.0")},
			}},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "prometheus-stack", Installed: true, InstalledVersion: "v0.66.0", Source: "helm", Namespace: "monitoring",
				UpgradeAvailable: true, RecommendedVersion: "0.94.0", Risk: ai.RiskHigh, Message: "upgrade available",
			},
		},
		{
			name:    "Helm wins over a raw detection of the same tool",
			tracked: "cert-manager",
			cluster: testCluster{
				objects: []client.Object{rawDeployment("cert-manager", "cert-manager", "quay.io/jetstack/cert-manager-controller:v1.13.0")},
				helm: map[string][]*release.Release{
					"cert-manager": {helmRelease("cert-manager", "cert-manager", "cert-manager", "v1.14.0", "v1.14.0")},
				},
			},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "cert-manager", Installed: true, InstalledVersion: "v1.14.0", Source: "helm", Namespace: "cert-manager",
				UpgradeAvailable: true, RecommendedVersion: "1.21.0", Risk: ai.RiskHigh, Message: "upgrade available",
			},
		},
		{
			name:    "Argo CD: the app version comes from a known image",
			tracked: "argocd",
			cluster: testCluster{objects: []client.Object{
				argoApplication("argo-cd", "argocd", "argo-cd", "5.43.0", "redis:7.0.11-alpine", "quay.io/argoproj/argocd:v2.8.4"),
			}},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "argo-cd", Installed: true, InstalledVersion: "v2.8.4", Source: "argocd", Namespace: "argocd",
				UpgradeAvailable: true, RecommendedVersion: "3.5.0", Risk: ai.RiskHigh, Message: "upgrade available",
			},
		},
		{
			name:    "Argo CD: the knowledge base maps the exact chart version",
			tracked: "vault",
			cluster: testCluster{objects: []client.Object{argoApplication("vault", "vault", "vault", "0.25.0")}},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "vault", Installed: true, InstalledVersion: "1.14.0", Source: "argocd", Namespace: "vault",
				UpgradeAvailable: true, RecommendedVersion: "2.0.4", Risk: ai.RiskHigh, Message: "upgrade available",
			},
		},
		{
			name:    "istio's base chart counts when it comes from Istio",
			tracked: "istio",
			cluster: testCluster{helm: map[string][]*release.Release{
				"istio-system": {helmRelease("istio-base", "istio-system", "base", "1.21.0", "1.21.0", "https://istio.io")},
			}},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "istio", Installed: true, InstalledVersion: "1.21.0", Source: "helm", Namespace: "istio-system",
				UpgradeAvailable: true, RecommendedVersion: "1.31.0", Risk: ai.RiskHigh, Message: "upgrade available",
			},
		},
		{
			name:    "raw image without a tag: installed version unknown",
			tracked: "istio",
			cluster: testCluster{objects: []client.Object{rawDeployment("istiod", "istio-system", "docker.io/istio/pilot")}},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "istio", Installed: true, Source: "raw", Namespace: "istio-system", Message: "installed version unknown",
			},
		},
		{
			name:    "raw StatefulSet whose tag is not a version",
			tracked: "vault",
			cluster: testCluster{objects: []client.Object{rawStatefulSet("vault", "vault", "hashicorp/vault:latest")}},
			want: kubeviltrumitev1alpha1.TrackedToolStatus{
				Name: "vault", Installed: true, InstalledVersion: "latest", Source: "raw", Namespace: "vault",
				Message: `installed version "latest" not recognised`,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{WatchNamespaces: watchAll, TrackedTools: []string{tc.tracked}})
			r := newPolicyReconciler(t, policy, tc.cluster, interceptor.Funcs{})

			_, got := reconcilePolicy(t, r, policy)

			want := []kubeviltrumitev1alpha1.TrackedToolStatus{tc.want}
			if !reflect.DeepEqual(got.Status.Tools, want) {
				t.Errorf("tools:\n got %+v\nwant %+v", got.Status.Tools, want)
			}
		})
	}
}

// TestPolicyReconcile_RiskTolerance checks that the recommendation is the
// newest version at or below riskTolerance, and that an unset tolerance means
// HIGH. Istio's knowledge base above 1.25: 1.26.0 LOW, 1.27.0 HIGH, 1.28.0 and
// 1.29.0 MEDIUM, 1.30.0 and 1.31.0 HIGH. The risk of an upgrade is the highest
// of every entry on the way, so 1.27.0 caps LOW and MEDIUM at 1.26.0.
func TestPolicyReconcile_RiskTolerance(t *testing.T) {
	tests := []struct {
		name        string
		tolerance   ai.RiskLevel
		installed   string
		wantVersion string
		wantRisk    ai.RiskLevel
		wantMessage string
	}{
		{"unset means HIGH", "", "1.25.0", "1.31.0", ai.RiskHigh, "upgrade available"},
		{"LOW", ai.RiskLow, "1.25.0", "1.26.0", ai.RiskLow, "upgrade available"},
		{"MEDIUM stops before the HIGH entry on the way", ai.RiskMedium, "1.25.0", "1.26.0", ai.RiskLow, "upgrade available"},
		{"HIGH", ai.RiskHigh, "1.25.0", "1.31.0", ai.RiskHigh, "upgrade available"},
		{"the only newer versions are riskier than the tolerance", ai.RiskMedium, "1.30.0", "", "", "up to date"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{
				WatchNamespaces: watchAll,
				TrackedTools:    []string{"istio"},
				RiskTolerance:   tc.tolerance,
			})
			cluster := testCluster{objects: []client.Object{
				rawDeployment("istiod", "istio-system", "docker.io/istio/pilot:"+tc.installed),
			}}
			r := newPolicyReconciler(t, policy, cluster, interceptor.Funcs{})

			_, got := reconcilePolicy(t, r, policy)

			if len(got.Status.Tools) != 1 {
				t.Fatalf("tools = %+v, want istio only", got.Status.Tools)
			}
			ts := got.Status.Tools[0]
			if ts.RecommendedVersion != tc.wantVersion || ts.Risk != tc.wantRisk || ts.Message != tc.wantMessage ||
				ts.UpgradeAvailable != (tc.wantVersion != "") {
				t.Errorf("got recommended %q (%s), upgradeAvailable %t, %q; want %q (%s), %q",
					ts.RecommendedVersion, ts.Risk, ts.UpgradeAvailable, ts.Message, tc.wantVersion, tc.wantRisk, tc.wantMessage)
			}
		})
	}
}

// autoplanCluster runs three tools with an upgrade available when
// riskTolerance is unset (HIGH): see autoplanPlans. Each path crosses a HIGH
// entry, so each plan is HIGH.
func autoplanCluster() testCluster {
	return testCluster{
		objects: []client.Object{
			rawDeployment("cert-manager", "cert-manager", "quay.io/jetstack/cert-manager-controller:v1.12.0"),
			rawDeployment("istiod", "istio-system", "docker.io/istio/pilot:1.25.0"),
		},
		helm: map[string][]*release.Release{
			"external-secrets": {helmRelease("external-secrets", "external-secrets", "external-secrets", "0.9.5", "v0.9.5")},
		},
	}
}

// autoplanPlans are the StackUpgrades autoplan may create over
// autoplanCluster, by name.
var autoplanPlans = map[string]kubeviltrumitev1alpha1.ToolUpgradeSpec{
	"auto-cert-manager-1.21.0": {
		Name: "cert-manager", CurrentVersion: "v1.12.0", TargetVersion: "1.21.0", Risk: ai.RiskHigh,
		Source: "raw", Namespace: "cert-manager",
	},
	"auto-external-secrets-2.11.0": {
		Name: "external-secrets", CurrentVersion: "v0.9.5", TargetVersion: "2.11.0", Risk: ai.RiskHigh,
		Source: "helm", Namespace: "external-secrets", ReleaseName: "external-secrets",
		Chart: &kubeviltrumitev1alpha1.ChartRef{Name: "external-secrets", Version: "2.11.0", Repository: "https://charts.external-secrets.io"},
	},
	"auto-istio-1.31.0": {
		Name: "istio", CurrentVersion: "1.25.0", TargetVersion: "1.31.0", Risk: ai.RiskHigh,
		Source: "raw", Namespace: "istio-system",
	},
}

// listUpgrades returns the StackUpgrades opts select, sorted by name.
func listUpgrades(t *testing.T, c client.Client, opts ...client.ListOption) []kubeviltrumitev1alpha1.StackUpgrade {
	t.Helper()
	var list kubeviltrumitev1alpha1.StackUpgradeList
	if err := c.List(context.Background(), &list, opts...); err != nil {
		t.Fatalf("List StackUpgrades: %v", err)
	}
	slices.SortFunc(list.Items, func(a, b kubeviltrumitev1alpha1.StackUpgrade) int {
		return cmp.Compare(a.Name, b.Name)
	})
	return list.Items
}

// TestPolicyReconcile_Autoplan checks the push step: plans are created only
// when autoplan is enabled, only up to maxRisk (LOW when unset), in the
// policy's namespace, and with spec.approved when autoApprove is set. The
// status is the StackUpgrade controller's: autoplan writes none.
func TestPolicyReconcile_Autoplan(t *testing.T) {
	tests := []struct {
		name      string
		autoplan  *kubeviltrumitev1alpha1.AutoplanConfig
		wantPlans []string
	}{
		{name: "no autoplan: report only"},
		{
			name:     "disabled: nothing is created, whatever else it sets",
			autoplan: &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: false, MaxRisk: ai.RiskBlocking, AutoApprove: true},
		},
		{
			name:     "maxRisk unset means LOW: every plan here is HIGH",
			autoplan: &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true},
		},
		{
			name:     "maxRisk MEDIUM: every plan here is HIGH",
			autoplan: &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true, MaxRisk: ai.RiskMedium},
		},
		{
			name:      "maxRisk HIGH",
			autoplan:  &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true, MaxRisk: ai.RiskHigh},
			wantPlans: []string{"auto-cert-manager-1.21.0", "auto-external-secrets-2.11.0", "auto-istio-1.31.0"},
		},
		{
			name:      "autoApprove creates the plans approved",
			autoplan:  &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true, MaxRisk: ai.RiskHigh, AutoApprove: true},
			wantPlans: []string{"auto-cert-manager-1.21.0", "auto-external-secrets-2.11.0", "auto-istio-1.31.0"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{WatchNamespaces: watchAll, Autoplan: tc.autoplan})
			r := newPolicyReconciler(t, policy, autoplanCluster(), interceptor.Funcs{})

			reconcilePolicy(t, r, policy)

			autoApprove := tc.autoplan != nil && tc.autoplan.AutoApprove
			var names []string
			for _, su := range listUpgrades(t, r.Client) {
				names = append(names, su.Name)
				want := []kubeviltrumitev1alpha1.ToolUpgradeSpec{autoplanPlans[su.Name]}
				if su.Namespace != policyNamespace {
					t.Errorf("%s: namespace %q, want the policy's, %q", su.Name, su.Namespace, policyNamespace)
				}
				if !reflect.DeepEqual(su.Spec.Tools, want) {
					t.Errorf("%s: tools %+v, want %+v", su.Name, su.Spec.Tools, want)
				}
				if su.Spec.Approved != autoApprove {
					t.Errorf("%s: approved %t, want %t", su.Name, su.Spec.Approved, autoApprove)
				}
				if !reflect.DeepEqual(su.Status, kubeviltrumitev1alpha1.StackUpgradeStatus{}) {
					t.Errorf("%s: status %+v, want none", su.Name, su.Status)
				}
			}
			if !slices.Equal(names, tc.wantPlans) {
				t.Errorf("plans = %v, want %v", names, tc.wantPlans)
			}
		})
	}
}

// TestPolicyReconcile_AutoplanIdempotent checks that each plan is created
// once: a StackUpgrade that already has a plan's name is left as it is, and a
// second scan creates nothing.
func TestPolicyReconcile_AutoplanIdempotent(t *testing.T) {
	// A plan an earlier scan created, since carried out.
	done := &kubeviltrumitev1alpha1.StackUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "auto-external-secrets-2.11.0", Namespace: policyNamespace},
		Spec: kubeviltrumitev1alpha1.StackUpgradeSpec{
			Tools: []kubeviltrumitev1alpha1.ToolUpgradeSpec{{
				Name: "external-secrets", CurrentVersion: "v0.9.0", TargetVersion: "2.11.0", Risk: ai.RiskHigh,
				Source: "helm", Namespace: "external-secrets", ReleaseName: "external-secrets",
				Chart: &kubeviltrumitev1alpha1.ChartRef{Name: "external-secrets", Version: "2.11.0", Repository: "https://charts.external-secrets.io"},
			}},
			Approved: true,
		},
		Status: kubeviltrumitev1alpha1.StackUpgradeStatus{Phase: kubeviltrumitev1alpha1.UpgradePhaseSucceeded},
	}
	cluster := autoplanCluster()
	cluster.objects = append(cluster.objects, done)
	policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{
		WatchNamespaces: watchAll,
		Autoplan:        &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true, MaxRisk: ai.RiskHigh, AutoApprove: true},
	})
	var created []string
	r := newPolicyReconciler(t, policy, cluster, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			created = append(created, obj.GetName())
			return c.Create(ctx, obj, opts...)
		},
	})
	ctx := context.Background()
	var before kubeviltrumitev1alpha1.StackUpgrade
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(done), &before); err != nil {
		t.Fatalf("Get %s: %v", done.Name, err)
	}

	reconcilePolicy(t, r, policy)
	reconcilePolicy(t, r, policy)

	if want := []string{"auto-cert-manager-1.21.0", "auto-istio-1.31.0"}; !slices.Equal(created, want) {
		t.Errorf("created %v over two scans, want %v", created, want)
	}
	if n := len(listUpgrades(t, r.Client)); n != 3 {
		t.Errorf("%d StackUpgrades, want 3", n)
	}
	var after kubeviltrumitev1alpha1.StackUpgrade
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(done), &after); err != nil {
		t.Fatalf("Get %s: %v", done.Name, err)
	}
	if after.ResourceVersion != before.ResourceVersion || after.Status.Phase != kubeviltrumitev1alpha1.UpgradePhaseSucceeded {
		t.Errorf("existing plan changed: resourceVersion %s -> %s, phase %q", before.ResourceVersion, after.ResourceVersion, after.Status.Phase)
	}
}

// TestPolicyReconcile_AutoplanInstallReference checks what a plan records
// about where its tool is installed, for each source: the release and its
// namespace, the managing GitOps object, and the chart to install, whose
// version comes from the knowledge base and whose repository comes from the
// install when it records one.
func TestPolicyReconcile_AutoplanInstallReference(t *testing.T) {
	policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{
		WatchNamespaces: watchAll,
		Autoplan:        &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true, MaxRisk: ai.RiskHigh},
	})
	cluster := testCluster{
		objects: []client.Object{
			argoApplication("argo-cd", "argocd", "argo-cd", "5.43.0", "quay.io/argoproj/argocd:v2.8.4"),
			fromHelmRepository(fluxHelmRelease("external-secrets", "external-secrets", "external-secrets", "0.9.5", "v0.9.5"), "eso-mirror"),
			fluxHelmRepository("eso-mirror", "https://charts.mirror.example.com/external-secrets"),
			rawDeployment("cert-manager", "cert-manager", "quay.io/jetstack/cert-manager-controller:v1.12.0"),
		},
		helm: map[string][]*release.Release{
			"monitoring": {helmRelease("kps", "monitoring", "kube-prometheus-stack", "48.0.0", "v0.66.0")},
		},
	}
	r := newPolicyReconciler(t, policy, cluster, interceptor.Funcs{})

	reconcilePolicy(t, r, policy)

	want := map[string]kubeviltrumitev1alpha1.ToolUpgradeSpec{
		// The Application's repoURL; the release is named after the Application.
		"auto-argo-cd-3.5.0": {
			Name: "argo-cd", CurrentVersion: "v2.8.4", TargetVersion: "3.5.0", Risk: ai.RiskHigh,
			Source: "argocd", Namespace: "argocd", ReleaseName: "argo-cd",
			Chart:     &kubeviltrumitev1alpha1.ChartRef{Name: "argo-cd", Version: "10.2.3", Repository: "https://charts.example.com"},
			ManagedBy: &kubeviltrumitev1alpha1.ManagedByRef{Kind: "Application", Namespace: "argocd", Name: "argo-cd"},
		},
		// Raw: no release, no chart.
		"auto-cert-manager-1.21.0": {
			Name: "cert-manager", CurrentVersion: "v1.12.0", TargetVersion: "1.21.0", Risk: ai.RiskHigh,
			Source: "raw", Namespace: "cert-manager",
		},
		// The HelmRepository's url, not the knowledge base's.
		"auto-external-secrets-2.11.0": {
			Name: "external-secrets", CurrentVersion: "v0.9.5", TargetVersion: "2.11.0", Risk: ai.RiskHigh,
			Source: "fluxcd", Namespace: "external-secrets", ReleaseName: "external-secrets-external-secrets",
			Chart:     &kubeviltrumitev1alpha1.ChartRef{Name: "external-secrets", Version: "2.11.0", Repository: "https://charts.mirror.example.com/external-secrets"},
			ManagedBy: &kubeviltrumitev1alpha1.ManagedByRef{Kind: "HelmRelease", Namespace: "flux-system", Name: "external-secrets"},
		},
		// Plain Helm records no repository: the knowledge base's. The chart
		// is named unlike the tool, and its version unlike the app's.
		"auto-prometheus-stack-0.94.0": {
			Name: "prometheus-stack", CurrentVersion: "v0.66.0", TargetVersion: "0.94.0", Risk: ai.RiskHigh,
			Source: "helm", Namespace: "monitoring", ReleaseName: "kps",
			Chart: &kubeviltrumitev1alpha1.ChartRef{
				Name: "kube-prometheus-stack", Version: "91.0.0", Repository: "https://prometheus-community.github.io/helm-charts",
			},
		},
	}
	got := map[string]kubeviltrumitev1alpha1.ToolUpgradeSpec{}
	for _, su := range listUpgrades(t, r.Client) {
		if len(su.Spec.Tools) != 1 {
			t.Errorf("%s: %d tools, want 1", su.Name, len(su.Spec.Tools))
			continue
		}
		got[su.Name] = su.Spec.Tools[0]
	}
	for name, w := range want {
		if g, ok := got[name]; !ok {
			t.Errorf("no plan %s", name)
		} else if !reflect.DeepEqual(g, w) {
			t.Errorf("%s:\n got %+v\nwant %+v", name, describeStep(g), describeStep(w))
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d plans, want %d", len(got), len(want))
	}
}

// describeStep prints a plan step with its chart and managing object.
func describeStep(s kubeviltrumitev1alpha1.ToolUpgradeSpec) string {
	out := fmt.Sprintf("%+v", s)
	if s.Chart != nil {
		out += fmt.Sprintf(" chart=%+v", *s.Chart)
	}
	if s.ManagedBy != nil {
		out += fmt.Sprintf(" managedBy=%+v", *s.ManagedBy)
	}
	return out
}

// TestPolicyReconcile_AutoplanNoChartVersion checks that autoplan skips an
// upgrade of a Helm-installed tool when the knowledge base has no chart
// version for the target: the plan could not say which chart to install. The
// report still offers the upgrade.
func TestPolicyReconcile_AutoplanNoChartVersion(t *testing.T) {
	kb := fstest.MapFS{"widget.yaml": {Data: []byte(`tool: widget
versions:
  - app_version: "1.0.0"
    source: "https://example.com/widget/1.0.0"
    min_kubernetes: "1.28"
    risk_level: low
    upgrade_notes: "First release."
  - app_version: "1.1.0"
    source: "https://example.com/widget/1.1.0"
    min_kubernetes: "1.28"
    risk_level: low
    upgrade_notes: "Read the release notes."
`)}}
	m, err := planner.Load(kb)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{
		WatchNamespaces: []string{"widget"},
		Autoplan:        &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true},
	})
	r := newPolicyReconciler(t, policy, testCluster{helm: map[string][]*release.Release{
		"widget": {helmRelease("widget", "widget", "widget", "0.1.0", "1.0.0")},
	}}, interceptor.Funcs{})
	r.Matrix, r.Detections = m, nil

	_, got := reconcilePolicy(t, r, policy)

	if len(got.Status.Tools) != 1 || got.Status.Tools[0].RecommendedVersion != "1.1.0" {
		t.Errorf("tools %+v, want widget with 1.1.0 recommended", got.Status.Tools)
	}
	if plans := listUpgrades(t, r.Client); len(plans) != 0 {
		t.Errorf("plans %+v, want none", plans)
	}
}

// TestPolicyReconcile_RequeueAfter checks that the next scan comes after
// scanInterval, 5m when unset, including when the reconciler is not
// configured and skips the scan.
func TestPolicyReconcile_RequeueAfter(t *testing.T) {
	tests := []struct {
		name      string
		interval  time.Duration
		noScanner bool
		want      time.Duration
	}{
		{name: "unset means 5m", want: 5 * time.Minute},
		{name: "scanInterval", interval: time.Hour, want: time.Hour},
		{name: "no scanner: no scan, same interval", interval: 30 * time.Second, noScanner: true, want: 30 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{
				WatchNamespaces: watchAll,
				ScanInterval:    metav1.Duration{Duration: tc.interval},
			})
			r := newPolicyReconciler(t, policy, testCluster{}, interceptor.Funcs{})
			if tc.noScanner {
				r.Scanner = nil
			}

			res, got := reconcilePolicy(t, r, policy)

			if res != (ctrl.Result{RequeueAfter: tc.want}) {
				t.Errorf("result = %+v, want RequeueAfter %s", res, tc.want)
			}
			if scanned := got.Status.LastScanTime != nil; scanned == tc.noScanner {
				t.Errorf("lastScanTime = %v, want a scan: %t", got.Status.LastScanTime, !tc.noScanner)
			}
		})
	}
}

// TestPolicyReconcile_PolicyDeleted checks that a request for a policy that
// no longer exists ends quietly: no error, no requeue.
func TestPolicyReconcile_PolicyDeleted(t *testing.T) {
	r := newPolicyReconciler(t, nil, testCluster{}, interceptor.Funcs{})

	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: "deleted", Namespace: policyNamespace},
	})
	if err != nil || res != (ctrl.Result{}) {
		t.Errorf("Reconcile = %+v, %v; want an empty result and no error", res, err)
	}
}

// TestPolicyReconcile_WorkloadScanFails checks that a failed raw scan costs
// only the raw results: the reconcile succeeds and the Helm find is reported.
func TestPolicyReconcile_WorkloadScanFails(t *testing.T) {
	policy := newPolicy(kubeviltrumitev1alpha1.CompatibilityPolicySpec{WatchNamespaces: watchAll, TrackedTools: []string{"cert-manager", "vault"}})
	cluster := testCluster{
		objects: []client.Object{rawDeployment("cert-manager", "cert-manager", "quay.io/jetstack/cert-manager-controller:v1.14.0")},
		helm:    map[string][]*release.Release{"vault": {helmRelease("vault", "vault", "vault", "0.34.1", "2.0.4")}},
	}
	r := newPolicyReconciler(t, policy, cluster, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*appsv1.DeploymentList); ok {
				return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, "", errors.New("denied"))
			}
			return c.List(ctx, list, opts...)
		},
	})

	_, got := reconcilePolicy(t, r, policy)

	// The report cannot tell a failed raw scan from no install; only the
	// operator log says the scan failed.
	want := []kubeviltrumitev1alpha1.TrackedToolStatus{
		{Name: "cert-manager", Message: "not currently installed in cluster"},
		{Name: "vault", Installed: true, InstalledVersion: "2.0.4", Source: "helm", Namespace: "vault", Message: "up to date"},
	}
	if !reflect.DeepEqual(got.Status.Tools, want) {
		t.Errorf("tools:\n got %+v\nwant %+v", got.Status.Tools, want)
	}
}

// --- envtest: a real API server with the CRDs from config/crd/bases ---

// TestEnvtestCompatibilityPolicyValidation creates policies from manifests,
// as kubectl apply sends them, and checks what the CRD schema rejects.
func TestEnvtestCompatibilityPolicyValidation(t *testing.T) {
	c := envtestClient(t)
	ns := envtestNamespace(t, c)

	type obj = map[string]interface{}
	tests := []struct {
		name    string
		spec    obj
		wantErr string // part of the rejection; "" means accepted
	}{
		{name: "empty spec", spec: obj{}},
		{
			name: "every field set",
			spec: obj{
				"watchNamespaces": []interface{}{"cert-manager"},
				"trackedTools":    []interface{}{"cert-manager", "argocd"},
				"riskTolerance":   "MEDIUM",
				"scanInterval":    "10m",
				"autoApprove":     obj{"patchVersions": true, "minorVersions": false},
				"autoplan":        obj{"enabled": true, "maxRisk": "MEDIUM", "autoApprove": true},
				"ai":              obj{"provider": "ollama", "endpoint": "http://ollama:11434", "model": "llama3.1", "timeout": "30s"},
				"gitRepo":         obj{"url": "https://github.com/example/platform", "branch": "main", "path": "clusters/prod"},
			},
		},
		{
			name:    "riskTolerance outside the risk levels",
			spec:    obj{"riskTolerance": "medium"},
			wantErr: `spec.riskTolerance: Unsupported value: "medium"`,
		},
		{
			name:    "autoplan.maxRisk outside the risk levels",
			spec:    obj{"autoplan": obj{"enabled": true, "maxRisk": "EXTREME"}},
			wantErr: `spec.autoplan.maxRisk: Unsupported value: "EXTREME"`,
		},
		{
			name:    "autoplan without enabled",
			spec:    obj{"autoplan": obj{"maxRisk": "LOW"}},
			wantErr: "spec.autoplan.enabled: Required value",
		},
		{
			name:    "ai.provider outside the providers",
			spec:    obj{"ai": obj{"provider": "gemini"}},
			wantErr: `spec.ai.provider: Unsupported value: "gemini"`,
		},
		{
			name:    "ai without a provider",
			spec:    obj{"ai": obj{"model": "llama3.1"}},
			wantErr: "spec.ai.provider: Required value",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			policy := &unstructured.Unstructured{Object: obj{"spec": tc.spec}}
			policy.SetGroupVersionKind(kubeviltrumitev1alpha1.GroupVersion.WithKind("CompatibilityPolicy"))
			policy.SetGenerateName("policy-")
			policy.SetNamespace(ns)

			err := c.Create(context.Background(), policy)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("rejected: %v", err)
			case tc.wantErr != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("err = %v, want Invalid with %q", err, tc.wantErr)
			}
		})
	}
}

// TestEnvtestCompatibilityPolicyDefaults creates a policy through the Go
// client with only the fields it needs, as a Go caller would, and checks the
// defaults the CRD fills in.
func TestEnvtestCompatibilityPolicyDefaults(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	policy := &kubeviltrumitev1alpha1.CompatibilityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "defaults", Namespace: envtestNamespace(t, c)},
		Spec: kubeviltrumitev1alpha1.CompatibilityPolicySpec{
			WatchNamespaces: []string{"cert-manager"},
			Autoplan:        &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true},
		},
	}
	if err := c.Create(ctx, policy); err != nil {
		t.Fatalf("Create: %v", err)
	}

	var got kubeviltrumitev1alpha1.CompatibilityPolicy
	if err := c.Get(ctx, client.ObjectKeyFromObject(policy), &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Spec.Autoplan == nil || got.Spec.Autoplan.MaxRisk != ai.RiskLow {
		t.Errorf("autoplan = %+v, want maxRisk defaulted to LOW", got.Spec.Autoplan)
	}
	// No CRD default: the reconciler reads these unset as HIGH and 5m.
	if got.Spec.RiskTolerance != "" || got.Spec.ScanInterval.Duration != 0 {
		t.Errorf("riskTolerance %q, scanInterval %s; want both unset", got.Spec.RiskTolerance, got.Spec.ScanInterval.Duration)
	}
}

// TestEnvtestStatusSubresource checks that both CRDs serve status as a
// subresource, which the reconcilers rely on and the fake client only
// emulates: an update leaves the status alone, a status update leaves the spec
// and the generation alone, and a status sent with a create is dropped, which
// is one reason the approval is part of the spec: autoplan creates a plan
// approved in one write.
func TestEnvtestStatusSubresource(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	ns := envtestNamespace(t, c)

	t.Run("CompatibilityPolicy", func(t *testing.T) {
		policy := &kubeviltrumitev1alpha1.CompatibilityPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: "status", Namespace: ns},
			Spec:       kubeviltrumitev1alpha1.CompatibilityPolicySpec{RiskTolerance: ai.RiskLow},
		}
		if err := c.Create(ctx, policy); err != nil {
			t.Fatalf("Create: %v", err)
		}
		key := client.ObjectKeyFromObject(policy)

		policy.Status.Mode = "discovery"
		policy.Spec.RiskTolerance = ai.RiskHigh
		if err := c.Status().Update(ctx, policy); err != nil {
			t.Fatalf("status update: %v", err)
		}
		var got kubeviltrumitev1alpha1.CompatibilityPolicy
		if err := c.Get(ctx, key, &got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status.Mode != "discovery" || got.Spec.RiskTolerance != ai.RiskLow || got.Generation != 1 {
			t.Errorf("after a status update: mode %q, riskTolerance %q, generation %d; want discovery, LOW, 1",
				got.Status.Mode, got.Spec.RiskTolerance, got.Generation)
		}

		got.Status.Mode = "focused"
		got.Spec.RiskTolerance = ai.RiskMedium
		if err := c.Update(ctx, &got); err != nil {
			t.Fatalf("update: %v", err)
		}
		var updated kubeviltrumitev1alpha1.CompatibilityPolicy
		if err := c.Get(ctx, key, &updated); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if updated.Status.Mode != "discovery" || updated.Spec.RiskTolerance != ai.RiskMedium || updated.Generation != 2 {
			t.Errorf("after an update: mode %q, riskTolerance %q, generation %d; want discovery, MEDIUM, 2",
				updated.Status.Mode, updated.Spec.RiskTolerance, updated.Generation)
		}
	})

	t.Run("StackUpgrade", func(t *testing.T) {
		plan := &kubeviltrumitev1alpha1.StackUpgrade{
			ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: ns},
			Spec: kubeviltrumitev1alpha1.StackUpgradeSpec{Tools: []kubeviltrumitev1alpha1.ToolUpgradeSpec{
				{Name: "cert-manager", CurrentVersion: "v1.12.0", TargetVersion: "1.14.0", Risk: ai.RiskLow, Source: "raw", Namespace: "cert-manager"},
			}},
			Status: kubeviltrumitev1alpha1.StackUpgradeStatus{Phase: kubeviltrumitev1alpha1.UpgradePhaseApproved},
		}
		if err := c.Create(ctx, plan); err != nil {
			t.Fatalf("Create: %v", err)
		}
		key := client.ObjectKeyFromObject(plan)
		var got kubeviltrumitev1alpha1.StackUpgrade
		if err := c.Get(ctx, key, &got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status.Phase != "" {
			t.Errorf("phase %q after create, want the create's status dropped", got.Status.Phase)
		}

		got.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseApproved
		if err := c.Status().Update(ctx, &got); err != nil {
			t.Fatalf("status update: %v", err)
		}
		if err := c.Get(ctx, key, &got); err != nil {
			t.Fatalf("Get: %v", err)
		}
		if got.Status.Phase != kubeviltrumitev1alpha1.UpgradePhaseApproved {
			t.Errorf("phase %q after a status update, want Approved", got.Status.Phase)
		}
	})
}

// TestEnvtestPolicyReconcile runs the reconciler against the real API server.
// The scan reads a real Deployment and a Helm release from the lister, and
// finds the Flux and Argo CD kinds not served, which is no error; the status
// goes through the real subresource; the plans autoplan creates, one with a
// chart and one without, pass the StackUpgrade schema. A second scan changes
// nothing.
func TestEnvtestPolicyReconcile(t *testing.T) {
	c := envtestClient(t)
	ns := envtestNamespace(t, c)
	if err := c.Create(context.Background(), rawDeployment("vault", ns, "hashicorp/vault:1.14.0")); err != nil {
		t.Fatalf("create Deployment: %v", err)
	}
	policy := &kubeviltrumitev1alpha1.CompatibilityPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "platform", Namespace: ns},
		Spec: kubeviltrumitev1alpha1.CompatibilityPolicySpec{
			WatchNamespaces: []string{ns},
			TrackedTools:    []string{"external-secrets", "vault"},
			RiskTolerance:   ai.RiskLow,
			// maxRisk comes from the CRD default, LOW.
			Autoplan: &kubeviltrumitev1alpha1.AutoplanConfig{Enabled: true, AutoApprove: true},
		},
	}
	if err := c.Create(context.Background(), policy); err != nil {
		t.Fatalf("create policy: %v", err)
	}
	r := policyReconcilerFor(t, c, map[string][]*release.Release{
		ns: {helmRelease("external-secrets", ns, "external-secrets", "1.0.0", "v1.0.0")},
	})

	wantTools := []kubeviltrumitev1alpha1.TrackedToolStatus{
		{Name: "external-secrets", Installed: true, InstalledVersion: "v1.0.0", Source: "helm", Namespace: ns,
			UpgradeAvailable: true, RecommendedVersion: "1.3.1", Risk: ai.RiskLow, Message: "upgrade available"},
		{Name: "vault", Installed: true, InstalledVersion: "1.14.0", Source: "raw", Namespace: ns,
			UpgradeAvailable: true, RecommendedVersion: "1.15.2", Risk: ai.RiskLow, Message: "upgrade available"},
	}
	wantPlans := map[string]kubeviltrumitev1alpha1.ToolUpgradeSpec{
		"auto-external-secrets-1.3.1": {
			Name: "external-secrets", CurrentVersion: "v1.0.0", TargetVersion: "1.3.1", Risk: ai.RiskLow,
			Source: "helm", Namespace: ns, ReleaseName: "external-secrets",
			Chart: &kubeviltrumitev1alpha1.ChartRef{Name: "external-secrets", Version: "1.3.1", Repository: "https://charts.external-secrets.io"},
		},
		"auto-vault-1.15.2": {
			Name: "vault", CurrentVersion: "1.14.0", TargetVersion: "1.15.2", Risk: ai.RiskLow, Source: "raw", Namespace: ns,
		},
	}
	planVersions := map[string]string{}
	for scan := 1; scan <= 2; scan++ {
		// Errors the scanners log, such as a failed Flux or Argo CD list.
		core, logged := observer.New(zapcore.ErrorLevel)
		ctx := ctrllog.IntoContext(context.Background(), zapr.NewLogger(zap.New(core)))
		res, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(policy)})
		if err != nil {
			t.Fatalf("scan %d: Reconcile: %v", scan, err)
		}
		for _, e := range logged.All() {
			t.Errorf("scan %d logged an error: %s %v", scan, e.Message, e.ContextMap())
		}
		if res != (ctrl.Result{RequeueAfter: 5 * time.Minute}) {
			t.Errorf("scan %d: result = %+v, want RequeueAfter 5m", scan, res)
		}

		var got kubeviltrumitev1alpha1.CompatibilityPolicy
		if err := c.Get(ctx, client.ObjectKeyFromObject(policy), &got); err != nil {
			t.Fatalf("Get policy: %v", err)
		}
		if got.Status.Mode != "focused" || got.Status.LastScanTime == nil || !reflect.DeepEqual(got.Status.Tools, wantTools) {
			t.Errorf("scan %d: status %+v, want focused, scanned, with tools %+v", scan, got.Status, wantTools)
		}

		plans := listUpgrades(t, c, client.InNamespace(ns))
		if len(plans) != len(wantPlans) {
			t.Fatalf("scan %d: plans %+v, want %d", scan, plans, len(wantPlans))
		}
		for _, plan := range plans {
			want, ok := wantPlans[plan.Name]
			if !ok {
				t.Errorf("scan %d: unexpected plan %s", scan, plan.Name)
				continue
			}
			if len(plan.Spec.Tools) != 1 || !reflect.DeepEqual(plan.Spec.Tools[0], want) || !plan.Spec.Approved {
				t.Errorf("scan %d: %s: spec %+v; want approved with %s", scan, plan.Name, plan.Spec, describeStep(want))
			}
			if scan == 1 {
				planVersions[plan.Name] = plan.ResourceVersion
			} else if plan.ResourceVersion != planVersions[plan.Name] {
				t.Errorf("the second scan changed %s: resourceVersion %s -> %s", plan.Name, planVersions[plan.Name], plan.ResourceVersion)
			}
		}
	}
}

// TestEnvtestStackUpgradeValidation creates plans from manifests, as kubectl
// apply sends them, and checks what the CRD schema rejects.
func TestEnvtestStackUpgradeValidation(t *testing.T) {
	c := envtestClient(t)
	ns := envtestNamespace(t, c)

	type obj = map[string]interface{}
	// tool is a plan step for a Helm release with overrides applied; a nil
	// value drops the field.
	tool := func(overrides obj) obj {
		step := obj{
			"name": "cert-manager", "currentVersion": "v1.20.4", "targetVersion": "1.21.0", "risk": "MEDIUM",
			"source": "fluxcd", "namespace": "cert-manager", "releaseName": "cert-manager",
			"chart":     obj{"name": "cert-manager", "version": "v1.21.0", "repository": "https://charts.jetstack.io"},
			"managedBy": obj{"kind": "HelmRelease", "namespace": "flux-system", "name": "cert-manager"},
		}
		for k, v := range overrides {
			if v == nil {
				delete(step, k)
			} else {
				step[k] = v
			}
		}
		return step
	}
	tests := []struct {
		name    string
		spec    interface{} // nil: no spec
		wantErr string      // part of the rejection; "" means accepted
	}{
		{name: "a plan as autoplan writes it", spec: obj{"tools": []interface{}{tool(nil)}, "approved": true}},
		{
			name: "raw install: no release, chart or managing object",
			spec: obj{"tools": []interface{}{tool(obj{"source": "raw", "releaseName": nil, "chart": nil, "managedBy": nil})}},
		},
		{name: "no spec", wantErr: "spec: Required value"},
		{name: "no tools", spec: obj{"tools": []interface{}{}}, wantErr: "spec.tools: Invalid value: 0: spec.tools in body should have at least 1 items"},
		{name: "source outside the enum", spec: obj{"tools": []interface{}{tool(obj{"source": "kubectl"})}}, wantErr: `spec.tools[0].source: Unsupported value: "kubectl"`},
		{name: "no source", spec: obj{"tools": []interface{}{tool(obj{"source": nil})}}, wantErr: "spec.tools[0].source: Required value"},
		{name: "no namespace", spec: obj{"tools": []interface{}{tool(obj{"namespace": nil})}}, wantErr: "spec.tools[0].namespace: Required value"},
		{name: "risk outside the enum", spec: obj{"tools": []interface{}{tool(obj{"risk": "medium"})}}, wantErr: `spec.tools[0].risk: Unsupported value: "medium"`},
		{name: "chart without a version", spec: obj{"tools": []interface{}{tool(obj{"chart": obj{"name": "cert-manager"}})}}, wantErr: "spec.tools[0].chart.version: Required value"},
		{
			name:    "managing object outside the kinds",
			spec:    obj{"tools": []interface{}{tool(obj{"managedBy": obj{"kind": "Kustomization", "namespace": "flux-system", "name": "apps"}})}},
			wantErr: `spec.tools[0].managedBy.kind: Unsupported value: "Kustomization"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plan := &unstructured.Unstructured{Object: obj{}}
			if tc.spec != nil {
				plan.Object["spec"] = tc.spec
			}
			plan.SetGroupVersionKind(kubeviltrumitev1alpha1.GroupVersion.WithKind("StackUpgrade"))
			plan.SetGenerateName("plan-")
			plan.SetNamespace(ns)

			err := c.Create(context.Background(), plan)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Errorf("rejected: %v", err)
			case tc.wantErr != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.wantErr)):
				t.Errorf("err = %v, want Invalid with %q", err, tc.wantErr)
			}
		})
	}
}

// TestEnvtestApprovedPlanImmutable checks the CRD rule that an approved plan
// cannot change: what runs is what was approved. Before the approval the plan
// may change; the approval itself is a change; the operator's status writes
// are not affected.
func TestEnvtestApprovedPlanImmutable(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	plan := &kubeviltrumitev1alpha1.StackUpgrade{
		ObjectMeta: metav1.ObjectMeta{Name: "plan", Namespace: envtestNamespace(t, c)},
		Spec: kubeviltrumitev1alpha1.StackUpgradeSpec{Tools: []kubeviltrumitev1alpha1.ToolUpgradeSpec{{
			Name: "vault", CurrentVersion: "1.14.0", TargetVersion: "1.20.4", Risk: ai.RiskLow,
			Source: "helm", Namespace: "vault", ReleaseName: "vault",
			Chart: &kubeviltrumitev1alpha1.ChartRef{Name: "vault", Version: "0.31.0", Repository: "https://helm.releases.hashicorp.com"},
		}}},
	}
	if err := c.Create(ctx, plan); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// The Go client omits approved: false; the CRD default stores it, so
	// kubectl's APPROVED column reads false rather than empty.
	stored := &unstructured.Unstructured{}
	stored.SetGroupVersionKind(kubeviltrumitev1alpha1.GroupVersion.WithKind("StackUpgrade"))
	if err := c.Get(ctx, client.ObjectKeyFromObject(plan), stored); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if approved, found, _ := unstructured.NestedBool(stored.Object, "spec", "approved"); !found || approved {
		t.Errorf("stored spec.approved = %t (found %t), want the default false", approved, found)
	}

	steps := []struct {
		name    string
		change  func(*kubeviltrumitev1alpha1.StackUpgrade)
		status  bool   // a status update instead of an update
		wantErr string // "" means accepted
	}{
		{name: "change the target before the approval", change: func(su *kubeviltrumitev1alpha1.StackUpgrade) {
			su.Spec.Tools[0].TargetVersion, su.Spec.Tools[0].Chart.Version = "2.0.4", "0.34.1"
		}},
		{name: "approve", change: func(su *kubeviltrumitev1alpha1.StackUpgrade) { su.Spec.Approved = true }},
		{name: "approve again", change: func(su *kubeviltrumitev1alpha1.StackUpgrade) { su.Spec.Approved = true }},
		{
			name:    "change the target after the approval",
			change:  func(su *kubeviltrumitev1alpha1.StackUpgrade) { su.Spec.Tools[0].TargetVersion = "1.20.4" },
			wantErr: "an approved plan cannot change",
		},
		{
			name:    "add a tool after the approval",
			change:  func(su *kubeviltrumitev1alpha1.StackUpgrade) { su.Spec.Tools = append(su.Spec.Tools, su.Spec.Tools[0]) },
			wantErr: "an approved plan cannot change",
		},
		{
			name:    "withdraw the approval",
			change:  func(su *kubeviltrumitev1alpha1.StackUpgrade) { su.Spec.Approved = false },
			wantErr: "an approved plan cannot change",
		},
		{
			name: "the operator moves the plan on",
			change: func(su *kubeviltrumitev1alpha1.StackUpgrade) {
				su.Status.Phase = kubeviltrumitev1alpha1.UpgradePhaseApproved
			},
			status: true,
		},
	}
	for _, step := range steps {
		var su kubeviltrumitev1alpha1.StackUpgrade
		if err := c.Get(ctx, client.ObjectKeyFromObject(plan), &su); err != nil {
			t.Fatalf("%s: Get: %v", step.name, err)
		}
		step.change(&su)
		var err error
		if step.status {
			err = c.Status().Update(ctx, &su)
		} else {
			err = c.Update(ctx, &su)
		}
		switch {
		case step.wantErr == "" && err != nil:
			t.Errorf("%s: rejected: %v", step.name, err)
		case step.wantErr != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), step.wantErr)):
			t.Errorf("%s: err = %v, want Invalid with %q", step.name, err, step.wantErr)
		}
	}

	var got kubeviltrumitev1alpha1.StackUpgrade
	if err := c.Get(ctx, client.ObjectKeyFromObject(plan), &got); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !got.Spec.Approved || got.Spec.Tools[0].TargetVersion != "2.0.4" || len(got.Spec.Tools) != 1 ||
		got.Status.Phase != kubeviltrumitev1alpha1.UpgradePhaseApproved {
		t.Errorf("plan %+v, phase %q; want approved for 2.0.4 only, Approved", got.Spec, got.Status.Phase)
	}
}
