package processor

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"

	"github.com/openshift/cluster-health-analyzer/pkg/common"
	"github.com/openshift/cluster-health-analyzer/pkg/prom"
)

type Interval struct {
	Metric model.LabelSet
	Start  model.Time
	End    model.Time
}

func (i Interval) String() string {
	return fmt.Sprintf("(%s -> %s): %s", i.Start.Time(), i.End.Time(), i.Metric)
}

type GroupedInterval struct {
	Interval
	GroupMatcher *GroupMatcher
}

func (gi GroupedInterval) String() string {
	return fmt.Sprintf("%s: %s", gi.GroupMatcher.RootGroupID, gi.Interval)
}

type Change struct {
	Timestamp model.Time
	Intervals []Interval
}

func (c Change) String() string {
	var str string
	str += fmt.Sprintf("Timestamp: %s\n", c.Timestamp.Time())
	for _, i := range c.Intervals {
		str += fmt.Sprintln(i)
	}
	return str
}

type ChangeSet []Change

func MetricsIntervals(rangeVector prom.RangeVector) []Interval {
	if len(rangeVector) == 0 {
		return nil
	}
	step := rangeVector[0].Step

	ret := make([]Interval, 0)
	for _, r := range rangeVector {
		if len(r.Samples) == 0 {
			continue
		}
		start := r.Samples[0].Timestamp
		end := start

		for i := 1; i < len(r.Samples); i++ {
			sample := r.Samples[i]
			if sample.Timestamp.Sub(end) > step {
				// The end of the previous interval.
				ret = append(ret, Interval{Metric: r.Metric, Start: start, End: end})
				// Start of the new interval.
				start = sample.Timestamp
				end = start
			} else {
				// Current interval continues.
				end = sample.Timestamp
			}
		}
		// The last interval.
		ret = append(ret, Interval{Metric: r.Metric, Start: start, End: end})
	}
	return ret
}

// MetricsChanges returns a list of changes in the alerts.
//
// The changes are grouped by the timestamp of the change and sorted
// by the timestamp.
func MetricsChanges(rangeVector prom.RangeVector) ChangeSet {
	intervals := MetricsIntervals(rangeVector)
	if len(intervals) == 0 {
		return nil
	}

	var ret ChangeSet

	sort.Slice(intervals, func(i, j int) bool {
		return intervals[i].Start.Before(intervals[j].Start)
	})
	currGroup := make([]Interval, 0)
	currTime := intervals[0].Start

	for _, i := range intervals {
		if currTime == i.Start {
			// The same start - group together.
			currGroup = append(currGroup, i)
		} else {
			// Different start: save the current group and start a new one.
			ret = append(ret, Change{Timestamp: currTime, Intervals: currGroup})

			currGroup = []Interval{i}
			currTime = i.Start
		}
	}
	// Save the last group.
	ret = append(ret, Change{Timestamp: currTime, Intervals: currGroup})
	return ret
}

func (ch ChangeSet) String() string {
	var str string
	for i, c := range ch {
		if i > 0 {
			str += "\n"
		}
		str += c.String()
	}
	return str
}

// Group Matchers

type matcherTimeline struct {
	Start    model.Time
	Modified model.Time
	End      model.Time
}

type GroupMatcher struct {
	*matcherTimeline
	GroupID     string
	RootGroupID string

	Matchers []common.LabelsSubsetMatcher
	strategy *parsedStrategy
}

func (g GroupMatcher) String() string {
	return fmt.Sprintf("GroupID: %s, RootGroupID: %s, Start: %s, Modified: %s, End: %s, Matchers: %v",
		g.GroupID, g.RootGroupID, g.Start.Time(), g.Modified.Time(), g.End.Time(), g.Matchers)
}

type match struct {
	GroupMatcher *GroupMatcher
	TimeDist     time.Duration
}

// referenceTime is the anchor the retention window is measured against.
//
// "end" strategy: the window slides with every new alert — the anchor is the
// last time the group fired (g.End), so a steady stream of matching alerts
// keeps the incident alive indefinitely.
//
// "start" strategy: the anchor is the Modified timestamp, which update()
// advances to the Start of each new incoming alert. Because alert start times
// typically reset with each firing cycle (for: + resolved gaps), the window is
// effectively measured from when the *newest* firing began, not from when the
// alert last fired. This makes "start" expire incidents sooner: an alert that
// has been firing for hours contributes only its start time, not its end.
func (g *GroupMatcher) referenceTime() model.Time {
	if g.strategy.From == windowFromEnd {
		return g.End
	}
	return g.Modified
}

func (g *GroupMatcher) update(interval Interval) {
	if g.strategy != nil && g.strategy.From == windowFromStart {
		g.Modified = interval.Start
	}
	g.End = max(g.End, interval.End)
}

func (g *GroupMatcher) expandsMatchers() bool {
	return g.strategy == nil || g.strategy.Expand
}

func watchdogAlert(i Interval) bool {
	return i.Metric["alertname"] == "Watchdog" &&
		i.Metric["namespace"] == "openshift-monitoring"
}

// GroupsCollection requires NewGroupsCollection; matcher definitions have no implicit defaults.
type GroupsCollection struct {
	// Groups is the shared registry of matchers of ALL live
	// incidents, from every incident mixed together: an incident is not an
	// object but the set of matchers sharing its RootGroupID. bestMatch
	// searches across all of them to decide which incident an alert joins.
	Groups []*GroupMatcher

	// rules is the rule snapshot this collection was built with; loadAlerts
	// compares it by pointer against the watcher's current snapshot to detect
	// when the rules changed and adoptRules must run.
	rules *RulesSnapshot

	// assignments holds alert-to-incident assignments recovered from
	// history (restart recovery) or preserved across a rules reload
	// (adoptRules). An alert matching an assignment keeps its incident even
	// when the current rules would group it differently: the assignment is
	// immutable and takes precedence over rule evaluation. This is plain
	// data only; the live root matcher is materialized lazily in forcedRoots.
	assignments []*historicalAssignment

	// forcedRoots holds the materialized root matchers of incidents with
	// externally imposed identity, keyed by incident ID. It is written by
	// forcedRoot (lazily, on the first appearance of an assigned alert in a
	// batch, when the real interval is known) and by adoptRules (eagerly, so
	// the lazy path neither duplicates temporal matchers nor leaves the
	// incident without the relabeling shield). Entries exempt an incident
	// from UUID relabeling in UpdateGroupUUIDs.
	forcedRoots map[string]*GroupMatcher

	// Only historical replay may seed missing temporal strategies on cached roots.
	replayingHistory bool
}

func (gc *GroupsCollection) AddGroup(g *GroupMatcher) {
	gc.Groups = append(gc.Groups, g)
}

func (gc *GroupsCollection) ProcessIntervalsBatch(intervals []Interval) []GroupedInterval {
	return gc.processIntervalsBatch(intervals, nil)
}

func (gc *GroupsCollection) processIntervalsBatch(intervals []Interval, assignments map[string]string) []GroupedInterval {
	slog.Info("Processing", "intervals", len(intervals), "groups", len(gc.Groups))
	groupedIntervals, unmatched := gc.tryMatchIntervals(intervals, assignments)

	if len(unmatched) > 0 {
		// Create new groups for the unmatched intervals.
		newGroupedIntervals := gc.addIntervalsGroups(unmatched, nil)
		groupedIntervals = append(groupedIntervals, newGroupedIntervals...)
	}

	return groupedIntervals
}

func (gc *GroupsCollection) processHistoricalAlerts(alertsRange prom.RangeVector) {
	gc.replayingHistory = true
	defer func() { gc.replayingHistory = false }()
	changes := MetricsChanges(alertsRange)

	for _, change := range changes {
		gc.ProcessIntervalsBatch(change.Intervals)
	}
}

func (gc *GroupsCollection) ProcessAlertsBatch(alerts []model.LabelSet, timestamp time.Time) []model.LabelSet {
	return gc.processAlertsBatch(alerts, timestamp, nil)
}

func (gc *GroupsCollection) processAlertsBatch(alerts []model.LabelSet, timestamp time.Time, assignments map[string]string) []model.LabelSet {
	modelT := model.TimeFromUnixNano(timestamp.UnixNano())

	intervals := make([]Interval, 0, len(alerts))
	for _, a := range alerts {
		intervals = append(intervals, Interval{
			Metric: a,
			Start:  modelT,
			End:    modelT,
		})
	}

	groupedIntervals := gc.processIntervalsBatch(intervals, assignments)

	ret := make([]model.LabelSet, 0, len(alerts))
	for _, gi := range groupedIntervals {
		alert := gi.Metric
		if gi.GroupMatcher != nil {
			alert["group_id"] = model.LabelValue(gi.GroupMatcher.RootGroupID)
		}
		ret = append(ret, alert)
	}
	return ret
}

// PruneGroups removes matchers whose retention since the strategy's
// reference time has expired. Retention is measured from the reference time
// (Modified for start-anchored, End for end-anchored strategies), so an
// end-anchored matcher with a recent end survives even if its modified time
// is old.
func (gc *GroupsCollection) PruneGroups(t time.Time) {
	mt := model.TimeFromUnixNano(t.UnixNano())
	gc.Groups = slices.DeleteFunc(gc.Groups, func(g *GroupMatcher) bool {
		return mt.Sub(g.referenceTime()) > g.strategy.Retention
	})
}

func (gc *GroupsCollection) tryMatchIntervals(intervals []Interval, assignments map[string]string) ([]GroupedInterval, []Interval) {
	var ret []GroupedInterval
	applyMatch := func(i Interval, matchedGroup *GroupMatcher) {
		matchedGroup.update(i)
		ret = append(ret, gc.addIntervalsGroups([]Interval{i}, matchedGroup)...)
	}

	// Refresh known members before new alerts consult the shared matchers.
	var deferred []Interval
	for _, i := range intervals {
		var id string
		if assignments != nil {
			id = assignments[i.Metric.String()]
		}
		if root := gc.forcedAssignment(i, id); root != nil {
			applyMatch(i, root)
			continue
		}
		if id == "" {
			deferred = append(deferred, i)
			continue
		}
		// Keep the identity, but update a real eligible matcher when one exists.
		matchedGroup := gc.bestMatch(i, id)
		if matchedGroup == nil {
			matchedGroup = &GroupMatcher{
				GroupID: id, RootGroupID: id,
				matcherTimeline: &matcherTimeline{Start: i.Start, Modified: i.Start, End: i.End},
			}
		}
		applyMatch(i, matchedGroup)
	}

	unmatched := deferred[:0]
	for _, i := range deferred {
		if match := gc.bestMatch(i, ""); match != nil {
			applyMatch(i, match)
		} else {
			unmatched = append(unmatched, i)
		}
	}
	return ret, unmatched
}

func (gc *GroupsCollection) newRootGroup(i Interval, inactive bool) *GroupMatcher {
	rootGroupID := uuid.New().String()

	ret := GroupMatcher{
		GroupID:         rootGroupID,
		RootGroupID:     rootGroupID,
		matcherTimeline: &matcherTimeline{Start: i.Start, Modified: i.Start, End: i.End},
	}
	if !inactive {
		matchers := gc.rules.rootGroupMatchers(i, rootGroupID)
		for _, matcher := range gc.rules.filterClaimedMatchers(i.Metric, matchers) {
			gc.AddGroup(matcher)
		}
	}
	return &ret
}

// equivalentGroup returns the existing matcher that covers the same
// selectors and incident as g, or nil. Regenerated matchers can refresh it
// instead of being added again on every batch.
func (gc *GroupsCollection) equivalentGroup(g *GroupMatcher) *GroupMatcher {
	for _, existing := range gc.Groups {
		if existing.strategy != g.strategy || existing.RootGroupID != g.RootGroupID || len(existing.Matchers) != len(g.Matchers) {
			continue
		}
		if slices.EqualFunc(existing.Matchers, g.Matchers, func(a, b common.LabelsSubsetMatcher) bool {
			return a.Equals(b)
		}) {
			return existing
		}
	}
	return nil
}

func (gc *GroupsCollection) addIntervalsGroups(intervals []Interval, groupMatcher *GroupMatcher) []GroupedInterval {
	if len(intervals) == 0 {
		return nil
	}
	newGc := &GroupsCollection{rules: gc.rules}

	isWatchdogGroup := false
	for _, i := range intervals {
		if watchdogAlert(i) {
			isWatchdogGroup = true
			break
		}
	}

	ret := make([]GroupedInterval, 0, len(intervals))
	for _, i := range intervals {
		var iGroupMatcher *GroupMatcher
		iGroupMatcher = groupMatcher

		if iGroupMatcher == nil {
			// Rules prevail over batching: each unmatched alert is evaluated
			// on its own, including against candidates created earlier in
			// this batch. Batch membership alone never groups alerts.
			iGroupMatcher = newGc.bestMatch(i, "")
		}

		if iGroupMatcher == nil {
			iGroupMatcher = newGc.newRootGroup(i, isWatchdogGroup)
		}
		// A same-batch match must extend the selected matcher's window just
		// like a cross-batch match in tryMatchIntervals does; label-matcher
		// expansion below is independent of keeping the timeline current.
		iGroupMatcher.update(i)

		if iGroupMatcher.expandsMatchers() {
			matchers := gc.rules.alertGroupMatchers(i)
			for _, g := range gc.rules.filterClaimedMatchers(i.Metric, matchers) {
				g.RootGroupID = iGroupMatcher.RootGroupID
				// Reuse both registered matchers and candidates from this batch.
				existing := gc.equivalentGroup(g)
				if existing == nil {
					existing = newGc.equivalentGroup(g)
				}
				if existing != nil {
					existing.update(i)
				} else {
					newGc.AddGroup(g)
				}
			}
		}

		ret = append(ret, GroupedInterval{i, iGroupMatcher})
	}
	for _, g := range newGc.Groups {
		gc.AddGroup(g)
	}
	return ret
}

func (gc *GroupsCollection) bestMatch(interval Interval, rootGroupID string) *GroupMatcher {
	matches := gc.matches(interval, rootGroupID)
	if len(matches) == 0 {
		return nil
	}
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i].GroupMatcher.strategy, matches[j].GroupMatcher.strategy
		if a.Priority != b.Priority {
			return a.Priority < b.Priority
		}
		if a.RuleName != b.RuleName {
			return a.RuleName < b.RuleName
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return matches[i].TimeDist < matches[j].TimeDist
	})
	winner := matches[0].GroupMatcher
	if claim, ok := gc.rules.claimingPriority(interval.Metric); ok && winner.strategy.Priority > claim {
		// A higher-priority rule claims this alert by labels: matchers from
		// lower-priority rules must not capture it, so it starts a new
		// incident under the claiming rule instead.
		return nil
	}
	return winner
}

func (gc *GroupsCollection) matches(interval Interval, rootGroupID string) []match {
	var ret []match
	for _, g := range gc.Groups {
		if rootGroupID != "" && g.RootGroupID != rootGroupID {
			continue
		}
		if interval.Start < g.Start {
			continue
		}
		timeDist := interval.Start.Sub(g.referenceTime())
		if timeDist > g.strategy.Within || !g.strategy.allows(interval.Metric) {
			continue
		}
		// A matcher without label selectors accepts any alert within its window.
		if len(g.Matchers) == 0 {
			ret = append(ret, match{g, timeDist})
			continue
		}
		for _, matcher := range g.Matchers {
			if matched, _ := matcher.Matches(interval.Metric); matched {
				ret = append(ret, match{g, timeDist})
				break
			}
		}
	}
	return ret
}

/// Previous Incidents Matcher
///
/// The previous incidents matcher is used to match the current groups
/// with the previous incidents. This allows preserving the group UUIDs
/// after the restart of the analyzer.

// historicalAssignment records an unambiguous alert-to-incident assignment
// recovered from history: an alert with these labels, observed within this
// time range, belonged to the incident with this ID.
type historicalAssignment struct {
	labels model.LabelSet
	start  model.Time
	end    model.Time
	id     string
}

// correlateHistoricalAssignments recovers alert-to-incident assignments by
// correlating the complete labels of historical alerts with the exported
// incident mappings. The mappings retain only a projection of the alert
// labels, so an alert is assigned only when the evidence is unambiguous:
// when several incidents match the same labels and time range, the alert is
// left to the regular rules instead of receiving an arbitrary ID.
func correlateHistoricalAssignments(alertsRange, healthMapRV prom.RangeVector) []*historicalAssignment {
	if len(healthMapRV) == 0 {
		return nil
	}
	prevIncidents := newPreviousIncidentsMatcher(healthMapRV)
	var assignments []*historicalAssignment
	for _, interval := range MetricsIntervals(alertsRange) {
		ids := make(map[string]struct{})
		for _, candidate := range prevIncidents.atTime(interval.End) {
			if matched, _ := candidate.matcher.Matches(interval.Metric); matched {
				ids[candidate.uuid] = struct{}{}
			}
		}
		if len(ids) != 1 {
			continue
		}
		for id := range ids {
			assignments = append(assignments, &historicalAssignment{
				labels: interval.Metric, start: interval.Start, end: interval.End, id: id,
			})
		}
	}
	return assignments
}

// forcedAssignment returns the root matcher of the incident an alert was
// historically assigned to, or nil when no recovered assignment covers the
// interval.
func (gc *GroupsCollection) forcedAssignment(i Interval, rootGroupID string) *GroupMatcher {
	// Actual coverage wins over another firing episode's tolerance window.
	for _, tolerance := range []time.Duration{0, previousIncidentsTolerance} {
		var assignment *historicalAssignment
		for _, a := range gc.assignments {
			if rootGroupID != "" && a.id != rootGroupID {
				continue
			}
			if !maps.Equal(a.labels, i.Metric) || i.Start < a.start.Add(-tolerance) || i.Start > a.end.Add(tolerance) {
				continue
			}
			if assignment != nil && assignment.id != a.id {
				return nil
			}
			assignment = a
		}
		if assignment != nil {
			// Continuous observations extend only the selected assignment.
			assignment.end = max(assignment.end, i.End)
			return gc.forcedRoot(assignment.id, i)
		}
	}
	return nil
}

// TODO: rename to materializeForcedRoot (or similar): the current name describes
// the input, not the operation, and collides with the forcedRoots field. The
// method is a cache lookup + lazy root creation + temporal matcher addition.
// forcedRoot returns the shared root matcher for a recovered incident ID,
// creating it on first use. During replay, later members may seed temporal
// strategies that the first member's priority claim prevented. Live lookups
// only reuse the root, so they cannot reset windows or recreate pruned matchers.
func (gc *GroupsCollection) forcedRoot(id string, i Interval) *GroupMatcher {
	root := gc.forcedRoots[id]
	if root != nil && !gc.replayingHistory {
		return root
	}
	if root == nil {
		if gc.forcedRoots == nil {
			gc.forcedRoots = make(map[string]*GroupMatcher)
		}
		root = &GroupMatcher{
			GroupID:         id,
			RootGroupID:     id,
			matcherTimeline: &matcherTimeline{Start: i.Start, Modified: i.Start, End: i.End},
		}
		gc.forcedRoots[id] = root
	}
	// Like reload, suppress temporal matchers for the whole Watchdog incident.
	if watchdogAlert(i) || slices.ContainsFunc(gc.assignments, func(a *historicalAssignment) bool {
		return a.id == id && watchdogAlert(Interval{Metric: a.labels})
	}) {
		return root
	}
	matchers := gc.rules.rootGroupMatchers(i, id)
	for _, m := range gc.rules.filterClaimedMatchers(i.Metric, matchers) {
		if gc.equivalentGroup(m) == nil {
			gc.AddGroup(m)
		}
	}
	return root
}

type previousIncident struct {
	matcher *common.LabelsSubsetMatcher
	uuid    string
	start   model.Time
	end     model.Time
}

const previousIncidentsTolerance = 10 * time.Minute

type previousIncidentsMatcher struct {
	incidentsByStart []*previousIncident
	tolerance        time.Duration
}

func (pim *previousIncidentsMatcher) atTime(t model.Time) []*previousIncident {
	ret := make([]*previousIncident, 0)
	// Add some tolerance when comparing the start time.
	startT := t.Add(pim.tolerance)
	// For end time, subtract the tolerance, in case the incident ended
	// before the current time.
	endT := t.Add(-pim.tolerance)

	startIdx := sort.Search(len(pim.incidentsByStart), func(i int) bool {
		// find first incident that started after the given time.
		return !pim.incidentsByStart[i].start.Before(startT)
	})
	// We want to include the incident that started just before the current time.
	startIdx = max(0, startIdx)
	for i := 0; i < startIdx; i++ {
		incident := pim.incidentsByStart[i]
		if incident.end.After(endT) {
			ret = append(ret, incident)
		}
	}

	return ret
}

func (pim *previousIncidentsMatcher) match(labels model.LabelSet, time model.Time) *previousIncident {
	candidates := pim.atTime(time)

	for _, c := range candidates {
		ok, _ := c.matcher.Matches(labels)

		if ok {
			return c
		}
	}
	return nil
}

func newPreviousIncidentsMatcher(healthMapRV prom.RangeVector) *previousIncidentsMatcher {
	componentsMapChanges := MetricsChanges(healthMapRV)
	prevIncidents := make([]*previousIncident, 0, len(componentsMapChanges))
	for _, change := range componentsMapChanges {
		for _, interval := range change.Intervals {
			labels := interval.Metric
			prevIncidents = append(prevIncidents, &previousIncident{
				matcher: &common.LabelsSubsetMatcher{Labels: common.SrcLabels(model.Metric(labels))},
				uuid:    string(labels["group_id"]),
				start:   interval.Start,
				end:     interval.End,
			})
		}
	}

	incidentsByStart := slices.Clone(prevIncidents)
	sort.Slice(incidentsByStart, func(i, j int) bool {
		return incidentsByStart[i].start.Before(incidentsByStart[j].start)
	})

	return &previousIncidentsMatcher{
		incidentsByStart: incidentsByStart,
		tolerance:        previousIncidentsTolerance,
	}
}

func (gc *GroupsCollection) UpdateGroupUUIDs(healthMapRV prom.RangeVector) {
	unmappedGroups := make(map[string][]*GroupMatcher)
	mappedGroupIDs := make(map[string]struct{})

	// Prepare map of groups by the root group ID.
	for _, g := range gc.Groups {
		groups, ok := unmappedGroups[g.RootGroupID]
		if !ok {
			unmappedGroups[g.RootGroupID] = []*GroupMatcher{g}
		} else {
			unmappedGroups[g.RootGroupID] = append(groups, g)
		}
	}

	prevIncidentsMatcher := newPreviousIncidentsMatcher(healthMapRV)

	for _, g := range gc.Groups {
		// Groups with a recovered assignment already carry their authoritative
		// ID and must not be relabeled by matcher overlap.
		if _, forced := gc.forcedRoots[g.RootGroupID]; forced {
			continue
		}
		// Check if the group is still unmapped.
		if _, ok := unmappedGroups[g.RootGroupID]; !ok {
			continue
		}

		for _, m := range g.Matchers {
			// Using End instead of Start, as the previous incidents might not be covering
			// the whole duration of the group.
			prevIncident := prevIncidentsMatcher.match(m.Labels, g.End)
			if prevIncident != nil {
				newGroupID := prevIncident.uuid
				oldGroupID := g.RootGroupID
				// Replace all occurrences of old group ID with the new one and.
				for _, g := range unmappedGroups[oldGroupID] {
					g.RootGroupID = newGroupID
					mappedGroupIDs[newGroupID] = struct{}{}
				}
				// Remove the old group from the list of unmapped groups.
				delete(unmappedGroups, oldGroupID)
				break
			}
		}
	}
}
