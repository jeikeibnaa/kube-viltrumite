# ADR 0001: How the operator gets write access for Helm upgrades

**Status:** Proposed (night shift, 2026-12-19). The owner decides; nothing here is implemented.

## Context

An approved plain-Helm upgrade fails today with `secrets is forbidden` (found on kind in S27).
Helm must create, update and delete its release Secrets and every kind the chart renders, and
that set differs per chart. S29 made such plans end in a clear `Failed`; this decision unblocks
S29b and S30 (the kind e2e that proves approve -> upgraded).

Facts in the repo today:

- The operator's ClusterRole is read-mostly. The one wide grant is `secrets get;list`, so Helm
  can read release state (HANDOFF #15, narrowed in S45).
- The UI has no authentication until S37, and its approve endpoint patches `spec.approved`.
  Whoever can approve a plan can make the operator write to the cluster.
- A `StackUpgrade` records one release per tool. Istio is several releases (base, istiod,
  gateways).

## Options

### A. Broad ClusterRole for the operator

Grant create/update/patch/delete on `*` to the operator's ServiceAccount, or on a long list of
kinds.

- Simple; works for any chart; no new API field.
- The operator becomes close to cluster-admin. A bug, a malicious chart or an unauthenticated UI
  call (before S37) acts with that power. Contradicts the least-privilege goal of v0.8.0.
- A list of kinds is never complete, so charts with CRDs or webhooks still fail.

### B. Impersonate a per-plan ServiceAccount (Flux `serviceAccountName` style)

Add an optional `spec.serviceAccountName` (and namespace) to `StackUpgrade`. The executor builds
its Helm `rest.Config` with `Impersonate: system:serviceaccount:<ns>:<name>`. The operator itself
only needs the `impersonate` verb on `serviceaccounts`, which a namespaced Role can restrict to
the namespaces and names the admin allows.

- The admin chooses what an upgrade may touch, per tool or per plan. The operator stays
  read-mostly.
- Costs the user some RBAC to write. We ship an example ClusterRole/Role and document it.
- A plan without a ServiceAccount fails fast with a clear reason (for example `NoServiceAccount`)
  and never falls back to the operator's own rights.
- Needs: CRD field (and `make generate`), executor change, pre-flight check that the SA exists,
  autoplan/UI to carry the field (a policy-level default is the likely home).

### C. Operator creates its own per-plan ServiceAccount

The operator would have to hold the rights it hands out, so it is option A with extra steps.
Rejected.

## Recommendation

**B**, with a hard failure when no ServiceAccount is set. It matches the project's
"safety-first, two human gates" model: the first gate is what the admin lets the SA do, the
second is the click on Approve. A is faster to ship but undoes the least-privilege work and
leaves a wide hole open until S37.

If the owner wants to unblock S30 before B is built, the smaller step is: ship B's field and
executor change with the e2e creating an SA bound to a test-only ClusterRole in the kind cluster.
The shipped operator manifests stay unchanged.

## Also to decide

- **Istio and other multi-release tools.** A plan records one release per tool. Options: allow
  `releases[]` per tool (CRD change, one step per release, ordered), or document Istio as
  unsupported for auto-upgrade until S32's ordering exists. Recommendation: `releases[]`, built
  after B, because S32 needs ordered steps anyway.
- **Scope of the `impersonate` grant.** Cluster-wide `impersonate` on `serviceaccounts` is itself
  powerful. Recommendation: the install manifests grant none by default; the admin adds a Role per
  namespace they allow.

## Consequences if B is accepted

1. S29b becomes: CRD field + executor impersonation + pre-flight check + example RBAC + tests.
2. S30 (kind e2e) creates the SA and test RBAC itself.
3. S45's least-privilege item shrinks to the scanner's `secrets` read.
