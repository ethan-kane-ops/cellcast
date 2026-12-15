# Troubleshooting

Almost every cellcast problem shows up as a refusal, and the refusal reason says
which one.

## Read the reason, not the message

Every refusal carries a machine-readable `reason`. The prose beside it is for a
human reading a build log and may change. The reason will not.

```console
$ cellcast place --workload checkout-api --json | jq -r '.reason'
NoPolicy
```

| Reason | What it means | Where to look |
|---|---|---|
| `NoPolicy` | No `PlacementPolicy` matches this caller | The `IssuerTrusted` condition first, then the token's claims against `spec.subjects` |
| `NoPermittedCells` | A policy matched, but its selector permits no registered cell | `permittedCells` against the cells' labels |
| `NoEligibleCells` | Every permitted cell is `DRAINING`, or `DARK` without `--dark` | The cells' `spec.state` |
| `CapacityUnknown` | Every permitted, eligible cell has stale or missing capacity | The agents |
| `InsufficientCapacity` | The `--cpu`, `--memory` and `--replicas` asked for fit in no permitted, eligible cell | `--explain`, which gives each cell's free capacity; then the request, or the hub's `--fit-headroom-percent` |
| `DarkNotPermitted` | `--dark` under a policy with `allowDarkTargeting: false` | The policy |
| `ServiceAccountNotPermitted` | The policy's `mintAs` names a service account no permitted cell's `TrustConfig` lists | The policy's `ServiceAccountPermitted` condition, then `allowedServiceAccounts` on the cells' `TrustConfig`s |
| `Frozen` | The matching policy has a freeze window in force | The refusal names the window's reason and when it lifts; the policy's `Frozen` condition says the same |
| `PlacementUnavailable` | The hub is running but cannot decide yet | Usually a replica still warming up. Retry |
| `RateLimited` | This caller asked for more placements than its share | A retry loop in the pipeline. `Retry-After` says when to ask again |
| `MintUnavailable` / `MintFailed` | The decision was made and the credential was not | The cell's `TrustConfig` |
| `InvalidRequest` | The request itself was malformed | The client's arguments. A message naming a field the hub "does not know" almost always means a client newer than the hub; see [upgrading](upgrading.md#client-and-hub-versions) |

`NoPolicy` is the one to start from the caller's side:

```console
$ cellcast policy test --workload checkout-api
```

It runs the whole decision, mints nothing, and prints the issuer, subject and
claims the hub read out of the token. Compare those against `spec.subjects`; a
subject in a format the issuer does not actually produce is the commonest cause,
and it is invisible from a refusal alone.

`NoPolicy` also has one cause worth eliminating before any other, because it is
invisible from the caller's side. A policy naming an issuer the hub was not
started with matches nobody, and the hub says so on the policy rather than in
the refusal:

```console
$ kubectl -n cellcast-system get placementpolicy
NAME       STRATEGY      READY   ISSUERS   CELLS
app-prod   LeastLoaded   True    False     selector "env=prod" matches 2 registered cell(s)
```

`ISSUERS: False` is a hub flag to fix, not a policy. If it is `True`, the
mismatch is in a claim or the subject, and
[Placement policy](placement-policy.md) covers reading those.

Two of them look alike and are not. `PlacementUnavailable` may be answered by an
`--on-unavailable` stance, because the caller was already found to be permitted.
`NoPolicy` may never be: a fallback that got past an authorization refusal would
make the flag a route around the policy engine.

## The hub refuses everything with 401

Check whether an issuer is configured at all:

```console
$ kubectl -n cellcast-system logs deploy/cellcast | grep -i oidc
{"level":"WARN","msg":"no --oidc-issuer configured; every API request will be rejected as unauthenticated"}
```

A hub with no trusted issuer authenticates nobody. It is healthy, it is ready,
and it authorizes nothing. Nothing else about the deployment looks wrong, which
is why `CellcastNoAuthenticator` is one of the shipped alerts.

If issuers **are** configured, the rejection reason says which check failed:

```promql
sum by (reason) (rate(cellcast_auth_rejections_total[5m]))
```

| Reason | Cause |
|---|---|
| `IssuerNotAllowed` | The token's `iss` is not on the hub's allowlist |
| `Audience` | The caller did not request the hub's `--oidc-audience` |
| `Expired` | A clock problem, or a token minted much earlier in the pipeline |
| `Signature` | The key is not in the issuer's JWKS |

A run of `Expired` is a clock problem or a retry loop. A run of
`IssuerNotAllowed` is somebody presenting tokens this hub was not configured to
accept.

`Signature` covers the whole verification step, including fetching the issuer's
keys, so it is also what a hub reports when it cannot reach the issuer at all.
On a self-hosted issuer that is usually a certificate the hub does not trust.
The hub logs the underlying error; look for a discovery failure naming the
issuer:

```bash
kubectl -n cellcast-system logs deploy/cellcast | grep -i 'certificate\|discovery'
```

Trust the issuer's CA with `hub.oidc.caConfigMap`, which the chart turns into
`--oidc-ca-file`. A hub run outside the chart takes that flag directly, pointing
at a PEM bundle. Either way the bundle is added to the system roots rather than
replacing them, so a public issuer configured alongside a private one keeps
working. See [getting started](getting-started.md).

## A cell never gets placements

Ask the hub what it has registered and how loaded each cell is. Both commands
take the same `--hub` and identity token as `place`, and need no kubectl:

```console
$ cellcast cells
NAME       STATE     OBSERVED  PROVIDER  ENDPOINT                       LABELS
prod-euw1  LIVE      LIVE      eks       https://prod-euw1.example.com  env=prod,region=euw1
prod-euw2  LIVE      LIVE      eks       https://prod-euw2.example.com  env=prod,region=euw2

$ cellcast capacity
CELL       HEALTH   UTILISATION  CPU       MEMORY         PODS     NODES  REPORTED
prod-euw1  Fresh    42%          5.0/12.0  20.0Gi/48.0Gi  41/330   3      12s ago
prod-euw2  Unknown  -            9.2/12.0  37.0Gi/48.0Gi  188/330  3      4m0s ago

a cell not heard from within 1m30s is Unknown and excluded from placement
```

`Unknown` means the agent reported once and stopped: look at the agent, not
the hub. A registered cell missing from `cellcast capacity` altogether has
never had a report accepted; the list below applies. `--json` on either
command gives the same answer for a script, and `cellcast cells -l env=prod`
filters with the selector syntax kubectl uses.

The same from the hub cluster:

```console
$ kubectl -n cellcast-system get cluster prod-euw2
NAME        PROVIDER   STATE   ACCEPTING   ENDPOINT
prod-euw2   eks        LIVE    False       https://prod-euw2.example.com
```

`ACCEPTING: False` on a `LIVE` cell means the hub has no usable capacity for it.
Then check the cell has actually reported:

```promql
cellcast_capacity_staleness_seconds{cell="prod-euw2"}
```

No series at all means the hub has **never** accepted a report for it. In order
of likelihood:

1. **`spec.reporter` is unset.** No capacity is accepted for the cell at all.
   Unset means nobody may report, not anybody may.
2. **`spec.reporter.issuer` does not match.** Read the cell's real issuer:
   ```bash
   kubectl get --raw /.well-known/openid-configuration | grep issuer
   ```
3. **The agent cannot reach the hub.** Its log says so, with backoff.
4. **The agent's token has the wrong audience.** It must match the hub's
   `--oidc-audience`, and it must not be the API server's audience.

A series that exists and is climbing means the agent reported once and stopped.
Look at the agent, not the hub.

## Every placement is refused with `PlacementUnavailable`

A replica that has not heard from the fleet refuses rather than scoring an empty
index. Check whether that is all of them:

```promql
min(cellcast_hub_warm)   # 0 means at least one replica cannot place
sum(cellcast_hub_warm)   # how many can
```

The hub says what it is waiting for:

```console
$ kubectl -n cellcast-system logs deploy/cellcast | grep warming
{"level":"WARN","msg":"becoming ready before capacity covers the fleet",
 "waited":"1m30s","cells_not_reporting":["prod-euw2"]}
```

If it names a cell, that cell's agent is the problem and the section above
applies. If it persists past a heartbeat interval on a fleet that is otherwise
reporting, the replica cannot reach the API server to list the registry.

## A deploy landed on the wrong cell

Ask the hub why, without deploying anything:

```console
$ cellcast place --workload checkout-api --dry-run --explain
```

The candidate table shows every cell and the stage at which it dropped out. A
cell showing `permission` is one the policy does not permit. A cell showing
`capacity` has an agent that is not reporting, so it was excluded rather than
ranked badly.

For a deploy that already happened, the audit record has the same table, keyed
by `request_id`. See the [audit trail reference](audit.md).

A chosen cell at stage `stickiness` is one the workload was placed in last time,
kept although another cell is less loaded. That is deliberate: a service stays in
one cell until that cell stops being eligible. To move it, drain the cell, or
delete the workload's record and let the next placement decide afresh:

```console
$ kubectl -n cellcast-system get workloadplacements | grep checkout-api
$ kubectl -n cellcast-system delete workloadplacement <name>
```

See [stickiness](placement-policy.md#stickiness).

## A credential expires mid-deploy

Read the line the client printed:

```console
credential valid for 30m (requested 2h, capped by policy at 30m)
```

The cap is the policy's `tokenTTL.max`, bounded in turn by the hub's
`--token-max-ttl`. Raise the policy, or make the deploy step shorter. A
credential is never renewed in place: cellcast issues one per placement.

## `helm install` fails on the grace period

```text
Error: terminationGracePeriodSeconds (20) must exceed hub.drainDelay (5s) plus
hub.shutdownTimeout (20s); the kubelet would kill the pod mid-drain
```

Those two run in sequence and the kubelet has to accommodate their sum. Raise
`terminationGracePeriodSeconds`, or lower one of the other two.

## The chart installs and the pods crash-loop

Check the args the hub was given against the ones its version accepts:

```bash
kubectl -n cellcast-system logs deploy/cellcast --previous
```

A chart newer than the image can pass a flag the binary does not know. Keep the
chart's `appVersion` and the image tag in step.

## kubectl warns that `cellcast.io/v1alpha1` is deprecated

```text
Warning: cellcast.io/v1alpha1 is deprecated; use cellcast.io/v1beta1
```

The manifest names the previous API version. It still applies, to the same
object, which is stored at `v1beta1`. Change its `apiVersion` to
`cellcast.io/v1beta1` and the warning stops. See [Upgrading](upgrading.md).
