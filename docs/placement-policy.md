# Placement policy

A `PlacementPolicy` answers two questions in order: **which callers may reach
which cells**, and **how the survivors are ranked**. The order is the security
control.

## Deny by default

A caller matching no policy is refused with `NoPolicy`. There is no "any cell"
fallback, and no flag turns one on. Everything else about the object follows
from that.

## The shape

```yaml
apiVersion: cellcast.io/v1beta1
kind: PlacementPolicy
metadata:
  name: app-prod
  namespace: cellcast-system
spec:
  subjects:
    - issuer: https://token.actions.githubusercontent.com
      subject: repo:acme/checkout:ref:refs/heads/main
      claims:
        repository: acme/checkout
  permittedCells:
    matchLabels:
      env: prod
    matchExpressions:
      - key: region
        operator: In
        values: [euw1, euw2]
  strategy: LeastLoaded
  tokenTTL:
    default: 15m
    max: 30m
  allowDarkTargeting: false
  stickiness:
    mode: Preferred
  mintAs:
    serviceAccount:
      namespace: apps
      name: deployer
  freezeWindows:
    - start: "2026-12-20T00:00:00Z"
      end: "2027-01-04T00:00:00Z"
      reason: holiday change freeze, see CHG-1042
```

### `subjects`

Who the policy is about, matched against the caller's verified token claims.
Every field present must match; a `SubjectSelector` is an AND.

`issuer` is required and must also be on the hub's own allowlist. Naming an
issuer here does not add it: the hub verifies signatures only against issuers it
was started with, so a policy naming an unconfigured issuer matches nothing.

`subject` and `claims` are exact-match. There is no pattern matching. A glob in
a policy reads as narrower than it is, and the failure stays silent until
somebody notices an unexpected branch deploying to production.

!!! warning "An issuer-only selector is broader than it looks"

    Against a Kubernetes cluster issuer, an issuer-only selector permits every
    workload in that cluster, because `sub` is the only claim distinguishing
    them. Against a CI issuer it permits every repository on the platform.
    Name a `subject`, or a `claims` entry, for anything but a development
    policy.

### `permittedCells`

A standard label selector over registered `Cluster` objects, evaluated at
decision time. Labelling a new cell `env: prod` adds it to every policy that
selects on that label, without editing any of them. That is the intended
behaviour and the thing to be careful about.

An empty selector matches every registered cell. Valid, occasionally useful in
development, and never correct in production.

### `strategy`

How the permitted, eligible survivors are ranked:

| Strategy | Ranking |
|---|---|
| `LeastLoaded` (default) | Lowest committed capacity, where committed is the larger of CPU and memory pressure |
| `RoundRobin` | Even distribution, ignoring load |

Utilisation is the **maximum** of CPU and memory pressure, not the mean. A cell
at 95% memory and 10% CPU is nearly full rather than half loaded, and averaging
is how a scheduler keeps sending work to a cell one pod away from evicting
things.

Scoring only ever runs on cells that already passed the filter. The least-loaded
cell in the estate is never returned to a caller not permitted to reach it.

### `tokenTTL`

`default` is granted when the caller asks for nothing. `max` is the ceiling; a
longer request is clamped, and the response says so. The hub's own
`--token-max-ttl` bounds every policy, so a policy cannot raise it.

The Kubernetes `TokenRequest` API enforces a floor of ten minutes and applies no
maximum of its own unless the cluster operator configured one. A `max` below ten
minutes therefore produces a policy that admits placements and can never mint
for them.

### `mintAs`

The service account a credential minted under this policy acts as. Optional.
Unset, it is each cell's `TrustConfig` default, `serviceAccountName`.

Set, every cell the policy should place on must list the account in its
`TrustConfig`'s `allowedServiceAccounts` (the default needs no entry). A cell
that does not is refused at the `serviceaccount` stage, after `permission` and
before scoring, and is never minted for as its default instead. A policy whose
permitted cells all refuse it gets `ServiceAccountNotPermitted`. The cell's
owner decides which identities a cell can hand out; this field chooses among
them ([ADR-016](architecture.md#adr-016-a-policy-chooses-the-identity-it-mints-as-from-a-list-the-cell-owns)).

### `allowDarkTargeting`

Whether a caller under this policy may ask for a `DARK` cell with `--dark`. Off
by default. A dark cell is reachable **only** through a policy that permits it,
which is what makes a QA smoke test against one safe to run.

### `stickiness`

Whether a workload stays in the cell it was last placed in. On by default:

```yaml
spec:
  stickiness:
    mode: Preferred   # or None
```

Under `Preferred` the hub remembers the cell each workload was placed in under
this policy, and the next placement of the same workload goes back there while
that cell is still permitted, eligible and reporting capacity. Two deploys of
one service ten minutes apart land in the same cell, however utilisation moved
in between.

It is a preference, never a refusal. A remembered cell that is `DRAINING`, has
left `permittedCells` or has stopped reporting is passed over, and the workload
is placed afresh and remembered where it lands, so it does not bounce back when
the old cell returns. A cell that is merely busy keeps its workloads: drain it to
move them.

`None` decides every placement afresh, for workloads meant to spread such as
batch jobs. Under `Preferred`, `RoundRobin` spreads new workloads across cells
and leaves placed ones where they are.

The workload is the `--workload` name the pipeline passes, so keep it stable
across deploys. A preview environment named per pull request is a new workload
every time, and is forgotten 90 days after its last deploy. Only a placement
that minted a credential is remembered: `--dry-run`, `cellcast policy test` and
a `--dark` smoke test change nothing.

The records are `WorkloadPlacement` objects in the hub's namespace:

```console
$ kubectl -n cellcast-system get workloadplacements
NAME                                  POLICY     WORKLOAD       CELL        LAST PLACED
wp-5f0c2a9e1b7d4c3a8e6f0b1d2c3a4e5f   app-prod   checkout-api   prod-euw1   3h
```

Delete one to have the next placement decide afresh, or edit its `cell` to move
the workload on its next deploy. The new cell still has to pass the filter.

### `freezeWindows`

Periods during which every placement under this policy is refused, for a
release, a holiday or an incident:

```yaml
spec:
  freezeWindows:
    - start: "2026-12-20T00:00:00Z"
      end: "2027-01-04T00:00:00Z"
      reason: holiday change freeze, see CHG-1042
```

`start` and `end` are RFC 3339 times; `end` must be after `start`, which the API
server checks on apply. A window is frozen from the instant `start` is reached
and open again at the instant `end` is. Windows that overlap or meet are one
freeze. A window in the past does nothing, so it can stay as a record. Up to 64
windows per policy.

During a window the hub refuses with `Frozen`, including a `--dark` smoke test,
and returns the window's `reason` and when the freeze lifts:

```console
$ cellcast place --workload checkout-api --dry-run
Frozen: frozen until 2027-01-04T00:00:00Z: holiday change freeze, see CHG-1042
```

`--on-unavailable` does not answer `Frozen`. The hub decided, and the answer is
no until the window ends. `reason` is shown to every refused caller under the
policy, so write it for the person reading a failed build log and keep anything
private out of it.

A freeze covers the callers this policy governs and nobody else. A caller
matched by a more specific policy is governed by that one, so a freeze meant to
cover a team goes on every policy that team's callers match. That is also how to
leave a break-glass path open during a freeze: a narrower policy with no window.

The policy's `Frozen` condition says whether a freeze is in force now, and the
hub updates it at each window's start and end:

```console
$ kubectl -n cellcast-system get placementpolicy app-prod \
    -o jsonpath='{.status.conditions[?(@.type=="Frozen")].message}'
placement is frozen until 2027-01-04T00:00:00Z: holiday change freeze, see CHG-1042
```

The condition is reporting only. Placement reads the windows itself at decision
time, against the hub's clock.

## Cell state, which is not policy

A cell's `spec.state` is set by an operator and applies to every policy:

| State | Receives new placements | Serves production traffic |
|---|---|---|
| `LIVE` | yes | yes |
| `DARK` | only when explicitly requested | no |
| `DRAINING` | no | yes |

`DRAINING` is the upgrade-window state: existing workloads keep serving and new
deploys route elsewhere, without anyone editing a pipeline. That case is why
there are three states rather than two.

## Seeing what a policy does

Before relying on a policy, ask what it does:

```console
$ cellcast place --workload checkout-api --dry-run --explain
would place checkout-api on prod-euw1 (policy app-prod, LeastLoaded, confidence high)

CELL        ADMITTED  STAGE       REASON                                        UTILISATION
prod-euw1   yes                                                                 0.42
prod-euw2   yes                                                                 0.77
dev-euw1    no        permission  cell is not permitted by this caller's policy  0.01
```

The `STAGE` column says where a cell dropped out:

| Stage | Meaning |
|---|---|
| `permission` | The policy's `permittedCells` does not select it |
| `state` | It is `DRAINING`, or `DARK` without a dark-targeting request |
| `capacity` | Its capacity is stale or missing, so it cannot be ranked |
| `fit` | The resources the caller asked for do not fit in it (see below) |
| `stickiness` | Not a refusal: the chosen cell, kept because the workload was placed there last time |

A cell excluded at `capacity` is a monitoring problem, not a policy problem.

### Asking for room

By default the hub ranks cells by utilisation and does not know how big the
workload is, so `LeastLoaded` can pick a small, quiet cell the deploy does not
fit in. A caller that states what each replica requests gets those cells
refused at the `fit` stage:

```console
$ cellcast place --workload checkout-api --dry-run --explain --cpu 500m --memory 1Gi --replicas 3
would place checkout-api on prod-euw2 (policy app-prod, LeastLoaded, confidence high)

CELL       VERDICT  STAGE  UTILISATION  DETAIL
prod-euw1  refused  fit                 cpu does not fit: needs 3 x 500m = 1500m, 1200m free of 2000m allocatable
prod-euw2  chosen          61%
```

`--cpu` and `--memory` take the quantities a pod spec uses and are per replica.
`--replicas` multiplies both and defaults to 1. `cellcast policy test` accepts
the same three flags. Without any of them the request is unchanged and no cell
is refused for size.

A cell is refused when, on any dimension the request names, its committed
requests plus `replicas` times the request exceed its allocatable less the hub's
headroom. Committed means pod requests, not usage, because the scheduler places
on requests.

**The check is per cell, not per node.** The agent reports each cell's sums, so
a cell with 1500m free spread as 500m across three nodes passes a request for
one 1000m replica that no node can schedule. Passing is necessary for the
replicas to schedule and not sufficient. Failing is conclusive: no arrangement
of the pods fits. Taints, affinity, pod limits and extended resources such as
GPUs are not considered.

The hub's `--fit-headroom-percent` (chart value `hub.capacity.fitHeadroomPercent`)
holds back a share of each cell's allocatable from this check. It defaults to 0,
so that every fit refusal is a cell that cannot take the workload. Raising it
buys a margin against fragmentation across nodes at the cost of refusing some
cells that could have. It never applies to a request that names no resources.

When every permitted, eligible cell is refused on fit the refusal is
`InsufficientCapacity`. If any of them had stale capacity instead, it is
`CapacityUnknown`, because the hub cannot say the workload fits nowhere when it
could not see one of the cells.

That table only exists once a policy has matched. When none does, the refusal is
`NoPolicy` and carries nothing else, because naming which selector missed would
tell a caller how the authorization rules are shaped. What the hub will report
is the caller's own token, which is the half a policy author cannot see:

```console
$ cellcast policy test --workload checkout-api
refused: NoPolicy
  no placement policy permits this caller

the hub read this token as:
  issuer   https://token.actions.githubusercontent.com
  subject  repo:acme@56138094/app@1332281435:pull_request
  claims   ref=refs/heads/main
           repository=acme/app

no policy names that caller. Compare the values above against spec.subjects:
  kubectl -n cellcast-system get placementpolicy -o yaml
```

Two strings side by side is usually the whole diagnosis. The subject above is
the immutable format, which every repository created after 15 July 2026 gets; a
policy written as `repo:acme/app:pull_request` authenticates that caller
perfectly and then refuses it.

It mints nothing and can be run as often as a policy is edited. It exits
non-zero on a refusal, so it works as a pipeline check. During a freeze it
prints the freeze:

```console
$ cellcast policy test --workload checkout-api
refused: Frozen
  placement under the matching policy is frozen
  frozen until 2027-01-04T00:00:00Z: holiday change freeze, see CHG-1042

the hub read this token as:
  issuer   https://token.actions.githubusercontent.com
  subject  repo:acme/checkout:ref:refs/heads/main
  claims   repository=acme/checkout
```

## Policy readiness

The hub reports whether a policy currently selects anything:

```console
$ kubectl -n cellcast-system get placementpolicy
NAME       STRATEGY      READY   CELLS
app-prod   LeastLoaded   True    selector "env=prod" matches 2 registered cell(s)
qa-dark    LeastLoaded   False   selector "env=qa" matches no registered cell
```

`READY: False` means a policy that will refuse every caller it matches. Usually
a label typo, and much cheaper to see here than in a build log.

The `ISSUERS` column answers the other half, which is whether the hub can verify
anybody this policy names:

```console
$ kubectl -n cellcast-system get placementpolicy
NAME       STRATEGY      READY   ISSUERS   FROZEN   CELLS
app-prod   LeastLoaded   True    True      False    selector "env=prod" matches 2 registered cell(s)
gitlab     LeastLoaded   True    False     False    selector "env=prod" matches 2 registered cell(s)
```

The second one selects cells perfectly well and can still never match a caller.
Naming an issuer in a policy does not add it: the hub verifies signatures only
against the issuers it was started with, so a policy pointing anywhere else is
valid YAML that matches nobody. The condition says which issuer, and which ones
the hub actually holds:

```console
$ kubectl -n cellcast-system get placementpolicy gitlab \
    -o jsonpath='{.status.conditions[?(@.type=="IssuerTrusted")].message}'
this hub does not verify "https://gitlab.example.com"; it was started with
"https://token.actions.githubusercontent.com", and a policy does not add an issuer
```

The fix is a `--oidc-issuer` flag on the hub, not an edit to the policy. See
[Extending](extending.md) for which provider name to give it.

A policy with `mintAs` also carries a `ServiceAccountPermitted` condition, which
names each matched cell that cannot mint the account and why:

```console
$ kubectl -n cellcast-system get placementpolicy migrations \
    -o jsonpath='{.status.conditions[?(@.type=="ServiceAccountPermitted")].message}'
placement refuses 1 of 2 matched cell(s) because they cannot mint as apps/migrator:
prod-use1 (TrustConfig "prod-use1" does not list it)
```

The fix is an entry in that cell's `allowedServiceAccounts`, and the spoke RBAC
to match.
