// Package processor contains the core logic for processing alerts and
// updating the health map metrics.
package processor

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"time"

	"github.com/openshift/cluster-health-analyzer/pkg/alertmanager"
	"github.com/openshift/cluster-health-analyzer/pkg/common"
	"github.com/openshift/cluster-health-analyzer/pkg/prom"
	"github.com/prometheus/alertmanager/api/v2/models"
	"github.com/prometheus/common/model"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	ClusterHealthComponentsMap = "cluster_health_components_map"

	AlertNameLabelKey = "alertname"
)

// processor is the component responsible for continuously loading alerts from source
// and coordinates updating the exported metrics.
type processor struct {
	// healthMapMetrics maps input signal (alerts) to components, incidents
	// and normalized severity.
	healthMapMetrics prom.MetricSet

	// componentsMetrics maps components to their ranking via the metric value.
	componentsMetrics prom.MetricSet

	// groupSeverityCountMetrics exposes the current counts of group_ids by severity.
	groupSeverityCountMetrics prom.MetricSet

	// interval is the time interval between processing iterations.
	interval time.Duration

	loader           prom.Loader
	amLoader         alertmanager.Loader
	groupsCollection *GroupsCollection
	rulesSource      func() *RulesSnapshot

	// assignedAlerts preserves continuously observed identities across polls
	// and supplies the firing alerts used to rebuild matchers on reload.
	assignedAlerts []model.LabelSet
	assignedAt     time.Time
}

type ProcessorConfig struct {
	Interval        time.Duration
	PromURL         string
	AlertManagerURL string
	RulesSource     func() *RulesSnapshot
}

func NewProcessor(cfg ProcessorConfig, healthMapMetrics, componentsMetrics prom.MetricSet, groupSeverityCountMetrics prom.MetricSet) (*processor, error) {
	if cfg.RulesSource == nil {
		return nil, fmt.Errorf("IncidentRules source is required")
	}
	promLoader, err := prom.NewLoader(cfg.PromURL)
	if err != nil {
		return nil, err
	}

	amLoader, err := alertmanager.NewLoader(alertmanager.LoaderConfig{
		AlertManagerURL: cfg.AlertManagerURL,
	})
	if err != nil {
		return nil, err
	}

	return &processor{
		healthMapMetrics:          healthMapMetrics,
		componentsMetrics:         componentsMetrics,
		groupSeverityCountMetrics: groupSeverityCountMetrics,
		interval:                  cfg.Interval,
		loader:                    promLoader,
		amLoader:                  amLoader,
		rulesSource:               cfg.RulesSource,
	}, nil
}

// Start starts the processor in a goroutine and returns immediately.
func (p *processor) Start(ctx context.Context) {
	go p.Run(ctx)
}

// initGroupsCollection rebuilds the incident state after a restart, in
// memory, before the processor starts polling. It runs in three phases on a
// local collection that is only attached to the processor at the end, so a
// failure leaves the processor with no partial state.
//
//  1. Recover unambiguous alert-to-incident assignments from history
//     (correlateHistoricalAssignments): before the replay, so the replay
//     preserves those identities instead of reclassifying the alerts under
//     the current rules.
//  2. Replay the historical alerts (processHistoricalAlerts): the same
//     engine as the live loop regenerates incidents and matchers from
//     scratch under the current rules. Alerts with a recovered assignment
//     bypass rule evaluation and keep their old incident; everything else
//     is grouped anew and gets fresh UUIDs.
//  3. Reconcile UUIDs (UpdateGroupUUIDs): incidents rebuilt without a
//     recovered assignment get renamed back to their pre-restart UUID when
//     one of their matchers matches a previous incident, so group-ids stay
//     stable across restarts wherever possible.
func (p *processor) InitGroupsCollection(ctx context.Context, start, end time.Time, step time.Duration) error {
	slog.Info("Initializing groups collection", "start", start, "end", end, "step", step)
	if p.rulesSource == nil {
		return fmt.Errorf("IncidentRules source is required")
	}
	groups, err := NewGroupsCollection(p.rulesSource())
	if err != nil {
		return err
	}

	slog.Info("Loading alerts range")
	alertsRange, err := p.loader.LoadAlertsRange(ctx, start, end, step)
	if err != nil {
		return err
	}
	slog.Info("Loaded alerts range", "len", len(alertsRange))

	slog.Info("Loading health map range")
	// The health map range carries the group-ids CHA itself exported before
	// the restart: it is the only surviving record of previous incident UUIDs,
	// used both for assignment recovery and for the UUID reconciliation below.
	healthMapRV, err := p.loader.LoadVectorRange(ctx, ClusterHealthComponentsMap, start, end, step)
	if err != nil {
		return err
	}
	slog.Info("Loaded health map range", "len", len(healthMapRV))

	// Recover known assignments from history before replaying, so the replay
	// preserves them instead of reclassifying the alerts under current rules.
	slog.Info("Recovering historical assignments")
	groups.assignments = correlateHistoricalAssignments(alertsRange, healthMapRV)
	slog.Info("Recovered historical assignments", "count", len(groups.assignments))

	// Warm up the groups collection with historical alerts: replay the
	// lookback window through the live grouping engine so temporal windows
	// and matchers are current when the first live poll runs. Matchers are
	// not restored: they are regenerated from the current rules.
	slog.Info("Processing historical alerts")
	groups.processHistoricalAlerts(alertsRange)

	// Reconcile the UUIDs of incidents rebuilt by the replay (those without a
	// recovered assignment) with the pre-restart incident IDs from the health
	// map, so consumers see stable group-ids across restarts.
	slog.Info("Updating group-ids")
	groups.UpdateGroupUUIDs(healthMapRV)
	p.groupsCollection = groups

	return nil
}

// Run runs the processor and blocks until canceled via the ctx.
func (p *processor) Run(ctx context.Context) {
	// wait.Until provides the core for the repeated execution of the Process method
	wait.Until(func() {
		// wait.ExponentialBackoffWithContext provides a backoff mechanism
		// in case of errors during the Process method execution.
		err := wait.ExponentialBackoffWithContext(
			ctx,
			wait.Backoff{Duration: time.Second, Steps: 4, Factor: 1.5},
			func(ctx context.Context) (bool, error) {
				slog.Info("Start processing")

				err := p.Process(ctx)
				if err != nil {
					slog.Error("Error processing", "err", err)
					// We don't return an error here because we want to keep retrying.
					return false, nil
				}

				slog.Info("End processing")
				return true, nil
			})
		if err != nil {
			slog.Error("Error processing", "err", err)
		}
	}, p.interval, ctx.Done())
}

// dedupHealthMaps deduplicates the health maps by combining the health values.
//
// The deduplication is done by hashing the label values of the health maps.
// For duplicates, the health value is combined by taking the maximum of the two.
func dedupHealthMaps(healthMaps []ComponentHealthMap) []ComponentHealthMap {
	hashMap := make(map[uint64]ComponentHealthMap, len(healthMaps))

	for _, healthMap := range healthMaps {
		hash := healthMap.hashLabelValues()
		existing, ok := hashMap[hash]
		if ok {
			existing.Health = max(existing.Health, healthMap.Health)
		} else {
			hashMap[hash] = healthMap
		}
	}

	deduped := make([]ComponentHealthMap, 0, len(hashMap))
	for _, healthMap := range hashMap {
		deduped = append(deduped, healthMap)
	}
	return deduped
}

func (p *processor) freshAssignedAlerts(t time.Time) []model.LabelSet {
	if !t.Before(p.assignedAt) && t.Sub(p.assignedAt) <= previousIncidentsTolerance {
		return p.assignedAlerts
	}
	return nil
}

func (p *processor) assignAlertsToGroups(alerts []model.LabelSet, t time.Time) []model.LabelSet {
	var assignments map[string]string
	if fresh := p.freshAssignedAlerts(t); fresh != nil {
		assignments = make(map[string]string, len(fresh))
		for _, alert := range fresh {
			labels := maps.Clone(alert)
			delete(labels, "group_id")
			assignments[labels.String()] = string(alert["group_id"])
		}
	}
	processedAlerts := p.groupsCollection.processAlertsBatch(alerts, t, assignments)

	// Prune the groups collection to remove old groups.
	p.groupsCollection.PruneGroups(t)
	return processedAlerts
}

// recordAssignments replaces the bounded memo of the last processed poll.
func (p *processor) recordAssignments(alerts []model.LabelSet, t time.Time) {
	recorded := make([]model.LabelSet, 0, len(alerts))
	for _, alert := range alerts {
		if alert["group_id"] == "" {
			continue
		}
		recorded = append(recorded, maps.Clone(alert))
	}
	p.assignedAlerts = recorded
	p.assignedAt = t
}

// adoptRules switches to new rules without reclassifying known incidents:
// candidate matchers are regenerated from the currently assigned firing
// alerts under the new rules, and alerts that already have a group keep
// their incident. New, unassigned alerts are evaluated against the new
// rules only.
// shortcut: assignments of alerts that resolved before the rules change are
// not recovered on reload; a re-firing resolved alert can get a new incident
// until restart-time identity recovery is improved.
func (p *processor) adoptRules(rules *RulesSnapshot, t time.Time) error {
	slog.Info("IncidentRules changed, adopting new rules without reclassifying incidents")
	groups, err := NewGroupsCollection(rules)
	if err != nil {
		return err
	}
	// Anchor forced identity to the last real observation, not the reload
	// time: p.assignedAt is when the memo's alerts were last seen firing
	// (F2). freshAssignedAlerts bounds it to at most 10m before the reload.
	mt := model.TimeFromUnixNano(p.assignedAt.UnixNano())
	byID := make(map[string][]model.LabelSet)
	for _, alert := range p.freshAssignedAlerts(t) {
		id := string(alert["group_id"])
		labels := maps.Clone(alert)
		delete(labels, "group_id")
		byID[id] = append(byID[id], labels)
	}
	for id, alerts := range byID {
		// The Watchdog safeguard applies on reload too: its incident gets no
		// temporal matchers, same as newRootGroup for fresh incidents.
		watchdog := false
		for _, a := range alerts {
			if watchdogAlert(Interval{Metric: a}) {
				watchdog = true
				break
			}
		}
		// Register the incident root now: without it, forcedRoot's lazy
		// creation on the next batch would duplicate the temporal matchers
		// added below (for non-Watchdog incidents) and leave the incident
		// without the UpdateGroupUUIDs relabeling shield until then.
		if groups.forcedRoots == nil {
			groups.forcedRoots = make(map[string]*GroupMatcher)
		}
		groups.forcedRoots[id] = &GroupMatcher{
			GroupID:         id,
			RootGroupID:     id,
			matcherTimeline: &matcherTimeline{Start: mt, Modified: mt, End: mt},
		}
		for _, labels := range alerts {
			// Per-alert forced assignments keep each firing alert on its
			// incident even when the new rules would group it elsewhere
			// (for example after an exclusion is removed).
			groups.assignments = append(groups.assignments, &historicalAssignment{
				labels: maps.Clone(labels), start: mt, end: mt, id: id,
			})
			interval := Interval{Metric: labels, Start: mt, End: mt}
			matchers := rules.alertGroupMatchers(interval)
			for _, m := range rules.filterClaimedMatchers(labels, matchers) {
				m.GroupID, m.RootGroupID = id, id
				if groups.equivalentGroup(m) == nil {
					groups.AddGroup(m)
				}
			}
			if !watchdog {
				// Any eligible member may seed a temporal strategy, once per incident.
				matchers := rules.rootGroupMatchers(interval, id)
				for _, m := range rules.filterClaimedMatchers(labels, matchers) {
					if groups.equivalentGroup(m) == nil {
						groups.AddGroup(m)
					}
				}
			}
		}
	}
	p.groupsCollection = groups
	return nil
}

// Process performs a single iteration of the processor.
func (p *processor) Process(ctx context.Context) error {
	err := p.updateHealthMap(ctx)
	if err != nil {
		return err
	}

	p.updateComponentsMetrics()

	return nil
}

func (p *processor) updateHealthMap(ctx context.Context) error {
	t := time.Now()
	alerts, err := p.loadAlerts(ctx, t)
	if err != nil {
		return err
	}

	healthMap := MapAlerts(alerts)
	healthMap = dedupHealthMaps(healthMap)

	healthMapMetrics := make([]prom.Metric, 0, len(healthMap))
	for _, healthMap := range healthMap {
		healthMapMetrics = append(healthMapMetrics, prom.Metric{
			Labels: healthMap.Labels(),
			Value:  float64(healthMap.Health),
		})
	}
	p.healthMapMetrics.Update(healthMapMetrics)

	severityCountsMetrics := p.computeSeverityCountMetrics(healthMap)
	p.groupSeverityCountMetrics.Update(severityCountsMetrics)

	return nil
}

func (p *processor) loadAlerts(ctx context.Context, t time.Time) ([]model.LabelSet, error) {
	if p.rulesSource != nil {
		rules := p.rulesSource()
		if rules == nil || len(rules.rules) == 0 {
			return nil, fmt.Errorf("no valid IncidentRules loaded")
		}
		// Adoption rebuilds the collection from the recorded assignments of
		// the PREVIOUS batch. After initialization that memo is still nil:
		// adopting there would erase the recovered identities. An empty but
		// non-nil memo means recordAssignments ran, so adoption is safe.
		// A revert between polls can republish equivalent rules at a new address.
		adopt := p.groupsCollection != nil && p.assignedAlerts != nil &&
			p.groupsCollection.rules != rules && !reflect.DeepEqual(p.groupsCollection.rules, rules)
		if adopt {
			if err := p.adoptRules(rules, t); err != nil {
				return nil, fmt.Errorf("failed to adopt IncidentRules: %w", err)
			}
		}
	}
	alerts, err := p.loader.LoadQuery(ctx, `ALERTS{alertstate="firing"}`, t)
	if err != nil {
		return nil, err
	}

	if p.groupsCollection != nil {
		alerts = p.assignAlertsToGroups(alerts, t)
		p.recordAssignments(alerts, t)
	}

	alerts, err = p.evaluateSilences(alerts)
	if err != nil {
		return nil, err
	}

	return alerts, nil
}

func (p *processor) evaluateSilences(alerts []model.LabelSet) ([]model.LabelSet, error) {
	type silenceEvalGroup struct {
		groupID        string
		alertName      string
		namespace      string
		severity       string
		originalAlerts []model.LabelSet
	}

	// get all silenced alerts from alertmanager
	silenced, err := p.amLoader.SilencedAlerts()
	if err != nil {
		return nil, err
	}

	// convert slice to temporary map for better lookup
	silencedAlertsMap := make(map[string][]models.Alert, len(silenced))
	for _, silencedAlert := range silenced {
		labelKey := silencedAlert.Labels[AlertNameLabelKey]
		silencedAlertsMap[labelKey] = append(silencedAlertsMap[labelKey], silencedAlert)
	}

	// Group alerts by consolidated key
	silenceEvalGroups := make(map[string]*silenceEvalGroup)

	for _, alert := range alerts {
		key := fmt.Sprintf(
			"%s|%s|%s|%s",
			string(alert["group_id"]),
			string(alert["alertname"]),
			string(alert["namespace"]),
			string(alert["severity"]),
		)

		if group, exists := silenceEvalGroups[key]; exists {
			group.originalAlerts = append(group.originalAlerts, alert)
			continue
		}

		silenceEvalGroups[key] = &silenceEvalGroup{
			groupID:        string(alert["group_id"]),
			alertName:      string(alert["alertname"]),
			namespace:      string(alert["namespace"]),
			severity:       string(alert["severity"]),
			originalAlerts: []model.LabelSet{alert},
		}
	}

	// Evaluate silence for each group
	for _, group := range silenceEvalGroups {
		allSilenced := true
		for _, alert := range group.originalAlerts {
			if !isAlertSilenced(alert, silencedAlertsMap) {
				allSilenced = false
				break
			}
		}

		silencedValue := fmt.Sprintf("%t", allSilenced)
		for i := range group.originalAlerts {
			group.originalAlerts[i]["silenced"] = model.LabelValue(silencedValue)
		}
	}

	return alerts, nil
}

func (p *processor) computeSeverityCountMetrics(alertsHealthMap []ComponentHealthMap) []prom.Metric {
	severityCount := countSeverities(alertsHealthMap)

	metrics := make([]prom.Metric, 0, len(severityCount))
	for severity, count := range severityCount {
		metrics = append(metrics, prom.Metric{
			Labels: model.LabelSet{
				"severity": model.LabelValue(severity),
			},
			Value: float64(count),
		})
	}

	return metrics
}

func countSeverities(healthMaps []ComponentHealthMap) map[string]int {
	healthValues := getCurrentMaxHealthValues(healthMaps)
	severities := convertHealthValuesToSeverities(healthValues)

	count := make(map[string]int)
	for _, severity := range severities {
		count[severity]++
	}

	return count
}

func getCurrentMaxHealthValues(healthMaps []ComponentHealthMap) map[string]HealthValue {
	healthValues := make(map[string]HealthValue)
	for _, alert := range healthMaps {
		groupID := alert.GroupId
		if groupID == "" {
			continue
		}
		healthValues[groupID] = max(healthValues[groupID], alert.Health)
	}
	return healthValues
}

func convertHealthValuesToSeverities(healthValues map[string]HealthValue) []string {
	severities := make([]string, 0, len(healthValues))
	for _, health := range healthValues {
		severities = append(severities, health.String())
	}
	return severities
}

func (p *processor) updateComponentsMetrics() {
	ranks := BuildComponentRanks()

	metrics := make([]prom.Metric, 0)
	for _, r := range ranks {
		metrics = append(metrics, prom.Metric{
			Labels: model.LabelSet{
				"layer":     model.LabelValue(r.Layer),
				"component": model.LabelValue(r.Component),
			},
			Value: float64(r.Rank),
		})
	}
	p.componentsMetrics.Update(metrics)
}

func isAlertSilenced(alert model.LabelSet, silences map[string][]models.Alert) bool {
	alertName := string(alert[AlertNameLabelKey])
	silencedAlerts, nameIsSilenced := silences[alertName]
	if !nameIsSilenced {
		return false
	}
	// An `alertname` can apply to multiple alerts with different labels.
	// We must iterate through the labels of each alert with the same `alertname`
	// to find the specific silence that applies.
	// For example, `{alertname="Alert1", namespace="foo"}` and
	// `{alertname="Alert1", namespace="bar"}` are distinct alerts.
	// A silence on `{alertname="Alert1", namespace="foo"}` will only silence the first alert.
	for _, silencedAlert := range silencedAlerts {
		// Convert silence labels to model.LabelSet
		silenceLabels := make(model.LabelSet)
		for k, v := range silencedAlert.Labels {
			silenceLabels[model.LabelName(k)] = model.LabelValue(v)
		}
		// Use LabelsIntersectionMatcher to check for an equal intersection between the silence and the alert
		matcher := common.LabelsIntersectionMatcher{Labels: silenceLabels}
		match, _ := matcher.Matches(alert)
		if match {
			return true
		}
	}
	return false
}

type ComponentRank struct {
	Layer     string
	Component string
	Rank      int
}

func BuildComponentRanks() []ComponentRank {
	components := make(map[string]ComponentRank)
	components["compute"] = ComponentRank{Layer: "compute", Component: "compute", Rank: 1}

	for i, m := range coreMatchers {
		components[m.component] = ComponentRank{Layer: "core", Component: m.component, Rank: 10 + i*5}
	}

	for i, m := range workloadMatchers {
		components[m.component] = ComponentRank{Layer: "workload", Component: m.component, Rank: 1000 + i*5}
	}

	ret := make([]ComponentRank, 0, len(components))
	for _, c := range components {
		ret = append(ret, c)
	}
	return ret
}
