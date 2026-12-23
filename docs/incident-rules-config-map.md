# Incident rules via ConfigMap

Cluster Health Analyzer (CHA) groups related firing Prometheus alerts into
**incidents**. Each incident has a `group_id`, exposed in the
`cluster_health_components_map` metric. Incident rules let you configure which
alerts belong together using labels, time windows, and precedence, without
changing the CHA binary.

CHA reads rules from two Kubernetes ConfigMaps and watches them for updates. This guide
explains configuration, grouping behavior, verification, and known limits.
Component health evaluation, TLS, authentication, and silence evaluation are
configured separately.

## Contents

- [Compatibility expectations](#compatibility-expectations)
  - [Introduced behavioural changes](#introduced-behavioural-changes)
  - [Known limitations](#known-limitations)
- [Configuration format and deployment](#configuration-format-and-deployment)
  - [Default and custom rules ConfigMaps](#default-and-custom-rules-configmaps)
- [Processing responsibilities](#processing-responsibilities)
- [Namespace selection](#namespace-selection)
- [Validation and configuration lifecycle](#validation-and-configuration-lifecycle)
- [Operators and candidate selection](#operators-and-candidate-selection)
- [Rules prevail over batching](#rules-prevail-over-batching)
- [Non-retroactive rule changes](#non-retroactive-rule-changes)
- [Restart and identity recovery](#restart-and-identity-recovery)
- [Seven-day horizon and pruning](#seven-day-horizon-and-pruning)
- [Verification and compatibility](#verification-and-compatibility)
- [Implementation map and open details](#implementation-map-and-open-details)

## Compatibility expectations

> **Review the introduced behavioural changes and known limitations before
> deploying the feature.** The default rules preserve the main grouping strategies,
> not every historical grouping outcome or incident ID.

The defaults retain exact matching, matching by selected labels ("fuzzy" matching),
and time-only matching. Reusing an incident ID when an alert returns after resolving
is also existing behavior: the earlier hardcoded implementation already had an
exact fallback window of five days, now expressed as `within: 120h`.

### Introduced behavioural changes

| Area | Behavior introduced by the feature |
|---|---|
| [Initial configuration](#startup) | Incident processing requires a valid ConfigMap at startup; there is no silent built-in fallback. |
| [Custom rules](#configuration-format-and-deployment) | Custom rules merge with the defaults by name: a custom rule with the same `name` as a default rule replaces it, and the other default rules remain active. To replace the whole default strategy list, override each default rule by name. |
| [Batch grouping](#rules-prevail-over-batching) | Alerts group only through rules, not merely because they arrived together. |
| [Priority claiming](#priority-claims-the-whole-grouping) | A rule that claims an alert by labels owns its whole grouping: lower-priority rules can neither capture the alert nor attach doors to its incident. With only the default rules nothing changes. |
| [Live configuration updates](#runtime) | Valid changes are adopted without restarting CHA. Invalid updates retain the last valid snapshot; deleting the custom ConfigMap returns to the default rules. A restart still requires valid configuration. |
| [Namespace](#namespace-selection) | Explicit environment override takes precedence over pod discovery and `default`. |
| [Time windows](#validation-and-configuration-lifecycle) | Matching windows are configurable up to seven days; larger values are rejected. |
| [History and pruning](#seven-day-horizon-and-pruning) | Startup queries seven days of history instead of four. Pruning uses each strategy's time reference to avoid discarding still-eligible matchers. |

### Known limitations

- **Historical identity recovery — inherited limitation.** Ambiguous exported
  labels or missing history can prevent ID recovery. See
  [recovery evidence](#recovery-evidence-is-lossy) for the cause and behavior.
- **Live reload preserves recorded firing assignments, not all history.**
  Resolved alerts do not seed the rebuild, and matcher time references reset.
  See [reload limitations](#reload-implementation-and-limits).
- **Eligible temporal matchers can absorb unrelated alerts after reload.**
  Reload regenerates time-only matchers subject to priority claiming and the
  Watchdog safeguard. Their windows do not necessarily advance just because
  an incident remains active. See
  [temporal absorption after a reload](#temporal-absorption-after-a-reload).
- **Fully tied candidates have no guaranteed global tie-breaker.** See
  [candidate ranking](#ranking-eligible-candidates).
- **Cluster-level verification remains necessary.** Unit tests do not establish
  real lifecycle behavior, long-running recovery, or operator packaging correctness.
  See [verification and compatibility](#verification-and-compatibility).

## Configuration format and deployment

### Source and schema

CHA reads rules from the
[default and custom rules ConfigMaps](#default-and-custom-rules-configmaps),
each using its `rules.yaml` data key. No custom resource definition (CRD) or
additional configuration service is required.

A **rule** is a named, prioritized list of **strategies**. Each strategy specifies
which labels to compare and how far apart observations may be. Strategies are
alternatives: an alert need not satisfy every strategy, but must pass the label,
exclusion, and time checks of the strategy used to match it.

This complete example groups alerts by node within a 24-hour window. Alerts on
different nodes do not group together through this configuration, even if they
share a namespace or arrive together. Alerts without a `node` label cannot match
this strategy; other configured strategies may apply. Unchanged firing alerts
retain their IDs across consecutive live polls through the
[assignment memo](#continuous-live-assignments), even without an eligible matcher.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: cluster-health-analyzer-custom-rules
  namespace: openshift-cluster-health-analyzer
data:
  rules.yaml: |
    rules:
      - name: by-node
        priority: 0
        strategies:
          - match:
              allOf: [node]
            within: 24h
            from: start
```

| Field | Meaning |
|---|---|
| `rules` | Required, nonempty list of rules. |
| `name` | Required, nonempty rule name, unique within each payload; also used to break priority ties. A custom rule may replace a same-named default from the other ConfigMap. |
| `priority` | Optional YAML integer in `[0, 100]`; defaults to `0`. Fractions, floating-point scalars (including `1.0`), strings and explicit null are rejected. Lower values take precedence. Default rules ship at `100`; custom rules below `100` take precedence, while equal priorities use the normal tie-breakers. Priority governs the whole grouping of claimed alerts, not only candidate ordering; see [priority claims the whole grouping](#priority-claims-the-whole-grouping). |
| `strategies` | Required, nonempty ordered list. Earlier strategies take precedence within a rule. |
| `match` | Required. Use exactly one of `exact: true`, `allOf: [keys]`, `anyOf: [keys]`, or an empty map `{}` for time-only matching. |
| `within` | Required positive duration, at most `168h` (seven days). Use `h`, `m`, or `s`, including combinations such as `1h30m`; maximum string length is 32 characters. |
| `from` | Required: `start` or `end`. Selects the matcher's time reference, explained below. |
| `excludeAlerts` | Optional list of label/value selectors that exclude alerts from this strategy only. Not supported with `match: {}`. |

The label operators compare values taken from observed alerts; `allOf: [node]`
names a label key, not a fixed node value. See
[operator semantics](#operator-semantics) for examples.

The parser and file loader are in [rules.go](../pkg/processor/rules.go).
`LoadRulesFile`, used by simulation and tests, accepts either a complete ConfigMap
manifest or the bare `rules.yaml` payload. It is not a server fallback when the
ConfigMap is absent.

### Default and custom rules ConfigMaps

CHA implements a two-ConfigMap contract separating shipped defaults from
user-defined rules. Operator packaging must supply and reconcile the defaults
without overwriting the user-owned custom ConfigMap; verify the installed COO
version supports this contract before deployment.

#### Deployment contract

1. The deploying operator must supply a ConfigMap named
   `cluster-health-analyzer-default-rules` carrying the shipped default rules.
   Do not edit this operator-owned object to customize rules: reconciliation
   may overwrite those edits.
2. Users put their custom rules in a ConfigMap named by convention
   `cluster-health-analyzer-custom-rules`, in CHA's own namespace, with a
   `rules.yaml` data key using the same schema as the defaults ConfigMap:

   ```yaml
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: cluster-health-analyzer-custom-rules
     namespace: openshift-cluster-health-analyzer
   data:
     rules.yaml: |
       rules:
         - name: my-node-rules
           priority: 10
           strategies:
             - match:
                 allOf: [node]
               within: 24h
               from: start
   ```

   The custom ConfigMap is created and owned by the user; COO does not
   reconcile it. It may be absent, in which case only the defaults apply.

3. CHA watches both ConfigMaps **in its own namespace** and merges their rules
   into one snapshot. The watcher uses one informer per ConfigMap name, each
   with its own `metadata.name` field selector, because Kubernetes field
   selectors cannot combine two names in one request. The namespace is selected
   with the existing
   [resolution chain](#namespace-selection): the `INCIDENT_RULES_NAMESPACE`
   environment variable, then the pod namespace, then `default`. The chain is
   unchanged — the variable remains as the single development-time override.

#### Merge semantics

- The rule lists of both ConfigMaps are concatenated and evaluated as a single
  rule set; ordering uses the existing `priority` and `name` tie-breakers.
- A custom rule with the same `name` as a default rule **replaces** that
  default rule, so users can override shipped rules, not only add to them.
- Each ConfigMap's payload is validated independently, including rejection of
  duplicate rule names within that payload. During runtime, an invalid remaining
  source prevents publication of a replacement snapshot.
- Creation, update and deletion all trigger a rebuild; only changed, valid,
  nonempty merged rules replace the current snapshot. See the authoritative
  [runtime lifecycle table](#runtime) for deletion and last-valid behavior.
  Startup separately requires a valid defaults ConfigMap.

#### RBAC

**CHA reading the rules (watcher side).** The standalone
[RBAC manifest](../manifests/backend/10_incident_rule_rbac.yaml) uses a
ClusterRole (name-restricted by `resourceNames`) referenced by a RoleBinding
in `openshift-cluster-health-analyzer`, granting the
`cluster-health-analyzer-thanos-querier` service account `get`, `list` and
`watch` on exactly the defaults and custom ConfigMap names in that namespace.
The ClusterRole kind is required because name-restricted list/watch requests
need the `metadata.name` field selector, which only works via a ClusterRole
referenced by a namespaced RoleBinding. An operator-managed installation
creates its own binding in the namespace it deploys to. Other bindings may
grant additional access; inspect the actual ServiceAccount permissions rather
than assuming exclusivity.
Name-restricted list/watch requests need the `metadata.name` field selector,
which the watcher supplies.

**Who may write the custom ConfigMap** is outside the scope of this design:
CHA only reads it. Access for human users to create and update
`cluster-health-analyzer-custom-rules` is managed by the cluster administrator
through ordinary namespace RBAC.

#### Out of scope

- No CRD, operator, or separate configuration service: rules remain plain
  ConfigMaps.
- No per-rule user attribution; write access to the custom ConfigMap is the
  effective trust boundary, shared by everyone granted it.
- No support for additional custom ConfigMaps: only the fixed
  `cluster-health-analyzer-custom-rules` name is watched.

### Understanding `from: start` and `from: end`

When evaluating whether an alert can join an incident, a strategy asks: **is this
alert close enough in time to an observation already associated with that
incident?** `from` selects the reference time, and `within` sets how much later
the incoming alert may start.

First, distinguish the alert's firing history from its incident assignment:

| Historical metric | What it tells CHA |
|---|---|
| `ALERTS` | Which alert was observed firing, with what labels, and when. Consecutive samples form an observation interval. |
| `cluster_health_components_map` | Which incident an alert was assigned to, through its `group_id` and exported source labels. This is separate evidence used to recover assignments after a restart. |

**An alert observation interval is not an incident's lifetime or the period when
an incident metric was published.** The alert samples alone do not tell CHA
whether an incident was previously published.

CHA stores label comparisons and timing information in a **matcher** associated
with an incident. One incident can have several matchers, each with its own time
reference:

| Setting | Reference used by that matcher |
|---|---|
| `from: start` | The start of its most recently matched observation. This moves when the matcher is updated; it is not fixed to the incident's creation time. |
| `from: end` | The latest observed end recorded by the matcher. This is not the incident's resolution time. |

#### Example: replaying historical alerts after a restart

Compare two strategies that both use `allOf: [node]` and `within: 30m`, differing
only in `from`:

1. Historical `ALERTS` samples show **alert A on worker-1 firing from 10:00 to
   11:00**. CHA reconstructs that observation interval.
2. During replay, CHA associates A with an incident and creates a node matcher
   using A's interval. The incident ID may be recovered from historical mappings
   or newly assigned; that does not change this time calculation.
3. **Alert B on worker-1 starts at 11:20** and needs an assignment. Can it join
   through A's matcher?

Assume no other observations update this matcher before B is evaluated, and both
alerts pass the strategy's label and exclusion checks.

```text
Time             10:00             10:30             11:00       11:20 11:30
                 |                 |                 |           |     |
A in ALERTS      [===================================]
from: start      ^-----------------|                             x
from: end                                            ^-----------o-----|

^  Matcher's reference     |  Inclusive cutoff (reference + 30m)
o  B passes time check     x  B fails time check
```

| Strategy | Calculation for B | Result through this matcher |
|---|---|---|
| `from: start` | 11:20 − 10:00 = 80 minutes | Too late: the cutoff was 10:30. |
| `from: end` | 11:20 − 11:00 = 20 minutes | Within the window: the cutoff is 11:30. |

Passing the time check makes this matcher eligible, subject to
[candidate ranking](#ranking-eligible-candidates). The dashed lines show the
30-minute offset, not the entire eligible interval: overlapping observations can
also pass the `from: end` time check.

#### How live processing differs

Unlike historical replay, each live poll creates an observation with
**`start = end = processing timestamp`**. If A remains firing, the next poll observes
the same alert instance again; no new failure or reactivation is needed.

When a live observation selects a matcher, `from: start` moves its reference to
that timestamp; `from: end` advances its latest end if newer. Thus, neither uses
an alert's original firing or eventual resolution time during these updates.

Compare two configurations differing only in `from`, both with `within: 30m`.
Assume polls at 10:45 and 11:00 update the same matcher in each configuration,
with no further updates before B arrives at 11:20. Both configurations then have
the same reference and cutoff:

```text
Time             10:45             11:00             11:15 11:20       11:30
                 |                 |                 |     |           |
A live polls     *                 *
After 10:45 poll ^-----------------------------------|     x
After 11:00 poll                   ^-----------------------o-----------|

*  A observed firing (observation start = end = poll time)
^  Reference for either from: start or from: end
|  Inclusive cutoff (reference + 30m)
o  B at 11:20 passes time check     x  B at 11:20 would be too late
```

The 11:00 update moves the cutoff from 11:15 to 11:30, allowing B to pass the time
check. These poll times are illustrative, not a configured polling interval.
Historical replay can use observations with different start and end times, so it
does not necessarily produce the same windows as live polling.

Source: `MetricsIntervals`, `ProcessAlertsBatch`, `referenceTime`, and `update`
in [incidents.go](../pkg/processor/incidents.go).

#### The role of `within`

`within` limits how far an incoming observation's start can be from a **particular
matcher's reference time**. It is not a maximum alert or incident lifetime, and it
applies whether the incident still has firing alerts or not. The time check happens
**before** updating the matcher: an observation outside its window cannot renew it
to make itself eligible. A matcher selected and updated every 30 seconds can keep
its window moving indefinitely, but other matchers in the same incident may expire.

For example, using the default strategies:

1. Alert A creates an incident with exact and 15-minute temporal matchers.
2. A remains firing. Each live poll selects the exact matcher, updating its shared
   exact timeline but not the temporal matcher's reference.
3. If no observations update the temporal matcher, its window expires once more
   than 15 minutes have elapsed from its reference, even though A is still firing.
4. Alert B arrives with different labels. It cannot join through that expired
   temporal matcher merely because the incident remains active. Another eligible
   strategy could still allow it to join.

If all alerts resolve, matcher updates also stop; a later alert can reuse the
incident only through a still-eligible matcher or an applicable recovered
assignment. Resolution is therefore one reason updates stop, not a prerequisite
for `within` to matter. See `matches`, `bestMatch`, and `tryMatchIntervals` in
[incidents.go](../pkg/processor/incidents.go).

### Manifests and RBAC

To configure a deployment:

1. Choose the namespace using the [selection rules](#namespace-selection).
2. Save the example as `incident-rules.yaml`, adjusting its namespace and rules.
   Alternatively, start with the [shipped defaults](../manifests/backend/09_incident_rule_defaults.yaml).
3. Ensure the CHA ServiceAccount can `get`, `list`, and `watch` the named
   defaults and custom ConfigMaps. The [RBAC manifest](../manifests/backend/10_incident_rule_rbac.yaml)
   provides these permissions for the repository deployment. The watcher uses a
   `metadata.name` field selector to restrict its list/watch requests.
4. Apply the configuration before starting CHA, or update it while CHA is running:

   ```sh
   oc apply -f incident-rules.yaml
   ```

5. Check CHA logs for validation errors and confirm that incident metrics reflect
   newly arriving and resolving alerts. Kubernetes accepting the ConfigMap does
   not mean CHA accepted the embedded rules.

The repository manifests use `openshift-cluster-health-analyzer`. For deployments
managed by cluster-observability-operator (COO), check the generated workload,
selected namespace, ConfigMap, and ServiceAccount permissions rather than assuming
the operator uses these manifests unchanged.

## Processing responsibilities

The following terms distinguish configuration from runtime state:

| Term | Meaning |
|---|---|
| Observation | An alert's labels and the time or interval when CHA observed it. |
| Assignment | An alert's membership in an incident, identified by `group_id`. |
| Matcher | Label selectors and timing state generated by a strategy. An incident can have several matchers. |
| Candidate | An incident considered for an incoming alert through one of its matchers. |
| Rules snapshot | A complete, validated configuration that does not change after publication. |

The processing flow is:

1. Watch both ConfigMaps, validate their payloads, and retain the latest valid
   merged rules snapshot.
2. At startup, load seven days of alert and incident-mapping history from the
   metrics backend.
3. Recover assignments supported by historical evidence, then replay observations
   chronologically to build matchers under the loaded rules.
4. During live processing, query firing alerts and evaluate them against available
   candidates. Recovered historical assignments take precedence when applicable.
5. Join a matching incident or create a new incident, then update the relevant
   matcher state.
6. Publish the resulting incident metrics and prune expired matcher state.

**Identity and grouping are different concerns.** Identity answers “which incident
was this alert assigned to?” Grouping answers “which incident can it join under
these rules?” A node-only selector can group alerts without identifying each one;
a time-only matcher has no labels at all. Preserving identity across
[rule changes](#non-retroactive-rule-changes) or
[restarts](#restart-and-identity-recovery) therefore requires evidence beyond the
grouping selectors. See the [implementation map](#implementation-map-and-open-details)
for the code behind each responsibility.

## Namespace selection

CHA selects the ConfigMap namespace in this order:

1. The nonempty, whitespace-trimmed `INCIDENT_RULES_NAMESPACE` environment variable.
2. The pod namespace read from
   `/var/run/secrets/kubernetes.io/serviceaccount/namespace`, if readable and nonempty.
3. `default`.

The kubeconfig context's namespace is **not** used. In a pod, putting both
ConfigMaps in the pod's namespace normally requires no override.
`INCIDENT_RULES_NAMESPACE` selects the namespace, not the credentials. Without
`--kubeconfig`, CHA uses in-cluster credentials, so setting the variable alone
is not enough to use `make run` outside a pod.

For local incident detection, first check these prerequisites:

- The selected namespace contains `cluster-health-analyzer-default-rules` with
  a valid `rules.yaml` key. `cluster-health-analyzer-custom-rules` is optional.
  You need Kubernetes API access to read both ConfigMaps and to list and watch
  them by name in that namespace.
- Thanos and Alertmanager are reachable. Run `make proxy` in another terminal
  using the same cluster context, or set `PROM_URL` and `ALERTMANAGER_URL` to
  reachable endpoints. The proxy does not replace Kubernetes API access.

Run this command from the repository root **only on an isolated development
machine or network**. It disables HTTP authentication and authorization and
may listen beyond loopback. Do not expose it as a service.

```sh
INCIDENT_RULES_NAMESPACE=openshift-cluster-health-analyzer \
  go run -tags testonly ./main.go serve \
    --disable-auth-for-testing \
    --kubeconfig "$HOME/.kube/config" \
    --disable-components-health
```

Adjust the namespace and kubeconfig path for your installation. Pass a single
readable file with the correct context, not a `KUBECONFIG` list of paths.
To evaluate component health too, replace `--disable-components-health` with
`--components /path/to/components.yaml` pointing to the configuration file,
not the ConfigMap manifest.

For a deployment, the equivalent container environment entry is:

```yaml
env:
  - name: INCIDENT_RULES_NAMESPACE
    value: openshift-cluster-health-analyzer
```

Source: `watchNamespace` in [rules_watcher.go](../pkg/processor/rules_watcher.go).

## Validation and configuration lifecycle

CHA validates the entire payload before making it available to the processor.
It never activates only the valid rules from an invalid configuration.
Kubernetes validates the ConfigMap object, but CHA validates the embedded YAML.

Validation rejects unknown fields, multiple YAML documents, missing or duplicate
rule names, missing strategies, null mapping keys or list entries, unsupported or
combined operators, empty or duplicate label keys, invalid exclusion selectors,
unsupported `from` values, and invalid durations.
Write seven days as `168h`, not `7d`. A duration of `168h` is valid; `0h` and
`168h1m` are not.

### Startup

When incident processing is enabled:

1. Select the namespace and start the ConfigMap watcher.
2. Wait up to 30 seconds for the watcher's initial cache synchronization.
3. Require a valid `cluster-health-analyzer-default-rules` ConfigMap, including
   its `rules.yaml` key and nonempty `rules` list. Missing or invalid defaults
   cause startup to fail, even if custom rules are valid. The custom ConfigMap
   is optional; invalid custom rules are logged and startup uses valid defaults.
4. Load history and reconstruct grouping state. A loading or initialization error
   also causes startup to fail; partially reconstructed state is not published.
5. Start live incident processing and serve metrics.

`--disable-incidents` skips this initialization. See
[server.go](../pkg/server/server.go) for startup wiring.

### Runtime

This table describes an already-running process with a valid snapshot. If any
remaining ConfigMap is invalid, that condition takes precedence over other
changes, including deletion of the other source.

| ConfigMap event/state | Result |
|---|---|
| Any present source has invalid rules or is missing `rules.yaml` | Log the problem and keep the entire last valid snapshot. |
| Valid, changed rules; all other present sources valid | Publish the merged snapshot; the processor adopts it on a subsequent pass. |
| Metadata-only update or equivalent parsed rules | Keep the existing snapshot and matcher state. |
| Custom ConfigMap deleted; defaults valid | Publish defaults only, removing custom overrides and additions. |
| Defaults ConfigMap deleted; custom valid | Publish custom rules only at runtime. A restart still fails without valid defaults. |
| No source yields rules, including deletion of the last source | Keep the last valid snapshot; deletion is not an incident-disable command. |
| ConfigMap recreated with valid rules; other present sources valid | Resume normal merging and adoption. |

The last valid snapshot is held in memory, not persisted as a backup. After a
restart, valid defaults are required again even if the previous process kept
working through an invalid update or deletion.

ConfigMap observation and processor adoption are separate events: the watcher log
alone does not prove that grouping has changed. The
[reload path](#reload-implementation-and-limits) describes how the processor adopts
the snapshot and rebuilds its matchers.

Invalid configuration updates do not themselves stop metric refreshes. Verify
freshness by observing an alert arrive and another resolve; a responding metrics
endpoint can still expose stale data if processing fails for another reason.

## Operators and candidate selection

### Operator semantics

| Operator | Behavior |
|---|---|
| `exact: true` | Create a full-label **subset selector**, not a label-set equality check. Incoming alerts must contain every selected label with the same value; additional labels are allowed. |
| `allOf: [keys]` | Create a selector only if every listed label is present. An incoming alert must match all selected values. |
| `anyOf: [keys]` | Create a separate alternative for each listed label that is present. Matching any one alternative is sufficient. If none are present, create no matcher. |
| `match: {}` | Match by time only, with no label selector. Temporal matchers are attached to newly created incidents, subject to the [Watchdog safeguard](#watchdog-safeguard). |

Selectors use literal label/value equality, not regular expressions. See
[LabelsSubsetMatcher](../pkg/common/labels.go) and matcher generation in
[rules.go](../pkg/processor/rules.go).

Exclusions apply both when generating matchers and when evaluating incoming alerts.
All pairs within one exclusion selector must match; matching any selector excludes
the alert from that strategy. Other strategies remain available. For example,
this strategy groups by alert name **or** namespace but excludes one monitoring
alert from that matching path:

```yaml
# One entry under a rule's strategies list.
- match:
    anyOf: [alertname, namespace]
  within: 24h
  from: start
  excludeAlerts:
    - alertname: Watchdog
      namespace: openshift-monitoring
```

### Mandatory `allOf` labels

With `allOf: [namespace, node]`, an allowed observation produces this selector:

```text
Alert:    {alertname="KubeNodeDown", namespace="openshift-monitoring", node="worker-1"}
Selector: {namespace="openshift-monitoring", node="worker-1"}
```

If `node` is absent, no matcher is generated for this strategy: it never reduces
to namespace-only matching or an empty, match-all selector. An empty label value
is different from an absent label; a present empty value is compared literally.
Other strategies remain available when `allOf` cannot match.

### Ranking eligible candidates

A candidate is eligible only if it passes label, exclusion, and time checks.
The incoming interval must not start before the matcher's initial start. Its
distance from the selected reference must be **at most** `within`; the boundary
is inclusive. Overlapping historical intervals can have a negative distance with
`from: end`, which does not by itself disqualify a match.

Among eligible candidates, compare these criteria in order:

1. Lower rule `priority`.
2. Rule `name` in lexical order.
3. Earlier position in that rule's `strategies` list.
4. Smaller temporal distance from the matcher's reference time.

Thus, an earlier time-only strategy can beat a later exact strategy; operator
names do not confer precedence. Selection uses a stable sort, but candidate input
order can depend on map iteration. Fully tied candidates do not have a guaranteed
global tie-breaker. Avoid relying on ties to select a particular incident.

Source: `matches` and `bestMatch` in [incidents.go](../pkg/processor/incidents.go).

### Priority claims the whole grouping

The ranking above orders **existing** matchers, but it cannot help an alert
whose claiming rule has no matcher yet: a new alert with `tenant: t1` finds no
`{tenant: t1}` matcher until an incident for that tenant exists. Before this
behavior existed, the only matchers eligible for such an alert were the ones
from lower-priority rules — for example the default `anyOf: [namespace]` door
of a pre-existing incident in the same namespace — so the alert was captured
there, and the incident then grew `{tenant: ...}` matchers of its own. One old
namespace-level incident could this way absorb every new alert in the
namespace, including alerts a custom rule was meant to group separately.

Priority therefore now governs the **entire grouping** of an alert, not only
the ordering of candidates. A label-based strategy **claims** an alert when
the strategy allows it (exclusions respected) and its operator matches the
alert's labels: `exact` claims every allowed alert, `allOf` requires all the
listed keys to be present, `anyOf` requires at least one. The claiming
priority of an alert is the lowest `priority` among the rules whose label
strategies claim it; time-only strategies never claim. The claim is enforced
in four places:

| Where | Enforcement |
|---|---|
| `bestMatch` | If the winning matcher belongs to a rule with a worse (higher) priority than the claiming one, the alert is treated as unmatched: it starts a new incident under the claiming rule instead of being captured. |
| Matcher regeneration (`addIntervalsGroups`) | An incident that a claimed alert joins only grows label doors from rules at least as important as the claiming rule, so lower-priority strategies cannot pull other alerts in behind the claim. |
| New roots (`newRootGroup`) | The same scoping applies to time-only doors: an incident created by a claimed alert gets no temporal matcher from lower-priority rules. |
| Rule reload and historical recovery (`adoptRules`, `forcedRoot`) | Each preserved member follows the same scoping. A temporal strategy eligible for any member is installed once per incident, unless a preserved member is Watchdog; eligibility does not depend on member order. |

**Why:** this is what `priority` promises. A custom rule at `priority: 0`
that groups by `tenant` owns the grouping of every alert carrying `tenant`:
other alerts with the same `tenant` may join, and nothing else may capture
them or attach to their incident through a lower-priority rule. Consequences:

- An alert **excluded** from the claiming strategy is not claimed by that
  rule, so lower-priority rules apply to it again: it can join a pre-existing
  same-namespace incident, but it cannot enter the claiming rule's incidents,
  because those carry no lower-priority doors.
- An alert claimed by a custom rule that resolves and re-fires **within** the
  strategy's `within` window (measured from the group's last observation)
  rejoins its incident through the claiming rule's matcher. Beyond the window
  it gets a new incident: the default rules' exact fallback no longer reunites
  it, because that door belongs to a lower-priority rule.
- With **only the default rules** nothing changes: all shipped strategies
  share `priority: 100`, so the claim never overrides a default matcher, and
  legacy time-proximity and fuzzy-namespace grouping behave exactly as before.

Neither reload nor restart splits known mixed membership inherited from older
rules. If a preserved incident contains both claimed and unclaimed alerts, the
unclaimed members can still enable lower-priority matchers for that incident.

Source: `claimingPriority` in [rules.go](../pkg/processor/rules.go); the
enforcement points in [incidents.go](../pkg/processor/incidents.go) and
[processor.go](../pkg/processor/processor.go).

### Default strategy order

The [default ConfigMap](../manifests/backend/09_incident_rule_defaults.yaml)
contains one rule with these strategies, in order:

| Order | Strategy | Window | Reference |
|---|---|---|---|
| 1 | Full-label `exact` selector | `24h` | Latest observed end |
| 2 | `allOf: [namespace, alertname, service, job, container]` | `24h` | Most recent matched start |
| 3 | `anyOf: [alertname, namespace]` | `24h` | Most recent matched start |
| 4 | Explicit time-only strategy | `15m` | Most recent matched start |
| 5 | Full-label `exact` fallback | `120h` | Latest observed end |

Strategy 3, also called fuzzy matching, excludes `Watchdog` and
`AlertmanagerReceiversNotConfigured` in `openshift-monitoring` from that strategy
only.

Within one rule, exact strategies with the same `from` and exclusions share the
timeline generated for an observation. Updating the first exact matcher therefore
keeps the exact fallback's end current. This sharing does not apply to every
strategy or across rules.

## Rules prevail over batching

A **batch** is the set of alerts processed together in one pass. Being in the same
batch is not a reason to share an incident. The grouping process is:

1. Honor a current live assignment when available, then applicable recovered
   history, before selecting among eligible rule candidates.
2. Collect observations that did not match.
3. Process those unmatched observations individually. Check candidates created
   earlier in this unmatched set before creating a new incident.
4. Add the generated matchers so subsequent observations and batches can use them.

With only `allOf: [node]` and no preexisting candidates:

| Inputs in one batch | Result |
|---|---|
| A on worker-1, B on worker-2 | Separate incidents |
| A on worker-1, C on worker-1 | One incident |

These simple partitions are unchanged by reversing the inputs or processing them
in separate batches at the same evaluation time. This is not a guarantee of
order independence for arbitrary competing rules. Explicit time-only strategies,
such as the default 15-minute strategy, can still group nearby alerts.

### Watchdog safeguard

`Watchdog` normally fires continuously to check the monitoring pipeline; seeing it
is not evidence of a new failure. After a restart or a gap in monitoring data, CHA
may see Watchdog and several unrelated alerts together. Their appearance in the
same poll does not mean their problems started together.

The safeguard avoids grouping those alerts **just because they appeared together**.
It applies only when Watchdog could not join an existing incident, as explained
below. CHA recognizes Watchdog by both `alertname="Watchdog"` and
`namespace="openshift-monitoring"`; the same name in another namespace does not
trigger the safeguard.

#### Example: alerts arriving together

Suppose CHA has no existing incidents or recovered assignments, and the only
configured strategy groups by time:

```yaml
strategies:
  - match: {}
    within: 15m
    from: start
```

Each row is a separate run, with no earlier incidents and all its alerts observed
together:

| Alerts in the batch | Result |
|---|---|
| A (a disk alert) and B (a network alert) | One incident: the time-only strategy allows B to join A. |
| Watchdog, A, and B | Three incidents: the safeguard prevents time-only grouping for all three alerts, not just Watchdog. |

A **temporal matcher** lets another alert join an incident based only on how close
it is in time. In the Watchdog case, CHA does not create these matchers for any of
the three incidents. That prevents time-only joins both within this batch and
later, while those matchers remain absent.

If label-based strategies are also configured, A and B can still share an
incident through those strategies. **The safeguard does not require every alert
to have its own incident.**

#### When the safeguard applies

1. CHA first tries to assign alerts to existing incidents using normal matching
   or recovered assignments.
2. It collects the alerts that still need an incident. These are the **unmatched
   alerts**.
3. If Watchdog is among them, CHA does not create temporal matchers for any new
   incidents created from that set. Label-based strategies still apply.

**Seeing Watchdog in a poll is not enough to trigger the safeguard.** If it already
joined an existing incident in step 1, this check does nothing for the remaining
alerts. Its position in the batch does not matter: CHA checks all unmatched alerts
before creating incidents.

#### What changed with configurable rules?

**The Watchdog protection already existed before rules.** The main grouping change
concerns batches where Watchdog does not trigger the safeguard:

| Situation | Before rules | With rules |
|---|---|---|
| Unmatched alerts without Watchdog | CHA put them in one shared incident simply because they were in the same batch. | They share an incident only if a configured strategy matches. |
| Unmatched alerts including Watchdog | No automatic shared incident; label-based grouping remained available, and new temporal matchers were made inactive. | Label-based grouping remains available, but new temporal matchers are not created at all. |

The safeguard still matters because an explicit `match: {}` strategy can reproduce
time-only grouping even though implicit batch grouping has been removed.
See the [pre-rules implementation](https://github.com/openshift/cluster-health-analyzer/blob/673e3176f442b8904c16a8586908460a7407438a/pkg/processor/incidents.go)
for the earlier behavior.

#### Limits and configurable exclusions

- **Existing matchers are unaffected.** Watchdog can join an existing incident
  through a temporal matcher if eligible. The safeguard neither deletes that
  matcher nor guarantees that Watchdog is isolated.
- **Rule reload and historical recovery protect preserved Watchdog incidents.**
  They skip temporal matchers for an incident if any preserved member is Watchdog,
  regardless of member order. During recovery this relies on the recovered
  assignments; it cannot protect membership that history does not establish.
- **Label exclusions are a different mechanism.** The defaults use `excludeAlerts`
  to keep Watchdog and `AlertmanagerReceiversNotConfigured` out of the
  `anyOf: [alertname, namespace]` strategy. Before rules, those exclusions were
  hardcoded. Keep them in custom rules if you want that behavior. Removing them
  does not turn off the built-in batch safeguard, which is triggered only by
  Watchdog.

Code: `watchdogAlert`, `addIntervalsGroups`, `newRootGroup`, and `forcedRoot` in
[incidents.go](../pkg/processor/incidents.go); `adoptRules` in
[processor.go](../pkg/processor/processor.go). Tests cover temporal-matcher
suppression and exclusions in [rules_schema_test.go](../pkg/processor/rules_schema_test.go),
and label-based grouping with Watchdog in [incidents_test.go](../pkg/processor/incidents_test.go).

## Non-retroactive rule changes

The intended behavior is to preserve existing assignments while using new rules
to assign alerts that do not yet have an incident. “New” means **unassigned**, not
merely first observed after the configuration update. An existing incident may
accept new members; a rule edit is not a request to split or merge historical
incidents.

For example, assume A and B are firing and share an incident from namespace-based
rules. After changing to node-only rules, with observations inside the window:

| Alert | Namespace | Node | Before update | Intended result |
|---|---|---|---|---|
| A | production | worker-1 | ID-123 | ID-123 |
| B | production | worker-2 | ID-123 | ID-123 |
| New C | production | worker-1 | Unassigned | May join ID-123 |
| New D | production | worker-3 | Unassigned | New incident if no other candidate matches |

### Continuous live assignments

Unchanged full-label alerts retain their previous poll's incident IDs when live
polls are no more than ten minutes apart. This includes alerts first assigned
**after** a reload, even if another incident has equivalent or nearer matchers.
Current assignments take precedence over conflicting older history.

The memo constrains normal matching to the preserved incident; selected eligible
matchers still refresh. It stores only the last processed poll: a missing alert
is forgotten, and changed labels or longer gaps use ordinary matching and
recovery instead. It is not a permanent history of resolved alerts. Recovered
forced assignments still have the timeline limitation described below.

### Reload implementation and limits

The live reload path currently:

1. Reads the latest valid rules snapshot before loading the next live alert batch.
   Adoption waits until at least one live batch has recorded assignments, to
   protect identities recovered during initialization. A successful empty batch
   counts: the next nonempty batch can immediately use updated rules.
2. Creates a replacement collection from the most recently processed firing
   alerts. It records exact-label forced assignments to preserve their incident
   IDs, even when new rules exclude them or require labels they lack. It also
   regenerates matchers under the new rules, reusing equivalent selectors within
   each incident and strategy.
3. Swaps in the completed collection. Preparation errors leave the old collection
   intact; a pass never combines new rules with old-rule matchers.

This supports the simple node-based example, but it is **not a general identity
preservation guarantee**:

- **No historical rebuild:** resolved alerts are absent, and increasing a window
  or introducing label keys does not reload older observations. A re-firing alert
  may receive a new incident ID.
- **Anchor timing:** reload seeds — forced assignments, the synthetic root and
  regenerated matcher references — use the last observation time of the
  recorded firing alerts, not the reload time. A reload therefore never
  extends an incident's identity window; a re-firing alert past the recovery
  tolerance from its last observation gets a new incident ID.
- **Bounded forced assignments:** exact-label assignment lookup precedes rule
  evaluation. Continuous observations extend the assignment's covered interval;
  changed labels or gaps beyond the recovery tolerance can stop that protection.
  An assignment is independent of eligibility under the new matchers, but it is
  not a permanent identity record for every resolved alert.
- **Known temporal timeline defect:** forced-assignment observations update the
  synthetic root, not necessarily the registered time-only matchers. A preserved
  ID or continuously firing alert therefore does not prove those windows advance.
  This defect remains outside the changes described here; inspect matcher
  `reference_time` separately when testing temporal joining.

These are implementation limits, not configuration options. See
`recordAssignments` and `adoptRules` in
[processor.go](../pkg/processor/processor.go), and the reload tests in
[processor_test.go](../pkg/processor/processor_test.go).

### Temporal absorption after a reload

The reload path is intended to preserve known incidents, and time-only
matchers are part of that preservation by design. This section explains what
`adoptRules` regenerates for each surviving incident, why a re-firing alert
can rejoin its old incident against the new rules, when the window expires,
and how to make the outcome predictable when that matters.

#### What the reload regenerates

When a valid rule change is adopted, the processor rebuilds its matcher
collection from the **currently firing alerts only** (the assignments
recorded in the last processing pass). For each incident that still has
firing alerts, the replacement collection receives:

- the label selectors the **new** rules produce for those firing alerts,
  anchored to the incident's existing ID — so alerts that were already firing
  keep their incident even when the new rules would group them elsewhere;
- one **temporal matcher** for each `match: {}` strategy eligible for at least
  one preserved member after priority claiming, with its reference reset to the
  reload time and no label selectors; all members are considered, equivalent
  matchers are deduplicated, and Watchdog incidents receive none; and
- per-alert forced assignments for the firing alerts themselves, matching
  their complete labels exactly.

An alert that **resolved before the reload** has none of this protection: it
is absent from the recorded assignments, so nothing anchors it to its old
incident by label. Its only path back to the old incident is the regenerated
matcher state above.

A temporal matcher has no label selectors, so — exactly as in normal
processing — it accepts **any** alert that starts within its `within` window
of its reference time. After a reload this has a consequence worth knowing:

> **An alert that resolves before a rule change and re-fires after it can
> rejoin its old incident through the regenerated temporal window, even
> though the new rules would assign it to a different incident.** The same
> window can also absorb new, unrelated alerts while its reference remains
> within `within` of the incoming observation. Incident activity alone does not
> establish that this particular matcher's reference is advancing; see the
> [reload limits](#reload-implementation-and-limits).

#### Example 1: re-firing alert rejoining its old incident

Assume this configuration, where the custom rule groups by `node` while the
default time-only strategy remains available at the same priority:

```yaml
rules:
  - name: by-node
    priority: 100
    strategies:
      - match:
          allOf: [node]
        within: 24h
        from: start
  - name: defaults
    priority: 100
    strategies:
      - match: {}
        within: 15m
        from: start
```

Timeline of the scenario:

1. **10:00** — Alerts A (`node=worker-1`) and B (`node=worker-1`) are firing
   in incident **ID-1**. C (`node=worker-2`) is firing in incident **ID-2**.
2. **11:00** — A resolves. ID-1 survives because B is still firing.
3. **11:30** — The rules change: `by-node` is edited so that A's labels now
   group with C's, that is, into ID-2. The reload runs while B is firing, so
   ID-1 receives a regenerated temporal matcher with its reference reset to
   11:30. ID-2 receives its own temporal matcher with the same reference.
4. **11:40** — A re-fires. Under the new rules, A should join ID-2 through
   the `by-node` selector. But ID-1's temporal matcher also accepts A:
   11:40 − 11:30 = 10 minutes, within the 15-minute window, and no label
   check applies. A is now a candidate of both incidents, and the winner is
   decided by [candidate ranking](#ranking-eligible-candidates), not by
   which grouping the new rules intended.

```text
Time             10:00        11:00   11:30   11:40              11:45
                 |           |       |       |                 |
A (worker-1)     [==========]         .       [=========         |
B (worker-1)     [=========================================================]
C (worker-2)     [=========================================================]
                                     ^       x
                                     |       A re-fires 10m after the
                                     |       reload: inside ID-1's
                                     |       regenerated 15m window
                                     reload resets temporal
                                     matcher references
```

At equal priority (`100` for both rules), the tie between ID-1's temporal
matcher and ID-2's `by-node` matcher is broken by rule name, strategy order,
then temporal distance — see the ranking discussion below.

#### Example 2: absorbing an unrelated new alert

The same regenerated window captures alerts that were never part of ID-1.
Continuing from Example 1, suppose alert D (`node=worker-3`, no relation to
ID-1) starts firing at 11:38. If no other candidate outranks ID-1's temporal
matcher, D joins ID-1. With only the rules above, D has no `by-node` matcher
to claim it (no incident for `worker-3` exists yet), so the temporal matcher
of the incident with the nearest eligible reference wins (with ties depending
on iteration order). ID-1's regenerated 11:30 reference is still eligible at
11:38; B's preserved assignment alone does not advance that temporal reference.

This is the same temporal-joining behavior a fresh incident exhibits in
normal processing; the reload only re-anchors an existing incident's window
under rules that no longer define that grouping.

#### Example 3: natural expiry of the window

The absorbing window is not permanent. It expires `within` after that
matcher's reference time unless eligible updates advance the reference. It can
expire while an incident remains active through other matchers or forced IDs.

1. Suppose ID-1's temporal matcher was last updated to reference 14:00 and
   receives no further updates. Confirm this reference rather than inferring it
   from when the last alert resolved.
2. With `within: 15m`, any alert starting after 14:15 can no longer join
   ID-1 through that matcher.
3. If A re-fires at 15:00, it cannot use that temporal window. Normal candidate
   selection applies unless an exact-label forced assignment still covers A.

Note that matcher state is retained in memory beyond the matching window
(see [retention and pruning](#retention-and-pruning)); retention keeps the
matcher eligible for pruning, while `within` alone decides whether an
incoming alert can still match it.

#### Ranking and predictability

Two properties of [candidate ranking](#ranking-eligible-candidates) make
the outcome of such contention less predictable:

- A time-only matcher competes on equal footing with label-based matchers.
  Only a strictly better `priority` (or a
  [priority claim](#priority-claims-the-whole-grouping)) reliably makes the
  label-based grouping win; at equal priority the rule name, strategy order,
  and temporal distance decide. In Example 1, both rules ship at
  `priority: 100`, so the winner is decided by rule name (`by-node` sorts
  before `defaults`) — not by the semantic fact that one matcher checks
  labels and the other does not.
- When candidates tie on all criteria, the winner depends on internal
  iteration order, which is not deterministic. A re-firing alert can join
  either incident across otherwise identical runs. In Example 1, if both
  temporal matchers of ID-1 and ID-2 had the same reference time, the winner
  would effectively be random.

#### Making reassignment predictable

This behavior follows the processor's general principle of stability over
reclassification: a rule change is not a request to move alerts between
existing incidents. When predictable reassignment after a rule change is
required, use one of these:

| Remedy | Effect |
|---|---|
| Lower the new grouping's `priority` below the time-only strategies it must
  override (for example `priority: 50` against the defaults' `100`). | The
  label-based matcher strictly outranks the temporal matcher, and a
  [priority claim](#priority-claims-the-whole-grouping) can veto the temporal
  capture entirely, so the re-firing alert joins the new incident. |
| Wait for natural expiry: let all alerts of the old incident resolve, then
  wait out `within` (15 minutes with the default time-only strategy) before
  the alert re-fires. | The temporal window of the old incident is no longer
  eligible, so the new rules apply. |
| Restart CHA instead of relying on live reload. | Reconstruction replays
  history under the new rules; see
  [restart and identity recovery](#restart-and-identity-recovery) for the
  guarantees and limits of that path. |

The first remedy is the only one that changes the outcome without waiting or
restarting, but note it affects grouping globally, not only this scenario:
a lower-priority time-only strategy also loses ties against the new rule
elsewhere. Prefer adjusting priorities when the whole rule set is under your
control, as with custom rules replacing the defaults.

Source: `adoptRules` and `recordAssignments` in
[processor.go](../pkg/processor/processor.go); `matches`, `bestMatch`, and
`tryMatchIntervals` in [incidents.go](../pkg/processor/incidents.go).

## Restart and identity recovery

Restart reconstruction uses `ALERTS` firing history and
`cluster_health_components_map` assignment history; it does not use a separate
incident database.

Initialization proceeds as follows:

1. Query both histories for the last seven days, with a one-minute query step.
2. Reconstruct alert observation intervals from the samples.
3. Compare complete historical alert labels with the source-label selectors in
   incident mappings. Correlation checks mapping times around the alert interval's
   end, with a ten-minute tolerance.
4. Recover an assignment only when the evidence identifies exactly one incident.
5. Replay observations in chronological order. A recovered assignment takes
   precedence over rule matching for the corresponding labels and time range.
   Actual coverage of an observation's start wins over another firing episode's
   tolerance window. If no interval covers it, the ten-minute tolerance is used
   only when the candidates identify one incident. Conflicting IDs are not forced;
   other observations use the configured rules.
6. Reconcile remaining matcher IDs against historical mappings. IDs established
   by recovered assignments are exempt from this remapping.
7. Install the completed grouping collection and resume live processing.

During replay, each recovered member can add a missing eligible temporal matcher,
not only the member that first creates the incident's root. Equivalent matchers
are reused without resetting their references. A new matcher's times come from
its first eligible historical observation, not the restart time; no future
member's matcher is installed before that member is replayed. Live root lookups
do not repeat this seeding or recreate pruned temporal matchers. This aligns
matcher eligibility with reload without changing the
[known forced-assignment timeline limitation](#reload-implementation-and-limits).

Source: `InitGroupsCollection` in [processor.go](../pkg/processor/processor.go),
and `correlateHistoricalAssignments`, `forcedAssignment`, and `UpdateGroupUUIDs`
in [incidents.go](../pkg/processor/incidents.go).

### Recovery evidence is lossy

The exported metric retains namespace, alert name, severity, and labels used for
component matching, not every original alert label. For example, `node` may be
absent. See `getLabelsSubset` in [types.go](../pkg/processor/types.go).

If two simultaneous alerts have identical exported source labels but belong to
different incidents, neither receives a forced assignment. Normal grouping and
subsequent matcher-ID reconciliation apply, so **original IDs are not guaranteed**.
Missing or expired history also prevents reliable recovery; a longer query horizon
cannot recreate data the backend no longer has.

**Both limitations predate configurable rules.** The earlier implementation exported
the same restricted labels and selected the first matching historical incident
without checking uniqueness. The new correlation step adds unambiguous forced
assignments before that existing reconciliation path; it does not eliminate all
ambiguity. Custom rules can expose the problem by separating alerts using a label
such as `node` that their mappings omit. See `correlateHistoricalAssignments` and
`previousIncidentsMatcher.match` in [incidents.go](../pkg/processor/incidents.go).

`TestRestartAfterRuleChangePreservesAssignments` in
[processor_test.go](../pkg/processor/processor_test.go) covers recovery of ID-123
for the [rule-change example](#non-retroactive-rule-changes) with unambiguous history.
It does not establish recovery for ambiguous mappings or arbitrary label changes.

Chronological replay matters: preloading matchers from later, disjoint
observations could change which candidates were eligible for an earlier alert.

## Seven-day horizon and pruning

Three different time concepts apply:

| Concept | Behavior |
|---|---|
| Matching window | Each strategy requires `0 < within <= 168h`; the upper boundary is inclusive. |
| Historical query horizon | Startup requests the last seven days. Live reload currently does not repeat this query. |
| Incident lifetime | Not capped at seven days; recent observations can keep an older incident eligible. |

[Time-reference examples](#understanding-from-start-and-from-end) explain how
windows move; [candidate selection](#ranking-eligible-candidates) defines the
eligibility checks. Retention below determines when matcher state is removed,
not whether an incoming alert may match it.

### Retention and pruning

Pruning removes old matchers from memory. Retention is measured from the same
strategy-specific reference used for matching:

- Exact strategies retain state for at least `max(120h, within)`. Alternatives
  sharing a timeline within one rule (same `from` and exclusions) all use the
  longest retention among them. A `24h` exact strategy paired with a `168h` exact
  fallback therefore survives for `168h`, so a fallback hit can restore its
  recent-exact precedence.
- Other strategies retain state for `max(24h, within)`.
- State is removed only after that retention period has elapsed.

Retained state does not extend matching beyond `within`. Using the end reference
for end-anchored strategies prevents an old start timestamp from discarding a
matcher whose end is still recent. See retention setup in
[rules.go](../pkg/processor/rules.go) and `PruneGroups` in
[incidents.go](../pkg/processor/incidents.go).

### Recovery example

Assume a `168h` node strategy and sufficient, unambiguous history:

1. Six days ago, alert A on worker-1 created ID-123 and then resolved.
2. Today, alert B on worker-1 arrives within the strategy's window.
3. An uninterrupted process can match B to ID-123 using the retained candidate.
4. After a restart, seven-day loading can recover ID-123 and reconstruct its
   candidate, allowing B to join it as well.

An incident created ten days ago can similarly retain its ID through recent
observations. Its original creation need not fall inside the query horizon.
The startup horizon is defined in [server.go](../pkg/server/server.go).

## Verification and compatibility

### Automated coverage

The following are existing tests, not a claim that every lifecycle scenario is
covered or that cluster-level verification has passed:

| Area | Test references |
|---|---|
| Parsing, exclusions, priority, windows, shared exact timelines | `TestParseRuleValidation`, `TestExcludedAlertsCannotMatchExistingFuzzyMatcher`, `TestRulePriorityPrecedesStrategyOrder`, `TestRuleWindowConfiguration`, `TestRuleWindowMaximum`, `TestExactFallbackKeepsLatestObservation` in [rules_schema_test.go](../pkg/processor/rules_schema_test.go) |
| Priority claiming the whole grouping | `TestRulePriorityClaimsNewAlertsOverLowerPriorityMatchers` in [processor_test.go](../pkg/processor/processor_test.go) |
| Mandatory labels and batch grouping | `TestAllOfRequiresEveryLabel`, `TestRulesOverrideInitialBatchGrouping` in [rules_test.go](../pkg/processor/rules_test.go); `TestWatchdogSafeguardSeparatesUnmatchedAlerts` in [rules_schema_test.go](../pkg/processor/rules_schema_test.go) |
| Last-valid configuration and namespace selection | `TestRulesWatcherStartRequiresValidRules`, `TestRulesWatcherRebuildInvalidatesChangedDefinitions`, `TestRulesWatcherObservesUpdatesAndDeletion`, `TestRulesWatcherKeepsSnapshotOnFractionalPriority`, `TestRulesNamespacePrecedence` in [rules_watcher_test.go](../pkg/processor/rules_watcher_test.go) |
| YAML priority scalars and matcher reuse | `TestParseRulesConfigPriority`, `TestLabelMatcherReuseAcrossBatches` in [rules_schema_test.go](../pkg/processor/rules_schema_test.go) |
| Reload and historical identity | `TestProcessorReloadsMatchersOnRuleChange`, `TestProcessorReloadAfterEmptyPoll`, `TestAdoptRulesDeduplicatesLabelMatchers`, `TestProcessorReloadKeepsAssignmentsWhenExclusionRemoved`, `TestProcessorFailedReloadDoesNotPublishPartialState`, `TestRestartAfterRuleChangePreservesAssignments`, `TestHistoricalAssignmentCorrelation` in [processor_test.go](../pkg/processor/processor_test.go) |
| Poll-to-poll identity and historical interval selection | `TestProcessorPreservesNewAssignmentsAfterReload`, `TestProcessorAssignmentMemoScope`, `TestProcessorLiveAssignmentPrecedesOlderHistory`, `TestRestartPrefersActualAssignmentInterval`, `TestForcedAssignmentPrefersCoverageAndRejectsAmbiguity` in [identity_test.go](../pkg/processor/identity_test.go) |
| Mixed-member reload and recovery | `TestAdoptRulesUsesAllMembersForTemporalMatchers` in [processor_test.go](../pkg/processor/processor_test.go); `TestRestartUsesAllMembersForTemporalMatchers` in [recovery_test.go](../pkg/processor/recovery_test.go), including Watchdog, historical references, window boundaries and live reuse after pruning |
| Duplicate-name rejection | `TestParseRulesConfigRejectsDuplicateNames` in [rules_schema_test.go](../pkg/processor/rules_schema_test.go); `TestRulesWatcherKeepsSnapshotOnDuplicateNames` in [rules_watcher_test.go](../pkg/processor/rules_watcher_test.go) |
| Exact retention beyond five days | `TestExactFallbackBeyondFiveDaysRestoresRecentPrecedence`, `TestExactStrategyRetentionIsScoped` in [rules_schema_test.go](../pkg/processor/rules_schema_test.go) |
| Dedicated-cluster reload and restoration | [rules_reload_test.go](../test/integration/tests/rules_reload_test.go); new-alert adoption probe plus independent ConfigMap restoration; see [integration setup](../test/integration/README.md#rules-reload-lifecycle) |
| Startup failure without rules | `TestStartServerFailsBeforeServingWithoutRules` in [server_test.go](../pkg/server/server_test.go) |
| Strategy-aware pruning | `TestPruningRespectsStrategyReference` in [rules_test.go](../pkg/processor/rules_test.go), `TestMatcherRetentionUsesStrategyReference` in [rules_schema_test.go](../pkg/processor/rules_schema_test.go) |

Coverage still needs to address the [known limitations](#known-limitations), rapid
successive updates, and loader failures. Isolate strategies so a fallback cannot
hide a failed condition, and test before/at/after time boundaries and matcher-update
interleavings.

### Configuration lifecycle in a real cluster

Use a dedicated test instance with controlled history and non-notifying alert
routing. Generate alerts through the existing Prometheus test source, not a new
injection API. Then:

1. Apply valid rules V1 and record incident IDs for known alerts.
2. Apply an invalid update. Verify rejection in the logs, introduce one alert,
   and resolve another. Confirm metrics continue refreshing under V1.
3. Apply valid V2 with observably different grouping. Verify new unassigned alerts
   use V2, and check existing IDs against the preservation limits above.
4. Delete only the custom ConfigMap while defaults remain valid. Introduce and
   resolve alerts again; new assignments should demonstrate defaults-only
   behavior, not V2. Existing forced assignments can retain their IDs.
5. Recreate the custom ConfigMap with valid V3. Verify new assignments demonstrate
   V3 adoption rather than continued use of defaults. Other deletion cases follow
   the [runtime table](#runtime); do not delete operator-owned defaults on a shared
   cluster.
6. Test a metadata-only update: it should not reset matcher state.
7. Restart with valid rules and populated history, including a restart after a
   rule change. Check IDs, not only group counts. Separately test missing or
   invalid initial configuration and history-loading failures.
8. Restore the instance's configuration and test resources on success or failure.

Never run this lifecycle sequence against production or a concurrently shared
backend. Readiness and HTTP success are not sufficient checks of metric freshness.
See the [integration guide](../test/integration/README.md) for setup and cleanup.

### Compatibility verification

Legacy comparison tests in [rules_test.go](../pkg/processor/rules_test.go) compare
**normalized partitions**: which alerts share an incident, independently of random
UUID values. Use partition comparisons for grouping equivalence, but compare
actual IDs when testing identity preservation. Investigate unexpected differences
rather than broadly excluding them from comparisons.

Keep the standard smoke/TLS/crashloop suite and the five long grouping scenarios:
time proximity, fuzzy namespace, fuzzy alert name, exact replay, and severity-change
subset matching. They exercise default behavior, not all custom configurations,
reloads, or multi-day boundaries. Unit tests can advance time without waiting days.

### Commands

From the repository root:

```sh
# Focused tests.
go test ./pkg/processor ./pkg/server

# Full race-enabled unit suite and Go linter.
make test
make lint

# Compile integration packages without contacting a cluster.
go test ./test/integration/... -run '^$'
```

For cluster execution, follow the [integration guide](../test/integration/README.md)
and record which checks ran or were skipped.

## Implementation map and open details

| Responsibility | Source |
|---|---|
| Schema validation, matcher generation, shared exact timelines | [rules.go](../pkg/processor/rules.go) |
| Namespace selection, ConfigMap watch, last-valid snapshot | [rules_watcher.go](../pkg/processor/rules_watcher.go) |
| Batch grouping, selection, retention, historical ID correlation | [incidents.go](../pkg/processor/incidents.go) |
| Alert-to-component mapping and exported source-label selection | [alerts.go](../pkg/processor/alerts.go), [types.go](../pkg/processor/types.go) |
| Live reload, historical loading, metric updates | [processor.go](../pkg/processor/processor.go) |
| Startup and history horizon | [server.go](../pkg/server/server.go) |
| Default configuration and permissions | [ConfigMap](../manifests/backend/09_incident_rule_defaults.yaml), [RBAC](../manifests/backend/10_incident_rule_rbac.yaml) |
| Tests | [Processor unit tests](../pkg/processor), [integration guide](../test/integration/README.md) |

Open work is summarized under [known limitations](#known-limitations), with details
in the linked reload, recovery, selection, and verification sections.
