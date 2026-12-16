# Architecture

cellcast answers two questions for a deploy pipeline that already exists:

1. **Where does this workload go?**
2. **What credential lets me deploy it there, right now, for as short a time as possible?**

It does not deploy anything. It does not propagate manifests, own a GitOps loop, or sit in the
data path of a running application. Every existing tool in this space (Open Cluster Management,
Karmada, Rancher Fleet) answers question 1 only once its control plane and propagation model have
been adopted. cellcast is a queryable oracle attached to a pipeline that already exists.

## Non-goals

Stated up front because the security argument depends on them:

- cellcast **never stores a credential**. Not encrypted, not in a vault, not in etcd.
- cellcast **never proxies traffic** to a managed cluster.
- cellcast **never retains a token** after returning it.
- cellcast **never propagates or applies** a manifest.

It holds trust configuration and mints on demand. If the hub process is compromised, the attacker
gains the ability to mint within the operator's policy ceiling. They do not gain a vault to drain.
That distinction is the security argument, and [the threat model](threat-model.md) states its limits
rather than asserting it holds.

## System shape

Three binaries, deployed in two places.

```
  CI / CD pipeline                       hub cluster
  (GitHub Actions,                 +---------------------------+
   Buildkite, ArgoCD)              |                           |
        |                          |   cellcast-hub            |
        |  1. OIDC workload        |   +-------------------+   |
        |     identity JWT         |   | HTTP API          |   |
        |  ----------------------> |   |  authn (OIDC)     |   |
        |                          |   |  policy filter    |   |
        |   cellcast (client CLI)  |   |  capacity score   |   |
        |                          |   |  token mint       |   |
        |  <---------------------- |   +-------------------+   |
        |  4. cell + short-lived   |   +-------------------+   |
        |     scoped token         |   | controllers       |   |
        |                          |   |  Cluster          |   |
        |                          |   |  PlacementPolicy  |   |
        |                          |   +-------------------+   |
        |                          |            |              |
        |                          |         etcd (CRDs)       |
        |                          +---------------------------+
        |                                  ^            ^
        |                       3. heartbeat|            |
        |  5. kubectl apply                 |            |
        |     using only that token         |            |
        v                                   |            |
  +------------------+  +------------------+|  +------------------+
  | spoke cell 01    |  | spoke cell 02    ||  | spoke cell 03    |
  | cellcast-agent --+--+ cellcast-agent --++--+ cellcast-agent   |
  +------------------+  +------------------+   +------------------+
```

| Binary | Runs in | Job |
| --- | --- | --- |
| `cellcast-hub` | the hub cluster | HTTP API, controllers, the only component that can mint |
| `cellcast-agent` | every registered spoke | reports capacity to the hub on a heartbeat, under its own projected ServiceAccount token |
| `cellcast` | the pipeline runner or an operator's laptop | client CLI |

## The placement path

One request, in order. Each step can reject, and the order is load-bearing.

1. **Authenticate.** The caller presents the workload identity JWT its CI platform already issues.
   The hub validates it against the issuer's JWKS. There is no shared secret anywhere in this
   chain.
2. **Filter by permission.** The authenticated claims resolve to a `PlacementPolicy`, which
   expresses the permitted cells as a label selector over the `Cluster` registry. No matching
   policy means rejection, never a fallback to "any cell". A policy that names a service account to
   mint as also drops each cell whose `TrustConfig` does not list it (ADR-016).
3. **Filter by eligibility.** From the permitted set, drop cells that are `DRAINING`, cells whose
   capacity is `Unknown`, and cells that are `DARK` unless the caller explicitly asked for dark.
   When the caller stated the CPU and memory each replica requests, also drop cells those replicas
   cannot fit in (ADR-017).
4. **Score.** Of the survivors, pick one: least-loaded by default, round-robin as an alternative,
   chosen by policy rather than by the caller. Ties break deterministically.
5. **Mint.** Request a short-lived credential scoped to the chosen cell and the workload's
   namespace boundary, with a TTL resolved from policy. Return it. Forget it.

Steps 2 and 3 are the filter phase; step 4 is the optimisation phase. Running them in the other
order is the bug that routes a dev pipeline into the least-loaded production cluster in another
region.

`--explain` renders steps 2 through 4 as a table so a surprising placement is legible without a
debug build. `--dry-run` runs 1 through 4 and stops before 5.

A refusal carries a machine-readable `reason` alongside its message, and the status code separates
refusals a caller must not retry from ones that may clear on their own. `NoPolicy`,
`DarkNotPermitted` and `ServiceAccountNotPermitted` are 403 and never become a yes. `Frozen` is 403 as
well: it lifts on its own, and the body says when, but until then the answer is no. `NoPermittedCells`
is 409, because retrying cannot fix a selector that matches nothing. `NoEligibleCells`,
`CapacityUnknown` and `InsufficientCapacity` are 503, because a draining cell comes back, an agent
starts reporting again and committed capacity is released. The client's fallback stance is built
on that split, so a client never has to match on prose to find it.

## Decision records

| # | Decision | Choice | Rejected |
| --- | --- | --- | --- |
| [ADR-001](#adr-001-the-registry-is-a-crd-not-a-database) | Registry storage | `Cluster` CRD in the hub cluster | Postgres, DynamoDB, Redis |
| [ADR-002](#adr-002-capacity-is-in-memory-with-a-staleness-guard) | Capacity storage | In-memory, TTL, rebuilt from heartbeats | Any durable store |
| [ADR-003](#adr-003-callers-authenticate-by-oidc-workload-identity-federation) | Caller identity | OIDC federation against the CI issuer's JWKS | Static bearer tokens, mTLS |
| [ADR-004](#adr-004-downstream-credentials-are-minted-never-stored) | Downstream credential | Kubernetes `TokenRequest`; a second provider such as AWS STS is planned, not built | Stored kubeconfigs |
| [ADR-005](#adr-005-placement-is-filter-then-score-and-policy-is-a-crd) | Placement shape | Filter by policy, then score; policy is a CRD | Scoring alone, policy in a config file |
| [ADR-006](#adr-006-cellcast-is-advisory-not-authoritative) | Failure stance | Advisory, cacheable, pipeline falls back | Hard dependency in the deploy path |
| [ADR-007](#adr-007-three-binaries-not-one) | Packaging | Three binaries: hub, agent, client | One binary with subcommands |
| [ADR-008](#adr-008-cluster-state-has-three-values-not-two) | Cluster state | `LIVE`, `DARK`, `DRAINING` | `LIVE` and `DARK` only |
| [ADR-009](#adr-009-an-agent-may-only-report-for-the-cell-that-names-it) | Reporter identity | Each `Cluster` names the issuer and subject allowed to report for it | Trusting any authenticated caller, or matching on the subject alone |
| [ADR-010](#adr-010-the-audit-trail-is-structured-stdout-and-cannot-be-levelled-off) | Audit trail | Structured JSON on stdout, unlevelled, plus a lossy Events view | A database, a bespoke sink, a retention policy of our own |
| [ADR-011](#adr-011-the-api-path-runs-n-replicas-and-only-the-controllers-elect) | High availability | Every replica answers placements; a lease covers only the reconcilers | Leader-only serving, an active-standby pair, sharing capacity between replicas |
| [ADR-012](#adr-012-a-workload-stays-where-it-was-placed-and-the-record-lives-in-the-api-server) | Stickiness | The last cell per policy and workload, kept in a `WorkloadPlacement` and preferred while it stays eligible | Per-replica memory, a caller naming its previous cell, asking the spokes |
| [ADR-013](#adr-013-the-api-graduates-to-v1beta1-and-v1alpha1-stays-served-with-the-same-schema) | API version | `v1beta1` served and stored; `v1alpha1` served beside it with the same schema, conversion `None` | A conversion webhook, going straight to `v1`, dropping `v1alpha1` at once |
| [ADR-014](#adr-014-a-replica-relays-each-capacity-report-to-the-others) | Capacity across replicas | The replica an agent reached relays each report it accepts to the others, with the agent's own token, and each checks it again | A connection per heartbeat, the agent reporting to every replica, capacity in the API server |
| [ADR-015](#adr-015-registry-writes-through-the-api-need-a-configured-admin) | Registry writes over HTTP | A hub-configured list of admin identities, issuer and subject, empty by default | Any authenticated caller, impersonating the caller to the API server, an admin policy CRD |
| [ADR-016](#adr-016-a-policy-chooses-the-identity-it-mints-as-from-a-list-the-cell-owns) | Minted identity | A policy may name a service account; the cell's `TrustConfig` lists which ones it may name, and an unlisted one is refused at placement | One account per cell for every policy, a `TrustConfig` per policy, the policy naming any account |
| [ADR-017](#adr-017-a-cell-the-workload-cannot-fit-is-refused-on-per-cell-sums) | Workload fit | An optional request per replica, checked against each cell's sums, with operator headroom defaulting to 0 | Per-node capacity in the report, a fit check folded into the score, a non-zero default headroom |
| [ADR-018](#adr-018-a-deploy-freeze-is-a-policy-window-and-a-refusal) | Deploy freezes | Absolute time windows on `PlacementPolicy`, refused as `Frozen` with the reason and the end | Draining every cell, a cron schedule, a hub-wide freeze flag |

---

### ADR-001: the registry is a CRD, not a database

**Context.** The cluster registry is the durable half of the system: endpoint, CA bundle, provider,
trust configuration reference, labels, state. It is written rarely and read on every placement.

**Decision.** A `Cluster` custom resource in cellcast's own hub cluster. `POST /api/v1/clusters`
and `GET /api/v1/clusters` are a thin layer over it, so both `kubectl` and the HTTP API are
first-class interfaces to the same object.

**Consequences.** Durability, RBAC, audit logging, admission control, watch semantics and optimistic
concurrency all come from the API server rather than from code written here. RBAC holds for
`kubectl` only: the HTTP write routes act as the hub's ServiceAccount, so they carry their own
authorization (ADR-015). Getting started is one
`helm install` with no StatefulSet, which is what makes the three-kind-cluster demo reproducible by
anyone who clones the repo. The cost is a hard dependency on running in a Kubernetes cluster, which
is acceptable: every deployment target this tool addresses is already Kubernetes.

**Rejected.** Postgres and DynamoDB add an operational dependency for data that is small, slowly
changing, and already has a perfectly good home. Redis was only ever a candidate for capacity, and
ADR-002 removes that need too.

---

### ADR-002: capacity is in-memory with a staleness guard

**Context.** Utilisation is the only high-write data in the system. It is also worthless the moment
it is stale, which means it never needs durability.

**Decision.** An in-memory index in the hub process, rebuilt from agent heartbeats on restart. Each
entry carries `observedAt`. Past a configurable staleness window (default 90 seconds, three
heartbeats) the cell is marked `Unknown`.

**Consequences.** No external store anywhere in the architecture. A hub restart costs one heartbeat
interval of blindness, during which affected cells are `Unknown` and therefore excluded rather than
mis-scored.

**The staleness guard is not optional, and this is why.** Naive least-loaded reads a missing capacity
entry as zero utilisation, and zero utilisation is the best possible score. Without the guard, the
first cluster to break badly enough that its agent stops reporting becomes the target for every
deploy in the estate. So:

- `Unknown` cells are excluded from scoring. They are never treated as empty.
- If every candidate is `Unknown`, placement fails closed with a distinct error rather than guessing.
- Staleness is a first-class metric with a documented alert.

**Implemented** as `internal/hub/capacity`, which knows nothing about Kubernetes, HTTP or policy: a
bounded map with an injectable clock, which is what makes the staleness guard testable without a
cluster. Four decisions in it are load-bearing:

- **Health is computed at read time, never written by the prune loop.** A stalled or crashed sweeper
  must not be able to leave a stale entry looking fresh, which is the failure mode that turns the
  guard into decoration.
- **Utilisation is the worst dimension, not the mean.** A cell at 95% memory and 10% CPU is not half
  loaded, it is nearly full. Averaging is how a scheduler keeps sending work to a cell that is one
  pod away from evicting things. A dimension with zero allocatable is skipped rather than counted as
  zero pressure, for the same reason.
- **Commitment is measured from pod requests, not usage.** The scheduler places on requests, so
  requests decide whether the next deploy fits. A cell can sit at 20% CPU usage and be completely
  unschedulable.
- **An invalid report is rejected, not clamped.** A clamped value produces a plausible utilisation
  that steers real deploys, and the agent that sent it never learns it is broken. A rejected report
  also leaves the previous good one in place, so a broken agent cannot blank out its cell.

A report is refused unless the cell is already a registered `Cluster`. That is the correctness rule
and it is also the bound on the index: without it an authenticated caller could fill hub memory with
heartbeats for names it invented.

---

### ADR-003: callers authenticate by OIDC workload identity federation

**Context.** An unauthenticated API that mints scoped cluster credentials is a privilege escalation
service, not a security tool. Something has to decide whether the caller is allowed to ask.

**Decision.** The caller presents the workload identity JWT its CI platform already issues. cellcast
validates the signature against the issuer's JWKS, enforces `iss` against an allowlist, binds `aud`
to this cellcast instance, checks `exp` and `nbf` with bounded clock skew, and extracts provider
specific claims behind an interface (GitHub Actions, Buildkite, more additive).

**Consequences.** No shared secret exists anywhere in the chain. Moving a CI credential to a better
hiding place does not solve the problem; removing it does. The cost is that cellcast is only as
trustworthy as the CI platform's issuer, which is a dependency stated plainly rather than hidden.

**Rejected.** Static bearer tokens reintroduce exactly the long-lived shared secret this project
exists to eliminate. mTLS is defensible but requires the adopter to run a certificate lifecycle for
ephemeral CI runners, which is a larger operational burden than the problem it replaces.

Pipelines authenticate; human callers are a separate design problem and are out of scope.

---

### ADR-004: downstream credentials are minted, never stored

**Context.** The credential returned to the pipeline is the thing that makes cellcast useful and the
thing that makes it dangerous.

**Decision.** cellcast holds trust configuration and mints on demand. Kubernetes `TokenRequest` is
the only implementation. AWS STS `AssumeRoleWithWebIdentity` sits behind the same trust-provider
interface, which was designed for both, and is [under
consideration](https://github.com/ethan-kane-ops/cellcast/blob/main/ROADMAP.md) rather than built.

TTL is policy, not a constant. It resolves from the target cell's `env` label: production short,
development longer, with a hard ceiling the operator sets. A caller may request a shorter TTL than
policy allows. A caller may never request a longer one.

**Consequences.** `TokenRequest` runs end to end on kind with no cloud account, which keeps the
demo reproducible. Shipping one provider first settles the broker semantics before a second
implementation calcifies them.

**Rejected.** Stored kubeconfigs handed to callers, in any form. A single global 15-minute TTL was
the original plan and is the wrong default in both directions at once: too long for production, too
short for a slow dev deploy.

#### As implemented

**The production default is 10 minutes, not the 5 this record originally specified.** The Kubernetes
`TokenRequest` API rejects any `expirationSeconds` below 600: *"may not specify a duration less than
10 minutes"*. Five minutes was never achievable. AWS STS has a 15-minute floor of its own, so the
constraint is not a Kubernetes quirk that a second provider would remove. A provider declares its
floor and the broker reasons about it.

The resolved bounds, narrowest layer last:

| Layer | Source | May widen? |
| --- | --- | --- |
| Built-in defaults | the cell's `env` label | n/a |
| Policy override | `PlacementPolicy.spec.tokenTTL` | yes, it is operator-authored |
| Hub ceiling | `--token-max-ttl` | never |

| `env` | Default | Max |
| --- | --- | --- |
| `prod`, `production` | 10m | 15m |
| `stage`, `staging` | 15m | 30m |
| `dev`, `development` | 30m | 60m |
| anything else, including unset | 10m | 15m |

An unlabelled cell gets the **tightest** bounds, not the loosest and not a middle value. The
realistic mistake is registering a production cell and forgetting the label, and that must not be
the thing that grants an hour of cluster access.

Two rules follow from the floor and they point in opposite directions. A *request* below the floor is
raised to it, because the operator's ceiling still holds. A *ceiling* below the floor is refused,
because minting a ten-minute credential under a five-minute policy would overrule the operator on the
one number they set to bound a compromise, in the direction that grants more access.

**The hub ceiling is the only ceiling that is certain to exist.** A Kubernetes API server applies no
maximum of its own unless `--service-account-max-token-expiration` was configured; a default cluster
will issue a token lasting years if asked for one. `--token-max-ttl` is therefore a load-bearing
control rather than defence in depth, and it is enforced against the token that came back as well as
the number that went out.

---

### ADR-005: placement is filter-then-score, and policy is a CRD

**Context.** "Least-loaded or round-robin" describes an optimisation step. On its own it is unsafe.

**Decision.** Two phases in a fixed order. Filter first: which cells is this caller permitted to
reach, and which are eligible right now. Score second, over the survivors only. Policy is a
`PlacementPolicy` custom resource that maps authenticated claims to a label selector over the
registry.

Scoring strategy is chosen by policy, not by the request. A caller must not be able to pick the
strategy that lands it in the cell it wants.

**Consequences.** This is the confused-deputy defence, and it is what gives the system an
authorization model rather than a scheduling heuristic. Deny by default: a caller with no matching
policy is rejected cleanly. Policy lives in Git, is reviewable in a pull request, and is auditable
through the API server, because policy that nobody can diff is policy that drifts.

**Implemented** as `internal/hub/placement`. Three filter stages run in a fixed order, and a cell is
recorded at the first one that refuses it:

| Stage | Refuses |
| --- | --- |
| `permission` | the cell is outside the caller's policy selector |
| `serviceaccount` | the policy names a service account the cell's `TrustConfig` does not list (ADR-016); runs only for such a policy |
| `state` | the cell is `DRAINING`, or `DARK` without a permitted dark-targeting request |
| `capacity` | the cell has never reported, or its report is stale and it is `Unknown` |
| `fit` | the request named resources and the replicas do not fit in the cell's free capacity (ADR-017) |

Permission is first so that a rejection can never disclose the state or utilisation of a cell the
caller may not reach. Every registered cell appears in the trace exactly once with its verdict, which
is what `--explain` renders.

**Overlapping policies resolve to the most specific.** A policy constraining `{repository,
environment}` beats one constraining `{repository}`, because that is what an operator writes when
they mean to carve an exception out of a general rule. Equal specificity is broken by name so the
answer is stable, and logged so the ambiguity is visible rather than silently resolved.

**Targeting a dark cell without permission is refused, not downgraded.** Silently turning a QA smoke
test into an ordinary placement lands it on a live cell, which is the opposite of what was asked for.

**Five distinguishable refusals**, because they call for different operator action and different
client behaviour: no matching policy, policy permits no registered cell, no permitted cell is
accepting, no permitted cell has usable capacity, and the requested resources fit in no permitted
cell. Collapsing them would make an authorization
refusal indistinguishable from a fleet-wide capacity blackout.

---

### ADR-006: cellcast is advisory, not authoritative

**Context.** cellcast introduces a new single point of failure into the deploy critical path. If the
hub is down and every pipeline blocks, the cure is worse than the disease, and this is the first
objection any platform team will raise.

**Decision.** The placement response is a recommendation with a stated confidence, not a command.
The client caches the last successful placement per workload with a TTL. The caller declares its
stance up front: `--on-unavailable=fail`, `--on-unavailable=last-known`, or
`--on-unavailable=<cell>`. There is no implicit fallback, because an implicit fallback is how a
deploy silently lands in the wrong cluster.

**Fail closed on authorization, fail open on optimisation.** These are different failures and must
be treated differently:

- Cannot determine whether the caller is permitted: **refuse**.
- Cannot determine which permitted cell is least loaded: **any permitted cell is fine**.

**Where that sits against ADR-002, which says an all-`Unknown` fleet fails closed.** The two are not
in conflict once the layer is named. The hub always refuses and returns a *distinguishable* error;
falling open is a client stance, declared per caller by `--on-unavailable`, never a hub default. So
partial capacity loss is handled inside the hub by scoring the cells that did report, and total
capacity loss is handed to the caller as `ErrCapacityUnknown` for its declared fallback to act on. A
hub that picked a cell for itself when it could not tell which was least loaded would be guessing
with someone else's production traffic.

**Token minting never falls back.** A cached placement is a cached decision, never a cached
credential. The client re-mints or fails.

**What that costs.** Minting runs through the hub, so a hub that cannot be reached cannot issue a
credential either. A fallback therefore returns a cell and nothing else. That serves two kinds of
pipeline: one that needs only the cell name (`--dry-run`, to pick a values file or a target it
already holds access to), and one that keeps a break-glass credential for this situation. A pipeline
with neither cannot deploy through a hub outage, and `--on-unavailable` will not change that.

**Which failures a stance may answer.** The classification lives in `internal/refusal`, imported by
both the hub and the client so the two cannot drift apart:

| Refusal | Status | May a stance answer it |
| --- | --- | --- |
| `NoPolicy`, `DarkNotPermitted`, `ServiceAccountNotPermitted`, `NoPermittedCells` | 403, 409 | No. Authorization. A flag must not be a way around policy |
| `Frozen` | 403 | No. An operator froze deploys under this policy, and a flag must not be a way around that either |
| `InvalidRequest` | 400 | No. A fallback would hide the typo and deploy anyway |
| `NoEligibleCells`, `CapacityUnknown` | 503 | Yes. The caller is permitted and the hub cannot rank |
| `InsufficientCapacity` | 503 | Yes. The caller is permitted, and the fit check is approximate (ADR-017) |
| `PlacementUnavailable` | 503 | Yes. The hub is up and cannot decide |
| `RateLimited` | 429 | Yes. The hub declined before evaluating any policy, and a stance never yields a credential |
| `MintUnavailable`, `MintFailed` | 503 | No. Minting never falls back |
| No response, a gateway's 502/503/504, or a proxy's 429 | any | Yes. Nothing was decided, so nothing was refused |

`PlacementUnavailable` and `MintUnavailable` were one code until this was implemented. They look
identical on the wire and call for opposite behaviour, which is the sort of thing that only shows up
when something downstream has to act on it.

**Stated confidence.** Every decision says where it came from and how much was known when it was
made. `source` is `hub`, `cache` or `pinned`. `confidence` is `high` when every permitted, eligible
cell reported fresh capacity and was ranked; `degraded` when at least one was excluded because its
capacity was stale or had never arrived; `stale` for a replayed decision; `none` for a pinned cell.
A drained or dark cell does not degrade a decision, because an operator excluded it deliberately.
Counting it would make the signal meaningless during any planned maintenance.

**Two details that are not obvious and matter more than the rest of the feature.** A fallback
deletes the kubeconfig at the target path, because a credential left by an earlier run is a live
credential for whichever cell *that* run chose, and the next step would use it without anyone having
selected where the deploy landed. And a fallback never writes the cache, or an entry would keep
renewing its own lifetime and a decision could outlive its TTL for as long as the outage lasted.

---

### ADR-007: three binaries, not one

**Context.** The system has three deployables with different runtimes, different distribution
channels, and different privilege levels.

**Decision.** `cmd/cellcast-hub`, `cmd/cellcast-agent`, `cmd/cellcast`.

**Consequences.** This is a threat-model argument, not tidiness. The agent runs in every registered
spoke, which is the largest attack surface in the system by count, and it must not link the broker's
minting code. Separate binaries make that a compile-time guarantee rather than a code review
convention. It also keeps the client small enough to ship as an archive a pipeline can fetch and
unpack, without dragging controller-runtime along.

**Rejected.** One binary with `serve` and `agent` subcommands. Simpler to build, but it puts the
minting code on every spoke in the estate.

---

### ADR-008: cluster state has three values, not two

**Context.** `LIVE` and `DARK` do not cover the most common real reason a cell must stop receiving
deploys: it is being upgraded.

**Decision.** A three-value state on the `Cluster` resource.

| State | Receives new placements | Serves production traffic |
| --- | --- | --- |
| `LIVE` | yes | yes |
| `DARK` | only when explicitly requested by a dark-targeting caller | no |
| `DRAINING` | no | yes |

**Consequences.** `DRAINING` is what makes cellcast useful during a cluster upgrade window: existing
workloads keep serving, new deploys route elsewhere automatically, and nobody edits a pipeline.
Transitioning a cell to `DRAINING` must not fail placements already issued. Because state lives on
the CRD, `kubectl patch` is a legitimate operator interface and every transition is visible in the
API server audit log.

**Implemented.** The semantics above live on the `ClusterState` type itself (`AcceptsPlacement`,
`ServesProductionTraffic`) rather than in the hub, so a consumer outside this repository reads the
rules from the API types instead of keeping a second copy of the table to drift from. The `ClusterReconciler` publishes the hub's view as
`status.conditions[AcceptingPlacements]` and `status.stateSince`, so "why is nothing landing here"
and "how long has this been draining" are both answered by `kubectl get cluster`.

**`DRAINING` refuses an explicitly dark-targeted request too.** A cell in the middle of an upgrade is
not a safe target for a smoke test either, so `DRAINING` is not a synonym for "dark to everyone
except QA".

**Nothing has to be done to protect placements already issued.** A placement is an advisory decision
returned to the caller (ADR-006). The hub does remember where each workload was placed (ADR-012), but
that record is a preference for the next decision rather than a claim on the cell: draining a cell
sends each workload's next deploy elsewhere and invalidates nothing already issued. There is no
in-flight record for a state change to invalidate, which is why the guarantee is structural rather
than a piece of transition-handling code.

---

### ADR-009: an agent may only report for the cell that names it

**Context.** Capacity steers every placement, so whoever can write it can steer deploys. The ingest
path authenticated the caller from the start, but authentication alone does not separate cells:
every agent in the fleet holds a valid token, so any of them could report for any registered cell.

**Decision.** `Cluster.spec.reporter` names an `issuer` and a `subject`. A capacity report is
accepted only when the authenticated caller matches both, compared literally. The agent presents a
projected ServiceAccount token carrying cellcast's audience, verified through the same OIDC path as
a CI caller's token, so the hub has one authentication path rather than two.

**Consequences.** The subject alone would not have worked. Every cell runs the agent under the same
ServiceAccount, so `sub` is the identical string fleet-wide and matching on it would have bound
nothing. The issuer is what separates one cell from another, which makes a distinct service account
issuer URL per spoke a real prerequisite rather than a detail: EKS, GKE and AKS each give a cluster
its own, while a stock kubeadm or kind cluster issues as
`https://kubernetes.default.svc.cluster.local` and every one of them collides. Two clusters claiming
one issuer URL do not share a key set, so such a fleet fails as a rejected agent rather than as an
accepted impostor, but it does fail, and the fix is `--service-account-issuer` per cluster.

**An unset `spec.reporter` refuses everything.** A cell that names no reporter accepts no reports, so
it stays `Unknown` and drops out of scoring. That is the same place the staleness guard puts a cell
whose agent has died, which is a state the hub detects and an operator can see. Reading the absent
field as "anyone may report" would be the wildcard that made the field decorative.

**Rejected.** Trusting any authenticated caller, which is what the ingest path did before and what
docs/threat-model.md T-07 recorded as open. Also rejected: a shared secret per fleet, which makes
every cell a place to steal it from, and mutual TLS, which puts a private key and a rotation problem
in every spoke to answer a question the cluster's own token service already answers.

---

### ADR-010: the audit trail is structured stdout, and cannot be levelled off

**Context.** A credential broker with no audit trail is unadoptable. The first question in any
security review is "show me every token this thing has ever minted, and who asked for it", and there
has to be an answer that does not involve a debug build. The second question, which reviews ask less
often and operators ask constantly, is why a deploy was refused.

**Decision.** One structured JSON record per placement decision and per mint, written to stdout, and
the same events published a second time as Kubernetes Events on the `Cluster` they concern.
Refusals are recorded with the same fields as successes, including the candidate table naming every
registered cell and the filter stage that rejected it. `docs/audit.md` holds the record shape and a
worked example.

**Stdout and nothing else.** Records land in whatever log pipeline the adopter already runs, so
retention, access control and immutability stay where those decisions already live. A database would
mean cellcast owning a retention policy, a schema migration and a second failure mode in the deploy
critical path, in exchange for nothing an adopter's log pipeline does not already do better.

**The trail is not levelled by `--log-level`.** It is written through its own handler that admits
everything it is given, so `--log-level=error` still produces a complete trail. Sharing a handler
with the ordinary log would make the audit trail switchable by a flag nobody thinks of as a security
control, and a security log a verbosity flag can silence is not a security log.

**No record can hold a token.** The record type has no field that could carry credential material.
The closest is `token_sha256`, a digest of the whole token, which correlates a leaked token to the
record that issued it and cannot reconstruct it. A prefix would correlate too and is forbidden: a
JWT's leading bytes are its header and the segment boundaries move, so a prefix is not a fixed
amount of the secret. The invariant is held by a test that classifies every field on the record and
fails on any new one, rather than by a rule in this document (docs/threat-model.md T-05).

**Placement and mint are separate records, tied by `request_id`.** Either happens without the other:
a dry run places and never mints, and a mint fails against a cell that placement legitimately chose.
Collapsing them would make "every token issued" a query over records that mostly are not tokens.

**The Events view is lossy by design.** Kubernetes aggregates and spam-filters events, so a busy
hub will have some collapsed or dropped. Making that view complete would mean an API server write per
deploy across the estate, in the critical path. The JSON trail is authoritative; the Events exist so
an operator already looking at a cell can see who has been deploying to it.

**The Prometheus counters ride the same record.** Every fact a placement or mint metric needs is
already on an audit.Record, so the metrics view is a second `Notifier` rather than a second pass over
the placement handler. One instrumentation point cannot disagree with itself, so a refusal that is
audited is also counted (docs/metrics.md).

**Rejected.** A database or any bespoke sink, for the reasons above. Also rejected: auditing only
successes, which produces a log that cannot answer a refused pipeline's question; and emitting one
combined record per request, which conflates a decision with a credential.

---

### ADR-011: the API path runs N replicas, and only the controllers elect

**Status:** accepted, amended by ADR-014

**Context.** cellcast is in the deploy critical path, so a single replica is a single point of
failure for every deploy in the estate. But the hub is two programs in one process. The API answers
placements and mints credentials; the controllers write `Cluster` status and emit Events. Running N
of the first is the point of the exercise. Running N of the second means three replicas fighting
over the same status subresource and emitting every event three times.

**Decision.** Every replica serves the API. A lease covers the controllers only.

This works because of ADR-002 and ADR-005 together: placement reads the informer cache, which every
replica keeps synced whether or not it holds the lease, and the capacity index that ranks the
survivors is per-replica and rebuilt from heartbeats, each of which reaches every replica
(ADR-014). A follower therefore answers a placement exactly as well as the leader does. Nothing in
the decision path writes. The one write a placement
causes comes after the decision and the mint, is made by whichever replica served it, and costs the
placement nothing if it fails (ADR-012).

Three consequences follow, and each one needed code:

**Replicas can briefly disagree about capacity, and that is acceptable.** An agent's reports all
reach the replica its connection landed on, which relays each one to the others (ADR-014). While a
relay is in flight, or after one is lost, two replicas asked the same question can pick different
cells. Placement is advisory (ADR-006), so a marginally worse cell is a worse cell, not a wrong one.
What is *not* acceptable is a replica with no capacity at all, which is the next point.

**A replica must be warm before it is ready.** A newly started replica has an empty capacity index.
Every cell is `Unknown`, so it excludes the entire fleet and refuses every placement it is handed.
Readiness therefore waits until the index holds a fresh report for every cell that is expected to
report: every registered `Cluster` that names a reporter and is not `DRAINING`.

That wait has to be bounded, and the reason is a cycle. Agents heartbeat through the Service; a
Service routes only to ready pods; so a fleet whose hub replicas all restarted at once is waiting
for reports that nothing can deliver. A replica that starts beside others already serving never
meets the cycle, because they relay reports to it before it is ready (ADR-014). Past
`--warmup-timeout` a replica goes ready anyway, says so
in the log, and names the cells it never heard from. It keeps refusing placements until it is warm,
with `PlacementUnavailable` rather than `CapacityUnknown`, because the two resolve differently: the
first is a property of the replica the caller reached and clears itself.

Warmth latches. Capacity going stale later is the placement engine's problem and it already has an
answer. If warmth could fall back, readiness would follow it, and one bad minute across the fleet
would pull every replica out of the Service at once.

**Shutdown waits before it closes.** Kubernetes removes a pod from Service endpoints
asynchronously, and it sends `SIGTERM` at the same moment it begins. A process that closes its
listener on the signal refuses everything routed to it while that removal propagates. So the hub
goes unready, keeps serving for `--drain-delay`, and only then drains in-flight requests within
`--shutdown-timeout`. The two together are sized to fit inside the default
`terminationGracePeriodSeconds`, because a drain the kubelet interrupts with `SIGKILL` is not a
drain.

**Rejected: leader-only serving.** One replica answering and the others idle is an active-standby
pair with extra steps. It converts every lease handover into an API outage and wastes the property
that makes this service easy to scale, which is that deciding does not write.

**Rejected: sharing the capacity index between replicas.** Gossip or a shared cache would make
replicas agree. It would also give the hub a distributed system to be wrong about, in exchange for
agreement on a number that is advisory and stale by construction. ADR-002 already decided that
capacity does not warrant durability. It does not warrant consensus either. The relay in ADR-014 is
not this: nothing is shared and nothing is agreed, and each replica builds its own index from
reports it verified itself.

**Consequence.** Losing the lease stops the process, so whichever half fails takes the other down
and a partial failure surfaces as a restart. Under an API server partition
only the leader exits; followers stay in their acquisition loop and keep serving from cache. The
restarted replica cannot sync, so it stays unready and out of the Service until the partition
clears.

---

### ADR-012: a workload stays where it was placed, and the record lives in the API server

**Status:** accepted

**Context.** Every placement used to be decided afresh. Two deploys of one service ten minutes apart
could land in different cells because utilisation shifted between them, and nothing would prevent it
or mention it: one service running in two cells with nobody having decided that. It is the first
question anyone running multi-cluster deploys in anger asks.

**Decision.** The hub remembers the cell each workload was last placed in, per policy, and the next
placement prefers that cell while it stays permitted, eligible and reporting capacity.
`PlacementPolicy.spec.stickiness.mode` declares it: `Preferred` by default, `None` for workloads
meant to spread. The record is a `WorkloadPlacement` object in the hub's namespace.

**Where the record lives is the real decision.** Capacity is held in process memory because it is
written constantly and worthless once stale (ADR-002). A placement record is the opposite: written
rarely, and worthless if it does not survive a restart, because a rolling update of the hub is
exactly when a fleet of pipelines is deploying through it. So it lives where everything else durable
here lives. Every replica reads it from the same informer cache it reads policy from, so any replica
can keep a workload that another one placed.

Four rules stop it becoming a second placement engine:

- **Memory chooses among the admitted and readmits nothing.** It runs in place of the score, after
  the filter, over the same survivors. A remembered cell that is draining, has left the policy's
  selector or has stopped reporting is passed over, and the workload is placed afresh and remembered
  where it lands. Memory can steer between cells the caller could have been given anyway, and never
  past the filter (ADR-005).
- **Only a minted placement is remembered.** The write happens after the mint, so a cell that could
  not issue a credential is not where a workload is kept. A dry run writes nothing, so `--dry-run`
  and `cellcast policy test` change nothing and a debugging session cannot pin a workload.
- **A dark placement is neither read nor written.** A smoke test on a dark cell would otherwise make
  the next real deploy forget where the workload lives, because the dark cell is never eligible for
  it.
- **A busy cell keeps its workloads.** Moving a service because its cell got busier is the silent
  split this exists to prevent. Moving workloads off a cell is what `DRAINING` is for (ADR-008).

**Consequences.** Deciding still does not write, so ADR-011 holds for the decision path. Handing out
a placement now does: at most one object per workload per policy, rewritten at most once an hour when
nothing changed. A write that fails never fails the placement, and its whole cost is that the next
placement of that workload is decided afresh. That is ADR-006's fail open on optimisation.

Two replicas placing the same new workload in the same second can choose different cells, since
replicas already disagree about capacity (ADR-011). The record ends up naming one of them, and the
next deploy goes there.

The records are bounded, because a workload name is the caller's own string. There is one per
policy and workload; `--stickiness-max-per-policy` caps a policy's total, past which new workloads
are placed and not remembered; a record not placed for `--stickiness-expire-after` (90 days by
default) reads as absent and the leader deletes it. Each record is owned by its policy, so deleting
the policy deletes what was remembered under it.

An operator may edit a record's `cell` to move a workload on its next deploy, or delete the record to
have the next placement decide afresh. The edited cell still has to pass the filter.

**Rejected: per-replica memory.** It forgets on every restart and disagrees across replicas, which is
losing stickiness exactly when it matters.

**Rejected: the caller naming its previous cell.** A request field for a preferred cell is the
steering ADR-005 exists to prevent, and a CI runner's cache rarely outlives the job anyway.

**Rejected: asking the spokes where a workload runs.** The agent would have to read every
namespace's workloads in every cell and rely on a labelling convention nobody has adopted. That
widens the largest attack surface in the system (ADR-007) to answer a question the hub can answer
from its own decisions.

### ADR-013: the API graduates to v1beta1, and v1alpha1 stays served with the same schema

**Status:** accepted

**Context.** Every resource was `v1alpha1`, which tells a reader the schema may change without
notice, and nothing tested an upgrade: the chart install test starts from an empty cluster. An
adopter's second install is an upgrade, and it is where a renamed field, a changed default or a CRD
the chart cannot patch in place shows up.

**Decision.** Every resource is served at `v1beta1`, which is also the storage version, and the hub
reads and writes only `v1beta1`. `v1alpha1` stays served with an identical schema and a deprecation
warning, so manifests and GitOps repositories written against it keep applying. The API server
converts between the two with strategy `None`.

**`None` is sound only while the schemas match.** It converts by rewriting `apiVersion`, then prunes
whatever the requested version does not declare. A field present in `v1beta1` and absent from
`v1alpha1` would vanish from every object a `v1alpha1` client reads, and be lost when that client
wrote the object back, with no validation error to say so. So `api/v1alpha1` mirrors `api/v1beta1`
field for field, and `TestServedVersionsShareOneSchema` fails the gate when a schema, a subresource
or a printer column differs. A field that has to differ needs a conversion webhook, and that is a new
decision with its own record.

**Removing the old version has a procedure.** Objects written before the upgrade stay stored at
`v1alpha1` until something rewrites them, and each CRD's `status.storedVersions` records that. A
release that stops serving `v1alpha1` needs every object rewritten and `v1alpha1` trimmed from
`storedVersions` first, or the objects still stored at it stop decoding. [Upgrading](upgrading.md)
gives the commands.

**Consequences.** An upgrade touches no object. The chart templates its CRDs (Deployment, below), so
`helm upgrade` moves the storage version in place, and replicas from the previous release keep
working through the rolling update because `v1alpha1` is still served. Until `v1alpha1` is removed,
every schema change is made in both packages, and the test catches the one that was forgotten.

`just verify-upgrade` installs the newest release from GHCR, builds a fleet on it at `v1alpha1`,
upgrades to the current tree with the same values, and checks that every object keeps its UID and
every field and that placement answers the same before and after. It then runs the migration and
removes `v1alpha1` from the live cluster, which fails if any object was left behind.

**Rejected: a conversion webhook now.** Nothing differs between the versions, so it would convert
nothing, and it is a server the API server calls on every read and write of every cellcast object.
While it is down nobody can read or edit a `Cluster`, including to drain a cell during the incident
that took it down.

**Rejected: going straight to `v1`.** `v1` promises the schema will not change incompatibly, and the
second trust provider and federation to spokes on the roadmap both add to `TrustConfig`. `v1beta1`
makes the narrower promise: the shape is settled and upgrades are tested.

**Rejected: dropping `v1alpha1` in the same release.** Every manifest in every adopter's repository
names it, and every existing object is stored at it. Removing it now would fail every `kubectl apply`
of an existing manifest.

### ADR-014: a replica relays each capacity report to the others

**Status:** accepted. Amends ADR-011.

**Context.** ADR-011 assumed each heartbeat lands on whichever replica the load balancer chose. It
lands on the same one every time. An agent keeps one connection open, a Kubernetes Service balances
connections rather than requests, and a heartbeat every 30 seconds keeps that connection from ever
going idle. With the chart's three replicas, two never hear from a given cell. They refuse every
placement that needs it with `CapacityUnknown`, or rank the fleet on the cells whose agents happen
to be connected to them. A replica rolled in during an update is unready, so no connection reaches
it at all.

**Decision.** A replica that accepts a capacity report from an agent relays it to every other
replica, found by looking up a headless Service that publishes unready pods (`--peers`). The relay
carries the body and the `Authorization` header the agent sent, plus a header marking it relayed.
The receiving replica authenticates the token and checks `spec.reporter` exactly as it would for
the agent (ADR-009), stores the report by its own clock, and relays it no further.

**Each replica still decides for itself.** A relayed report is the agent's report delivered by
another route, not one replica vouching for it to another. The relay header grants nothing: it stops
a report travelling further, so a caller that sets it only stops its own report there. A replica can
relay nothing the agent's token would not have had accepted directly, and every index is still built
only from reports its own replica verified.

**Unready replicas are included on purpose.** A starting replica cannot go ready until it holds
capacity for the fleet, and a Service routes nothing to it until it is ready (ADR-011). Relays reach
it through the headless Service regardless, so a replica rolled in beside others that are serving
warms within a heartbeat rather than at `--warmup-timeout`.

**Consequences.** Every accepted report costs each other replica the work it cost the first: a token
verification against a cached key set and a read from the informer cache. A refused report is not
relayed. Relaying is fire and forget, bounded by a timeout well inside the heartbeat interval; the
agent's next report is the retry, and a staleness window is three heartbeats, so one lost relay
changes nothing. A peer that keeps failing is logged when it starts and when it recovers, and shows
up as `CellcastCapacityStale` or `CellcastReplicaCannotPlace` firing for that replica alone.
`just verify-upgrade` places through each of the chart's three replicas after an upgrade, which only
the relay makes possible, since the agent reports to one of them.

The agent's token now crosses the pod network between replicas as well as from the ingress to the
first one. The relay dials the looked-up pod address directly, through no proxy and following no
redirect, and never logs a header. An intercepted token grants what the agent's own does, reporting
capacity for one cell until it expires ([threat model](threat-model.md) T-05 and T-07).

The chart creates the headless Service, passes it to `--peers`, and, when its NetworkPolicy is on,
admits the hub's pods to each other on the API port. A hub run without `--peers` relays nothing,
which is right for one replica.

**Rejected: a new connection per heartbeat.** Reports would spread at random, but a replica would
hear a given cell once every N heartbeats on average, against a staleness window of three. With
three replicas, a replica misses all three reports in a window about 30% of the time, and cells
would flap in and out of `Unknown`.

**Rejected: the agent reporting to every replica.** The agent would have to resolve the hub's pods,
which a spoke reaching the hub through an ingress or a load balancer cannot. That is the normal
topology.

**Rejected: capacity in the API server.** Every replica would read the same numbers from its
informer cache, at the price of writing every heartbeat of every cell to etcd. ADR-002 declined that
for data that is worthless within minutes.

### ADR-015: registry writes through the API need a configured admin

**Status:** accepted.

**Context.** `POST /api/v1/clusters` and `PATCH /api/v1/clusters/{name}/state` write the registry
with the hub's own ServiceAccount, which the chart grants `create` and `patch` on
`clusters.cellcast.io`. The API server's RBAC therefore sees the hub and never the caller. With
authentication as the only check, any identity a trusted issuer vouches for could register a cell
with attractive labels and draw real deploys and their credentials to it, or drain a cell that is
serving (threat model T-04). With the GitHub issuer trusted, that is any workflow that asks for the
hub's audience.

**Decision.** The hub takes a list of registry admins, each an issuer and a subject
(`--registry-admin issuer=subject`, repeatable; `hub.registryAdmins` in the chart). Both routes
check the caller against it before reading the body and refuse anyone else with 403. The list is
empty by default, so a hub authorizes nobody to write the registry over HTTP until an operator says
who may, the same fail-closed default as the authenticator. Both halves are compared literally, as
a cell's reporter identity is (ADR-009): a subject alone would let any trusted issuer mint a token
naming it. Read routes are unchanged.

Every refusal and every successful write is an audit record (`register`, `state-change`) carrying
the caller's identity. The API server's audit log names the hub's ServiceAccount for these writes,
so the hub's trail is the only record of who asked.

**Consequences.** Registering with `kubectl apply`, which is what `cellcast cell add` prints, needs
no entry: RBAC in the hub cluster governs it as before. A pipeline that drains a cell during an
upgrade window needs its subject on the list, which is a hub restart to change. That cost is
acceptable for a list that names a handful of operator pipelines and changes rarely.

**Rejected: impersonating the caller to the API server.** The hub would need `impersonate` on users,
a wider grant than the one it holds, and every caller's issuer and subject would need a mapping to
a Kubernetes user and RoleBindings in the hub cluster. That is a second identity system to keep in
step with the first.

**Rejected: an admin policy CRD.** A resource the hub reads could be changed without a restart, and
anyone with `create` on it could grant themselves registration. That moves the question to RBAC on
a new kind without answering it, and adds a controller for a list that rarely changes. If the list
needs to change without a restart, a CRD is the path, with `create` on it documented as T-04
equivalent.

**Rejected: matching on claims, as a `PlacementPolicy` does.** Claim matching is built for the
many pipelines that deploy. The few that administer the fleet are named individually, and an exact
subject leaves nothing to get wrong in a selector.

### ADR-016: a policy chooses the identity it mints as, from a list the cell owns

**Status:** accepted. Amends ADR-004.

**Context.** `trustConfigRef` sits on the `Cluster`, and a `TrustConfig` names one service account.
Every pipeline placed on a cell therefore received a token for the same account, whichever policy
admitted it. A policy could narrow *where* a caller lands and had no say in *what* the caller could
do on arrival. Two teams sharing a cell either shared one account's RBAC, the union of what both
needed, or could not share the cell.

**Decision.** Two fields, owned by two different people.

- `TrustConfig.spec.kubernetes.allowedServiceAccounts` lists the further accounts, by namespace and
  name, that a policy may mint as in the cells using that `TrustConfig`. The cell's owner writes it.
  `serviceAccountName` stays the default and is always permitted.
- `PlacementPolicy.spec.mintAs.serviceAccount` names the account a policy mints as. The policy author
  writes it, and can only choose from what each cell lists.

A policy that names no account reads no `TrustConfig` during placement and mints as each cell's
default, exactly as before. For a policy that does name one, placement adds a `serviceaccount`
filter stage after `permission`: a permitted cell whose `TrustConfig` is missing, mints no service
accounts, or does not list the account is refused there and never scored. When that leaves no cell,
the refusal is `ServiceAccountNotPermitted`, 403, on the authorization side of the ADR-006 line. A
cell that lists the account but is draining or stale still yields the retryable refusal, because it
will take the placement again without anyone editing anything.

The decision carries the account to the broker, as it carries the TTL bounds, so the mint uses the
policy that authorised the placement rather than one looked up again. The Kubernetes provider checks
the allow-list again before it contacts the spoke. That second check is the one that decides: it
catches a `TrustConfig` edited between decision and mint, and it does not depend on the hub's spoke
RBAC, which may well permit more. The audit record's `namespace` and `service_account` are the
account the token was actually issued for.

The policy reports a `ServiceAccountPermitted` condition, present only when it names an account,
listing each matched cell that cannot mint it and why. The controller watches `TrustConfig`s for
this, so editing an allow-list updates every policy in the namespace. Like `Ready`, it is reporting:
placement never reads it.

**Consequences.** The spoke credential behind each `TrustConfig` must now be able to mint for every
listed account, so its `create` on `serviceaccounts/token` covers several names rather than one. A
compromised hub can mint any listed account in any cell, which is a larger set than before
([threat model](threat-model.md) T-08). It is the set the cell's owner wrote down, and nothing a
policy author can extend. `just verify-mint` proves on a real cluster that two policies on one cell
receive tokens with different permissions, and that an account which exists, carries RBAC and is
mintable by the hub is still refused when it is not listed.

The `--explain` reason for a refused cell names neither the account nor the `TrustConfig`, because a
`PlacementPolicy` is not the caller's to read. The condition and the hub log carry both.

**Rejected: the policy naming any account.** The policy author would then decide what identity a
cell hands out, and the cell's owner would have no say short of RBAC on the hub's own credential.
That makes the spoke RBAC the only control, and it is the one cellcast cannot see.

**Rejected: a `TrustConfig` per policy.** `trustConfigRef` is on the `Cluster`, so this needs either
a cell registered once per policy, which multiplies capacity reporting and placement candidates, or
a second reference keyed on the policy, which is the allow-list with worse ergonomics.

**Rejected: falling back to the default account when a cell does not list the requested one.** The
caller would receive a credential with different permissions from the one its policy describes,
which is the failure this record exists to stop, reached silently.

### ADR-017: a cell the workload cannot fit is refused, on per-cell sums

**Status:** accepted. Extends ADR-005.

**Context.** `LeastLoaded` ranks cells by the share of allocatable already committed. It does not
know how big the workload is, so a small cell at 40% beats a large one at 60% even when the deploy
needs more than the small cell has left. The pods then sit `Pending` in a cell the hub chose.

**Decision.** A placement request may carry the CPU and memory each replica requests, in the
quantities a pod spec uses, and a replica count. A filter stage, `fit`, runs after
`capacity` and refuses a cell when, on any dimension the request names, committed plus replicas
times the request exceeds allocatable less a headroom percentage. Headroom is a hub setting,
`--fit-headroom-percent`, defaulting to 0. A request that names no resources skips the stage, so
every existing caller is placed as before.

**The check is necessary, not sufficient.** The agent reports per-cell sums (ADR-002), so the hub
cannot see that free capacity is split across nodes each too small for one replica. A cell that
passes may still fail to schedule. A cell that fails cannot take the replicas under any arrangement,
because the sum of free capacity is an upper bound on what any node can offer. Taints, affinity and
extended resources are out of scope for the same reason: they are per-node questions.

**Headroom defaults to 0 so that a refusal is a fact.** At 0 every `fit` refusal is a cell the
workload cannot fit. A non-zero default would trade that for a guess about fragmentation the hub
cannot measure, and the cost of a wrong guess is a refused deploy, which is worse than a pending pod
the scheduler explains. An operator who knows their node sizes can buy a margin.

**Fit refusals are their own outcome.** A cell refused on fit reported fresh capacity, so it does
not degrade a decision's `confidence`. When every eligible cell is refused on fit the refusal is
`InsufficientCapacity`, distinct from `CapacityUnknown`; if any eligible cell was `Unknown`, the
answer stays `CapacityUnknown`, because the hub cannot claim the workload fits nowhere when it could
not see one of the cells. A declared fallback stance may answer `InsufficientCapacity` (ADR-006):
the caller is permitted, and a stance that lands on a full cell costs pending pods, never an
unauthorised cell.

**The client parses nothing.** Quantities travel as strings and the hub validates them, so the
client links no quantity parser. The hub bounds a quantity's exponent before parsing it, because
`resource.ParseQuantity` and comparisons on its result take seconds of CPU for an exponent in the
millions.

**Rejected: per-node capacity in the report.** It would answer the sufficiency question for CPU and
memory, and still not for taints, affinity or topology spread, which only the spoke's scheduler can
evaluate. It would multiply the report by the node count and put node names on the hub for little
gain over what the scheduler reports on its own.

**Rejected: folding fit into the score.** A cell that cannot take the workload is not a worse
choice, it is not a choice. Scoring it would still return it when it is the only permitted cell.

### ADR-018: a deploy freeze is a policy window, and a refusal

**Status:** accepted

**Context.** Platform teams stop deploys over a release, a holiday or an incident. The only lever was
draining cells, which stops every policy at once, says nothing about why, and has to be undone by
hand at the right moment.

**Decision.** `PlacementPolicy.spec.freezeWindows` lists windows, each an absolute `start`, an `end`
and a `reason`. While one is in force every placement under that policy is refused with `Frozen`,
including a dark-targeted one. The refusal carries the window's reason and the time the freeze
lifts, and so does the audit record. The policy's `Frozen` condition reports the same, and the
controller requeues at the next window edge so the condition moves without an edit.

**`Frozen` is on the closed side of the ADR-006 line**, with `NoPolicy`, so `--on-unavailable` never answers it. A fallback that could would make every freeze
optional for any pipeline that passed a flag.

**Windows are half-open and merged.** Frozen from the instant `start` is reached, open again at the
instant `end` is. Windows that overlap or meet are one freeze, and the time reported is where the
whole run ends: telling a pipeline to retry at the end of the first window would send it into the
second.

**Placement reads the windows at decision time** against the hub's clock, never the condition. A
condition that lags a boundary cannot let a deploy through or hold one back.

**Consequences.** A freeze applies to the policy that governs the caller, and only that one. A more
specific policy carving an exception out of a frozen general one is not frozen by it (ADR-005), so a
freeze meant to cover a team has to be written on each policy that team's callers match. The reason
is returned to the refused caller: it is operator text about the caller's own policy, and it is
written to be read in a build log.

**Rejected: draining every cell.** It stops every policy, records no reason, and has to be undone by
hand. Draining stays the tool for a cell's own maintenance (ADR-008).

**Rejected: a cron schedule.** Freezes are announced as dates, rarely recur exactly, and a cron
expression with a duration is one more thing to read wrong at the edge. Absolute times are what a
change calendar already holds.

**Rejected: a hub-wide flag.** A freeze changed by restarting the hub is not reviewable in a pull
request, and it could not exempt the break-glass policy an incident needs.

### ADR-019: agents get verb-scoped grants, and writes wait for a human

**Status:** accepted

An AI agent authenticates as a workload caller (ADR-003) and asks for exact verbs on one namespace
in one cell. An `AgentPolicy` bounds what it may ask for, deny by default. Each issued grant gets a
fresh ServiceAccount, `Role` and `RoleBinding` in the cell, holding exactly the granted rules, and
deleting the account ends every token minted for it. Read rules may be issued at once; anything
else waits for one approver who is not the requester. Humans authenticate only to approve, deny or
revoke, never to receive a credential. The full record, its alternatives and its threats are in
[Agent callers](agent-callers.md).

### Deployment

Two charts, not one: `charts/cellcast` installs the hub into the hub cluster and
`charts/cellcast-agent` installs the reporter into each cell. The split follows
ADR-007. Bundling them would make every spoke carry the hub's CRDs, RBAC and
minting configuration for a component it does not run, in a cluster where that
configuration is exactly what an attacker would want to find.

The hub chart templates its CRDs rather than using Helm's `crds/` directory,
which is installed once and never upgraded. Templating means `helm upgrade`
carries a schema change, and `crds.install=false` hands the CRDs to whatever
manages them out of band. They are annotated `helm.sh/resource-policy: keep`, so
uninstalling the hub does not delete the registry with it.

## Data model

Four custom resources, served at `v1beta1`, which is also the version stored. `v1alpha1` is served
beside it with the same schema and a deprecation warning (ADR-013).

**`Cluster`** is the durable registry entry: endpoint, CA bundle, provider (`eks`, `gke`, `aks`,
`generic`), a reference to trust configuration, the identity permitted to report capacity for the
cell, arbitrary labels (`group`, `env`, `region` and whatever the operator adds), and state.
Registration writes trust configuration only. A registration payload carrying a static kubeconfig
token is rejected, which is the invariant that keeps ADR-004 true.

**`PlacementPolicy`** maps authenticated caller claims to a permitted label selector, a scoring
strategy, TTL bounds, whether a workload stays where it was last placed, optionally the service
account its credentials act as (ADR-016), and the windows during which placement under it is frozen
(ADR-018).

**`TrustConfig`** is how the hub reaches one cell to mint: which service account by default, which
others a policy may select, in which namespace, through which credential source. A reference, never
inline material (T-08).

**`WorkloadPlacement`** is the cell one workload was last placed in under one policy. The hub writes
it after a mint and prefers that cell next time (ADR-012). It holds names and a timestamp.

Capacity is not a resource. It lives in memory, per ADR-002.

## Failure behaviour

| Failure | Behaviour |
| --- | --- |
| Hub unreachable | Client applies its declared `--on-unavailable` stance, and the default stance is to fail (ADR-006) |
| Hub reachable but refusing on authorization | No stance applies. A fallback is never a way past a refusal (ADR-006) |
| Hub reachable but unable to rank | A stance may answer it, because the caller was already found to be permitted |
| A stance answered | A cell and no credential. The stale kubeconfig at the target path is removed |
| Agent stopped reporting | Cell goes `Unknown` after the staleness window and drops out of scoring |
| Agent cannot reach the hub | Retries with jittered backoff, buffering nothing; the cell goes `Unknown` rather than being scored on stale numbers |
| Cell names no reporter | No capacity is accepted for it, so it stays `Unknown` and is never scored (ADR-009) |
| All candidate cells `Unknown` | Placement fails closed with a distinct error |
| The requested resources fit in no permitted cell | Refused with `InsufficientCapacity`, which a stance may answer (ADR-017) |
| Caller JWT invalid or unverifiable | Reject, with a structured reason that is logged and metered |
| JWKS endpoint unreachable | Serve from cache; never fall back to accepting unverified tokens |
| No matching `PlacementPolicy` | Reject. There is no "any cell" fallback |
| Policy names a service account no permitted cell lists | Reject with `ServiceAccountNotPermitted`. Never minted as the cell's default instead (ADR-016) |
| Mint fails | Reject. Placement without a credential is not a partial success |
| Hub replica still warming up | Ready, so agents can reach it, but every placement is refused with `PlacementUnavailable` until it is warm (ADR-011) |
| Hub replica being rolled | Reports unready, keeps serving for `--drain-delay`, then drains in-flight requests (ADR-011) |
| Leader loses its lease | That replica exits and restarts; the others keep serving placements from cache (ADR-011) |
| Relays to one hub replica fail | That replica stops hearing cells whose agents are connected elsewhere and excludes them once stale; the replicas relaying to it log it once (ADR-014) |
| A workload's remembered cell is draining, unpermitted or not reporting | Placed afresh like a new workload, and remembered where it lands (ADR-012) |
| Recording where a workload landed fails | The placement succeeds; that workload's next placement is decided afresh (ADR-012) |
| A policy reaches `--stickiness-max-per-policy` | New workloads under it are placed and not remembered; records already held are kept (ADR-012) |
