# Agent callers (ADR-019, proposed)

**Status: proposed, not implemented.** This page is the design contract for letting an AI agent
ask cellcast for a cluster credential. Nothing here exists in the code yet. It is written against
the API on `main` and names every place it depends on work still in review. When the
implementation lands, the decision record moves into [architecture.md](architecture.md) as
ADR-019 and the threats below move into [the threat model](threat-model.md).

It lives in its own file until then because every open pull request edits those two documents at
the same place.

## Why this is a separate design

Today a caller is a pipeline. It asks one question ("where does this workload go?") and gets one
answer: a cell and a token for the account that cell's `TrustConfig` names. What that token can do
is whatever RBAC the operator gave that account, decided long before the request.

An agent is a different shape of caller in three ways that matter:

1. **It asks for an action, not a placement.** An incident agent wants "read pods and events in
   `payments` on `prod-eu-1`" or "restart one deployment". It names the cell itself. There is
   nothing to score.
2. **Its intent comes from text an attacker can influence.** A pipeline runs reviewed code. An
   agent runs on a prompt, logs, tickets and tool output, any of which can carry a prompt
   injection. The agent's identity is trustworthy; its judgment is not.
3. **Some of what it asks for should need a human.** Reading pod logs during an incident is
   routine. Deleting a deployment is not, and no policy written in advance can tell a legitimate
   delete from an injected one.

So the credential has to be shaped by the request (scoped to the exact verbs asked for), bounded by
policy (never past a ceiling the operator wrote), and for writes held until a human says yes.

## ADR-019: agents get verb-scoped grants, and writes wait for a human

**Context.** [ADR-003](architecture.md#adr-003-callers-authenticate-by-oidc-workload-identity-federation)
authenticates pipelines by OIDC workload identity and leaves human callers out of scope.
[ADR-004](architecture.md#adr-004-downstream-credentials-are-minted-never-stored) mints a
`TokenRequest` token for one account per cell. Neither gives an agent a credential narrower than a
whole account, and neither has a place for a human decision.

**Decision.**

- **An agent is a workload caller, authenticated exactly as ADR-003 says.** It presents a
  projected ServiceAccount token (or its CI platform's OIDC token) with cellcast's audience,
  verified by the existing issuer allowlist. No new authentication path, no API keys, no
  long-lived secret for the agent.
- **What an agent may ask for is an `AgentPolicy`**, a new kind beside `PlacementPolicy`. It maps
  agent subjects to cells, namespaces, and rules of `{apiGroups, resources, verbs}`, with a TTL
  ceiling, and marks which rules need approval. Deny by default: no matching policy, no grant.
- **The unit of access is a `CredentialGrant`**, a new kind in the hub's API server, the same way
  `WorkloadPlacement` holds stickiness
  ([ADR-012](architecture.md#adr-012-a-workload-stays-where-it-was-placed-and-the-record-lives-in-the-api-server)).
  It records one request: requester, cell, namespace, rules, TTL, reason, incident reference, and
  its lifecycle. It never holds a token.
- **Each grant gets its own identity in the spoke.** On issue the hub creates, in the target cell,
  a ServiceAccount `cellcast-grant-<id>` in a dedicated namespace, a `Role` in the target namespace
  holding exactly the granted rules, and a `RoleBinding` tying the two. The token is a
  `TokenRequest` for that account. Nothing else is bound to it, so the token can do exactly what
  was granted and nothing more.
- **Read rules can be issued at once; write rules wait.** A rule is auto-issued only if the policy
  marks it `approval: Auto` and every verb in it is a read verb (`get`, `list`, `watch`). Anything
  else is `Pending` until an approver acts. A policy cannot mark a write rule `Auto`; the CRD
  rejects it.
- **Humans enter only as approvers, never as credential requesters.** This is the amendment to
  ADR-003: humans now authenticate to cellcast, but only to approve, deny or revoke a grant. A
  human still cannot get a cluster credential from cellcast. ADR-003's out-of-scope line narrows
  from "human callers" to "human credential requesters".
- **The approver is never the requester**, compared on `(issuer, subject)`, and an approver must
  match the policy's `approvers` list. Both checks run in the hub, not in a chat client.
- **Revocation is deleting the spoke ServiceAccount.** Kubernetes rejects a bound token whose
  account no longer exists, so deleting `cellcast-grant-<id>` kills every token minted for the
  grant at once, before its `exp`. A reaper does this at expiry; the revoke endpoint does it
  on demand.

**Consequences.**

- The hub still stores no credential. A token is minted when the requester fetches it and
  forgotten after, exactly as today. What the hub stores is the grant record, which is a decision,
  not a secret.
- The hub's identity in each spoke grows. To create a `Role` it must already hold every permission
  in that role (Kubernetes RBAC escalation prevention), and it must not hold `escalate` or `bind`.
  That is deliberate: the spoke API server, not cellcast's code, becomes the last check that no
  grant can exceed the ceiling. The cost is stated in T-14 below.
- Grants are asynchronous. An agent creates one and polls it. An agent that cannot reach the hub
  gets no credential. There is no fallback stance for grants
  ([ADR-006](architecture.md#adr-006-cellcast-is-advisory-not-authoritative) is about placement
  decisions, and a cached credential was always out).
- Lifetime has two bounds: the token's own `exp`, and the grant's `expiresAt`, enforced by
  deleting the account. The second is what makes a lifetime shorter than `TokenRequest`'s
  ten-minute floor real.

**Rejected.**

- **Pre-provisioned accounts per verb class** (for example `agent-read`, `agent-restart`), chosen
  with #96's `mintAs`. Simple and needs no RBAC writes in the spoke, but the token can do what the
  account can do across every namespace it is bound in, not what was asked for. Exactness is the
  point of this design. It stays available for operators who want it: an `AgentPolicy` could name a
  `mintAs` account instead of rules, and that mode is listed under Open questions.
- **A `ClusterRole` and `ClusterRoleBinding` per grant.** Grants are namespaced. Nothing an agent
  is granted can reach a cluster-scoped resource.
- **Impersonation** (the hub calls the spoke as the agent). It puts the hub in the data path, which
  the non-goals forbid, and needs `impersonate`, which is on the never-grantable list for a reason.
- **Approval inside the agent framework.** The approval must happen where the agent cannot write.
  An approval step the agent's own process renders is an approval step a prompt injection can
  forge.
- **Static API keys for agents.** Same reason as ADR-003.

## API sketch

Shapes, not final field names. Everything is `v1beta1`, in the hub's namespace.

### `AgentPolicy`

```yaml
apiVersion: cellcast.io/v1beta1
kind: AgentPolicy
metadata:
  name: incident-agent
spec:
  subjects:                      # same SubjectSelector as PlacementPolicy
    - issuer: https://oidc.agents-cluster.example
      subject: system:serviceaccount:agents:incident-bot
  permittedCells:                # label selector over the Cluster registry
    matchLabels: { env: prod }
  namespaces: [payments, checkout]   # explicit list, no wildcard
  rules:
    - apiGroups: [""]
      resources: [pods, pods/log, events]
      verbs: [get, list, watch]
      approval: Auto
    - apiGroups: [apps]
      resources: [deployments]
      verbs: [patch]
      approval: Required
  allowSensitive: false          # secrets and the escalating writes below stay refused
  maxTTL: 30m
  pendingTTL: 15m                # an unapproved grant expires after this
  maxPendingPerSubject: 3
  approvers:
    - issuer: https://idp.example.com
      claims: { groups: sre-oncall }
  slack:                         # optional; see Approval below
    teamID: T0000000
    users: { U0000001: "https://idp.example.com#alice" }
```

**Never grantable**, enforced in code and not configurable:

| Refused | Why |
| --- | --- |
| verbs `escalate`, `bind`, `impersonate`, `*` | each is a direct route past RBAC |
| resources `roles`, `rolebindings`, `clusterroles`, `clusterrolebindings` | writing RBAC is writing your own grant |
| `serviceaccounts/token`, `certificatesigningrequests`, `tokenreviews`, `subjectaccessreviews` | minting or vouching for other identities |
| `pods/exec`, `pods/attach`, `pods/portforward`, `nodes/proxy` | interactive access the audit trail cannot describe |
| any `*` in `apiGroups` or `resources` | a wildcard is not a scope |
| any cluster-scoped resource | grants are namespaced by construction |

**Refused unless `allowSensitive: true` and still always `approval: Required`:**

| Resource | Why it is sensitive |
| --- | --- |
| `secrets` (any verb) | reading a Secret can be reading another account's credential |
| create or update on `pods`, `deployments`, `statefulsets`, `daemonsets`, `jobs`, `cronjobs`, `replicasets`, `replicationcontrollers` | a pod can run as any ServiceAccount in its namespace and mount its token, so a workload write is an escalation to every account there |
| `serviceaccounts` writes | same reason |

`patch` on `deployments` is a workload write too. A rule restarting a deployment therefore needs
`allowSensitive`. That is the honest answer: "restart" and "replace the image with the attacker's"
are the same verb on the same resource, and only a human looking at the request separates them.

### `CredentialGrant`

```yaml
apiVersion: cellcast.io/v1beta1
kind: CredentialGrant
metadata:
  name: g-7f3c9a            # server-generated, unguessable
spec:                        # immutable after create
  requester: { issuer: ..., subject: ... }
  policy: incident-agent
  cell: prod-eu-1
  namespace: payments
  rules: [ { apiGroups: [apps], resources: [deployments], verbs: [patch] } ]
  ttl: 15m
  reason: "restart checkout after OOM loop"   # untrusted text, bounded length
  incidentRef: INC-4411                        # untrusted text, bounded length
status:
  phase: Pending             # Pending | Issued | Denied | Expired | Revoked
  decisions: [ { approver: ..., decision: Approve, via: cli, at: ... } ]
  issuedAt: ...
  expiresAt: ...
  fetches: 1
  spoke: { serviceAccount: cellcast-grant-g-7f3c9a, role: ..., roleBinding: ... }
  conditions: [ ... ]
```

### Endpoints

All on `Server.apiHandler()`, behind the existing OIDC middleware, except the Slack callback.

| Route | Caller | Does |
| --- | --- | --- |
| `POST /api/v1/grants` | agent | validate against policy, create the grant: `201 Issued` or `202 Pending` |
| `GET /api/v1/grants/{id}` | requester or a listed approver | status, never a token |
| `POST /api/v1/grants/{id}/credential` | requester only | mint a `TokenRequest` for the grant's account, if `Issued` and unexpired |
| `POST /api/v1/grants/{id}/approve` | approver, not requester | `Pending` to `Issued`; creates the spoke objects |
| `POST /api/v1/grants/{id}/deny` | approver | `Pending` to `Denied` |
| `POST /api/v1/grants/{id}/revoke` | requester or approver | `Issued` to `Revoked`; deletes the spoke account |
| `POST /api/v1/approvals/slack` | Slack | signature-verified interaction callback; off unless configured |

The Slack route cannot sit behind OIDC middleware, because Slack does not present an OIDC token. It
gets its own handler with Slack signature verification as its authenticator, on the API listener,
and is not mounted at all unless a signing secret is configured. It must never go on the probe
handler.

### Validation order

Every step can refuse, and the order is load-bearing for the same reason as ADR-005: a caller must
learn nothing about a cell or namespace it may not reach.

1. Authenticate (existing middleware).
2. Rate limit per `(issuer, subject)`, in a bucket separate from placements.
3. Parse and bound the body: size, field lengths, no unknown fields, no wildcards.
4. Refuse never-grantable rules. This runs before policy lookup, so a disallowed verb is refused
   whatever any policy says, and before any approver is ever asked.
5. Match an `AgentPolicy`. None: refuse.
6. The cell must exist and match `permittedCells`; the namespace must be listed.
7. Every requested rule must be a subset of one policy rule. Sensitive rules need `allowSensitive`.
8. TTL is clamped to `maxTTL` and the hub's `--token-max-ttl`, never raised.
9. Pending cap per subject.
10. Create the grant: `Issued` if every rule is `Auto`, otherwise `Pending`.

A request mixing auto and approval rules is pending as a whole. Splitting it would hand an agent
half of a plan that only makes sense together.

### Refusal reasons

New reasons, chosen not to collide with any on `main` or in open PRs (`ServiceAccountNotPermitted`
from #96, `Frozen` from #94, `InsufficientCapacity` from #97):

| Reason | Status | When |
| --- | --- | --- |
| `GrantNotPermitted` | 403 | no `AgentPolicy` matches, or the cell, namespace or a rule is outside it |
| `GrantForbiddenRule` | 403 | a never-grantable rule, or a sensitive one without `allowSensitive` |
| `GrantPendingLimit` | 429 | the subject already has `maxPendingPerSubject` grants pending |
| `GrantNotIssued` | 409 | fetching a credential for a grant that is pending, denied, expired or revoked |
| `SelfApproval` | 403 | the approver is the requester |
| `NotAnApprover` | 403 | the approver matches no entry in the policy's `approvers` |

Existing reasons are reused where they already mean the right thing: `InvalidRequest`,
`RateLimited`, `MintUnavailable`, `MintFailed`. None of these is optimisation-class, so no
`--on-unavailable` stance ever answers one.

## Approval

`Approver` is an interface in the hub: something that can tell an authorised human a grant is
waiting and turn their answer into an authenticated decision. Two implementations.

**CLI.** `cellcast approve <id>` and `cellcast deny <id>`, authenticated as a human through the
operator's own OIDC identity provider (device flow, so no client secret on a laptop). The human's
issuer is added to the hub's issuer allowlist like any other; the `approvers` list in the policy
is what says that issuer's subjects may approve, and only for that policy. A human token that
reaches `POST /api/v1/grants` matches no `AgentPolicy` subject and is refused, so the allowlist
entry does not make humans credential requesters.

`cellcast grant show <id>` renders what the hub computed: cell, namespace, rules, TTL, requester.
The agent's `reason` and `incidentRef` are shown below that, labelled as agent-supplied.

**Slack.** The hub posts a message with Approve and Deny buttons. The interaction callback is
trusted only after:

- the `X-Slack-Signature` HMAC over `v0:<timestamp>:<body>` verifies against the signing secret,
  compared in constant time;
- `X-Slack-Request-Timestamp` is within five minutes of the hub's clock;
- the payload's team ID equals the policy's `slack.teamID`;
- the Slack user ID maps, through the policy's `slack.users`, to an approver identity, and that
  identity passes the same approver and not-requester checks the CLI path uses.

Slack is a weaker authenticator than OIDC: a Slack account is not the operator's identity provider,
and the signing secret is a stored secret. It is therefore opt-in per policy, and a policy can
require the CLI path for sensitive rules (`slack.allowSensitive: false`, the default).

**Decisions are compare-and-swap on the grant.** Approve and deny write status with the object's
`resourceVersion`, so two approvers racing, a retried click or a replayed callback produce one
decision and an idempotent answer, never two transitions. A decision on a grant that is no longer
`Pending` changes nothing.

**Pending grants expire.** After `pendingTTL` the grant moves to `Expired` without ever having
created anything in the spoke.

## Lifecycle

```
            create (all rules Auto)
   request ------------------------------> Issued ----> Expired (expiresAt; reaper)
      |                                      ^   \
      | create (any rule Required)           |    `---> Revoked (revoke endpoint)
      v                                      |
   Pending ---- approve (approver != requester)
      |
      +---- deny ---------> Denied
      +---- pendingTTL ---> Expired
```

- **Issue** creates the spoke ServiceAccount, `Role` and `RoleBinding`, each labelled
  `cellcast.io/grant=<id>` and annotated `cellcast.io/expires-at`. `expiresAt` starts at issue, not
  at request, so time spent waiting for a human does not eat the agent's window.
- **Fetch** mints a `TokenRequest` for the grant's account with `expirationSeconds` set to the
  remaining lifetime, raised to the ten-minute floor. The floor can outlive the grant; the reaper
  deleting the account is what ends it on time. Fetches are counted and capped (default 3) so a
  restarting agent can recover without the grant becoming a token dispenser.
- **Expiry and revoke** delete the `RoleBinding`, the `Role`, then the ServiceAccount. A finalizer
  on the grant keeps the record until the spoke is clean.
- **The reaper** runs in the elected controller set
  ([ADR-011](architecture.md#adr-011-the-api-path-runs-n-replicas-and-only-the-controllers-elect)).
  It also sweeps each cell for objects labelled `cellcast.io/grant` whose `expires-at` has passed,
  so a grant record deleted out of band still cannot leave a live binding behind.

## Dependencies on work in review

| Depends on | What this design uses | If it changes |
| --- | --- | --- |
| #96 (ENG-223) `MintRequest` choosing an account | the fetch path mints for `cellcast-grant-<id>`, not the `TrustConfig` default. #96 adds the seam for a per-request account | the grant path adds the same seam itself, which would collide with #96; wait for it |
| #96 `allowedServiceAccounts` and the provider's check before contacting the spoke | the same check, extended: an account in the grant namespace is permitted only while a live `Issued` grant names it | none if the check stays in the provider |
| #96 `ServiceAccountNotPermitted` | not reused for grants; grants refuse with `GrantNotPermitted` before the mint path is reached. The provider's own check would still return it if the two ever disagreed, which is a bug signal | none |
| #96 audit field for the account actually issued | grant fetch records name `cellcast-grant-<id>` there | follow whatever #96 merges |
| #94 (ENG-225) `Frozen` | a write grant into a frozen cell is refused with `Frozen`; reads are unaffected, because incident response during a freeze is the normal case | follow #94's window semantics |
| #97 (ENG-224) `InsufficientCapacity` | not used. Grants name a cell and consult no capacity | none |
| #93 (ENG-222) registry write authorization | not used; the admin identity it adds is not an approver | none |

No ADR number, threat number or refusal reason here is claimed by an open PR (ADR-015 to ADR-018
are, by #93, #96, #97 and #94).

## Observability

- **Audit**: one record per transition, `Event` values `grant.requested`, `grant.issued`,
  `grant.approved`, `grant.denied`, `grant.fetched`, `grant.revoked`, `grant.expired`,
  `grant.reaped`, all carrying `request_id`, the grant id, requester, approver and channel where
  there is one, cell, namespace, rules and TTL. `grant.fetched` carries `token_sha256`, never the
  token. `reason` and `incidentRef` are bounded free text and must be classified in
  `TestRecordHasNoFieldThatCouldHoldAToken`; they are agent-written, so an agent could paste a
  secret into them, which is the agent's leak rather than a token cellcast issued, and the docs say
  so.
- **Metrics**: `cellcast_grants_total{outcome}`, `cellcast_grants_pending`,
  `cellcast_grant_approval_seconds`, `cellcast_grant_reaper_errors_total`, and
  `cellcast_grant_spoke_objects_past_expiry` with an alert above zero for five minutes. Added to the
  dashboard and PrometheusRule per the contract test.

## Threat model additions

Numbered to follow T-08 in [the threat model](threat-model.md). Every control below is `Planned`.

### T-09: prompt-injected agent

**What an attacker gets.** Control of what a legitimate agent asks for, by planting text the agent
reads (a log line, a ticket, a pod annotation). The agent's identity is real, so authentication
proves nothing about intent.

| Control | Status |
| --- | --- |
| The ceiling is the `AgentPolicy`, written by an operator; nothing the agent says can raise it | Planned |
| Writes always wait for a human; the CRD refuses a write rule marked `Auto` | Planned |
| The approver sees the hub-computed scope first; agent text is shown after it, labelled, as plain text (Slack `plain_text`, no mrkdwn, no link unfurling, no mentions) | Planned |
| Pending cap per subject and a rate limit on creation, against approval fatigue | Planned |
| Never-grantable rules refused before any human is asked | Planned |

**Residual risk.** An approver who approves without reading. The scope rendering makes the request
legible; it cannot make a human read it.

### T-10: stolen agent token

**What an attacker gets.** Everything the agent's policy auto-issues, until the token expires, and
the ability to file pending requests that look like the agent's.

| Control | Status |
| --- | --- |
| Agent tokens are projected, audience-bound to cellcast, short-lived (ADR-003, T-02) | Implemented for the caller path; applies unchanged |
| Only the requester identity can fetch a grant's credential | Planned |
| Auto-issue limited to read verbs on listed namespaces | Planned |
| Revoke deletes the spoke account, killing every token for the grant at once | Planned |

**Residual risk.** A thief inside the token's lifetime is indistinguishable from the agent. Same
stance as T-02's replay: bounded by the issuer's lifetime, and capturing the token needs access
that already allows asking for a fresh one.

### T-11: self-approval and approver spoofing

| Control | Status |
| --- | --- |
| Approver `(issuer, subject)` must differ from requester, checked in the hub | Planned |
| Approver must match the policy's `approvers`; an agent subject can never be listed there (refused by the CRD when an entry equals any `subjects` entry) | Planned |
| Slack: HMAC signature, five-minute timestamp window, team ID, explicit user mapping | Planned |
| Sensitive rules approvable only through OIDC (CLI) by default | Planned |

**Residual risk.** One person holding both an agent's identity and an approver's. cellcast compares
identities, not people. Requiring two approvals (`minApprovals`) is listed under Open questions.

### T-12: privilege escalation through granted RBAC

**What an attacker gets.** A grant that looks narrow and is not: `bind` or `escalate` to write
their own RBAC, `impersonate`, a pod create that mounts a more privileged account's token, a
Secret read that is another account's credential.

| Control | Status |
| --- | --- |
| Fixed never-grantable list, not configurable | Planned |
| Workload writes and Secrets classed as sensitive: explicit opt-in and always approved | Planned |
| Namespaced `Role` only; no cluster-scoped resource is reachable | Planned |
| The hub's spoke identity holds neither `escalate` nor `bind`, so the spoke API server refuses any `Role` wider than the hub's own ceiling | Planned |
| Fuzz target over the grant parser asserting no accepted request contains a forbidden verb, resource or wildcard | Planned |
| e2e: `SelfSubjectAccessReview` with the minted token is allowed for a granted verb and denied for an ungranted one | Planned |

### T-13: replay

| Control | Status |
| --- | --- |
| Grant creation carries an optional idempotency key; a retried create returns the same grant | Planned |
| Decisions are compare-and-swap on `resourceVersion`; a replayed approve on a decided grant changes nothing | Planned |
| Slack callbacks outside the timestamp window are refused; the grant id is inside the signed body | Planned |
| A fetched token is bound to an account that dies at `expiresAt`, so replaying a fetch late returns `GrantNotIssued` and an old token is already dead | Planned |

### T-14: a wider hub identity in each spoke

**What changes.** T-08 bounds the hub's spoke identity to minting for named accounts. With grants it
also creates ServiceAccounts in one namespace, and `Role`s and `RoleBinding`s in the permitted
namespaces, and it must hold every permission it can grant.

**Honest blast radius.** Stealing that identity now gives the union of every `AgentPolicy` ceiling
for that cell directly, without a mint. Under #96 the hub can already mint for accounts holding
those permissions, so the reachable set is the same; what changes is that it is one step instead of
two, and the spoke's audit log shows the hub rather than a grant account acting.

| Control | Status |
| --- | --- |
| A separate `TrustConfig` opt-in per cell; a cell without it can never issue a grant | Planned |
| Grant accounts live in one dedicated namespace; `serviceaccounts` and `serviceaccounts/token` rights are scoped to it | Planned |
| No `escalate`, no `bind`, no cluster-scoped RBAC rights | Planned |
| The chart ships the spoke RBAC as a documented example sized from the policy, not `cluster-admin` | Planned |

### T-15: cleanup failure

**What an attacker gets.** A binding that outlives its grant. The token is still bounded by its own
`exp`, but a binding left in place is a grant waiting for anyone who can mint for that account.

| Control | Status |
| --- | --- |
| Finalizer: the grant record stays until spoke objects are deleted | Planned |
| Label-and-annotation sweep per cell, independent of grant records | Planned |
| `cellcast_grant_spoke_objects_past_expiry` with an alert | Planned |
| Only the hub can mint for grant accounts, so a leftover binding is inert unless the hub is also compromised | Planned |

### Accepted risk changes

| Risk | Change |
| --- | --- |
| Human callers unsupported | Narrowed: humans authenticate as approvers. Human credential requesters remain unsupported |

## Test plan

- Unit and envtest: policy matching, the validation order, never-grantable and sensitive rules,
  self-approval and not-an-approver refusals, pending expiry, compare-and-swap decisions, goleak.
- Fuzz: the grant request parser, and the Slack signature verifier and payload decoder.
- Slack: a fake Slack server signing callbacks with a test secret, including a stale timestamp, a
  wrong team and a bad signature.
- kind e2e (`cc-hub`, `cc-spoke`): a read grant is issued at once; a write grant is pending, is
  refused for self-approval, is approved by an approver, and its token passes a
  `SelfSubjectAccessReview` for the granted verb and fails one for an ungranted verb; after the TTL
  the binding and account are gone; a disallowed verb is refused before any approver is asked.
- The existing placement path and its tests are unchanged.

## Open questions

- **Two-person approval** (`minApprovals: 2`) for sensitive rules. Cheap to add to the decision
  list; costly in an incident at 3am.
- **A `mintAs` mode** for operators who prefer pre-provisioned accounts over per-grant RBAC, using
  #96 directly. Coarser scope, no RBAC writes in the spoke.
- **Agent on behalf of a human.** An agent started by an on-call engineer could carry that
  engineer's identity, and that engineer should then be barred from approving. Nothing in a
  projected token says who started the agent, so this needs a verified claim, not a request field.
