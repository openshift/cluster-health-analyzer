package processor

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openshift/cluster-health-analyzer/pkg/test/mocks"
	"github.com/openshift/cluster-health-analyzer/pkg/utils"
)

func TestForcedAssignmentPrefersCoverageAndRejectsAmbiguity(t *testing.T) {
	type span struct {
		start, end time.Duration
		id         string
	}
	for _, tt := range []struct {
		name        string
		spans       []span
		at          time.Duration
		otherLabels bool
		want        string
	}{
		{"actual coverage", []span{{0, 5 * time.Minute, "old"}, {8 * time.Minute, 20 * time.Minute, "new"}}, 8 * time.Minute, false, "new"},
		{"inclusive end", []span{{0, 5 * time.Minute, "old"}, {8 * time.Minute, 20 * time.Minute, "new"}}, 5 * time.Minute, false, "old"},
		{"before tolerance boundary", []span{{10 * time.Minute, 20 * time.Minute, "only"}}, 0, false, "only"},
		{"after tolerance boundary", []span{{0, time.Minute, "only"}}, 11 * time.Minute, false, "only"},
		{"past tolerance", []span{{0, time.Minute, "only"}}, 11*time.Minute + time.Millisecond, false, ""},
		{"ambiguous tolerance", []span{{0, time.Minute, "old"}, {15 * time.Minute, 16 * time.Minute, "new"}}, 8 * time.Minute, false, ""},
		{"ambiguous coverage", []span{{0, 20 * time.Minute, "old"}, {10 * time.Minute, 30 * time.Minute, "new"}}, 15 * time.Minute, false, ""},
		{"same incident", []span{{0, time.Minute, "same"}, {15 * time.Minute, 16 * time.Minute, "same"}}, 8 * time.Minute, false, "same"},
		{"different labels", []span{{0, time.Minute, "only"}}, 0, true, ""},
	} {
		for _, order := range []string{"forward", "reverse"} {
			t.Run(tt.name+"/"+order, func(t *testing.T) {
				gc, err := NewGroupsCollection(testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"1m","from":"end"}]}`))
				require.NoError(t, err)
				start := model.Time(1_000_000)
				labels := model.LabelSet{"alertname": "A", "node": "n1"}
				for _, s := range tt.spans {
					gc.assignments = append(gc.assignments, &historicalAssignment{
						labels: maps.Clone(labels), start: start.Add(s.start), end: start.Add(s.end), id: s.id,
					})
				}
				if order == "reverse" {
					slices.Reverse(gc.assignments)
				}
				before := make([]model.Time, len(gc.assignments))
				for i, a := range gc.assignments {
					before[i] = a.end
				}
				if tt.otherLabels {
					labels["node"] = "n2"
				}
				interval := Interval{Metric: labels, Start: start.Add(tt.at), End: start.Add(tt.at + time.Minute)}
				got := gc.forcedAssignment(interval, "")
				if tt.want == "" {
					require.Nil(t, got)
					require.Empty(t, gc.forcedRoots, "ambiguous evidence must not materialize an incident")
				} else {
					require.NotNil(t, got)
					require.Equal(t, tt.want, got.RootGroupID)
					require.True(t, slices.ContainsFunc(gc.assignments, func(a *historicalAssignment) bool {
						return a.id == tt.want && a.end >= interval.End
					}), "the selected assignment must cover the accepted observation")
				}
				for i, a := range gc.assignments {
					if a.id != tt.want {
						require.Equal(t, before[i], a.end, "unselected assignments must not be extended")
					}
				}
			})
		}
	}
}

func TestRestartPrefersActualAssignmentInterval(t *testing.T) {
	for name, secondStart := range map[string]int{"inside tolerance": 68, "outside tolerance": 71} {
		t.Run(name, func(t *testing.T) {
			rules := testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"1m","from":"end"}]}`)
			origin := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
			start := model.TimeFromUnixNano(origin.UnixNano())
			now := origin.Add(120 * time.Minute)
			labels := model.LabelSet{"alertname": "A", "namespace": "ns", "severity": "warning", "node": "n1"}
			alerts := utils.RelativeIntervalsToRangeVectors([]utils.RelativeInterval{
				{Labels: maps.Clone(labels), Start: 0, End: 60},
				{Labels: maps.Clone(labels), Start: secondStart, End: 120},
			}, start, time.Minute)
			// Both firing episodes belong to the same Prometheus series.
			alerts[0].Samples = append(alerts[0].Samples, alerts[1].Samples...)
			alerts = alerts[:1]
			mappings := utils.RelativeIntervalsToRangeVectors([]utils.RelativeInterval{
				{Labels: model.LabelSet{"group_id": "ID-1", "src_alertname": "A", "src_namespace": "ns", "src_severity": "warning"}, Start: 0, End: 60},
				// Exported mappings lag the source observations by two minutes.
				{Labels: model.LabelSet{"group_id": "ID-2", "src_alertname": "A", "src_namespace": "ns", "src_severity": "warning"}, Start: secondStart + 2, End: 120},
			}, start, time.Minute)
			recovered := correlateHistoricalAssignments(alerts, mappings)
			require.Len(t, recovered, 2, "both episodes have unambiguous mapping evidence")
			require.Equal(t, "ID-1", recovered[0].id)
			require.Equal(t, "ID-2", recovered[1].id)

			ctrl := gomock.NewController(t)
			loader := mocks.NewMockPrometheusLoader(ctrl)
			am := mocks.NewMockAlertManagerLoader(ctrl)
			p := &processor{loader: loader, amLoader: am, rulesSource: func() *RulesSnapshot { return rules }}
			loader.EXPECT().LoadAlertsRange(gomock.Any(), origin, now, time.Minute).Return(alerts, nil)
			loader.EXPECT().LoadVectorRange(gomock.Any(), ClusterHealthComponentsMap, origin, now, time.Minute).Return(mappings, nil)
			require.NoError(t, p.InitGroupsCollection(context.Background(), origin, now, time.Minute))
			loader.EXPECT().LoadQuery(gomock.Any(), gomock.Any(), now).Return([]model.LabelSet{maps.Clone(labels)}, nil)
			am.EXPECT().SilencedAlerts().Return(nil, nil)
			got, err := p.loadAlerts(context.Background(), now)
			require.NoError(t, err)
			require.Equal(t, model.LabelValue("ID-2"), got[0]["group_id"], "restart must not reuse the previous firing episode's incident")
		})
	}
}

func newPollingProcessor(t *testing.T, rules *RulesSnapshot) (*processor, func(time.Time, ...model.LabelSet) map[model.LabelValue]model.LabelValue) {
	t.Helper()
	gc, err := NewGroupsCollection(rules)
	require.NoError(t, err)
	ctrl := gomock.NewController(t)
	loader := mocks.NewMockPrometheusLoader(ctrl)
	am := mocks.NewMockAlertManagerLoader(ctrl)
	p := &processor{loader: loader, amLoader: am, groupsCollection: gc, rulesSource: func() *RulesSnapshot { return rules }}
	return p, func(at time.Time, labels ...model.LabelSet) map[model.LabelValue]model.LabelValue {
		t.Helper()
		batch := make([]model.LabelSet, len(labels))
		for i, label := range labels {
			batch[i] = maps.Clone(label)
		}
		loader.EXPECT().LoadQuery(gomock.Any(), `ALERTS{alertstate="firing"}`, at).Return(batch, nil)
		am.EXPECT().SilencedAlerts().Return(nil, nil)
		got, err := p.loadAlerts(context.Background(), at)
		require.NoError(t, err)
		ids := make(map[model.LabelValue]model.LabelValue, len(got))
		for _, alert := range got {
			ids[alert["alertname"]] = alert["group_id"]
		}
		return ids
	}
}

func TestProcessorPreservesNewAssignmentsAfterReload(t *testing.T) {
	p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"24h","from":"start"}]}`))
	start := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
	a := model.LabelSet{"alertname": "A", "node": "n1", "tenant": "shared"}
	b := model.LabelSet{"alertname": "B", "node": "n2", "tenant": "shared"}
	c := model.LabelSet{"alertname": "C", "node": "n3", "tenant": "shared"}
	ids := poll(start, a, b)
	require.NotEqual(t, ids["A"], ids["B"])
	replacement := testRules(t, `{"strategies":[{"match":{"allOf":["tenant"]},"within":"24h","from":"start"}]}`)
	p.rulesSource = func() *RulesSnapshot { return replacement }
	first := poll(start.Add(time.Minute), a, b, c)
	require.Equal(t, ids["A"], first["A"])
	require.Equal(t, ids["B"], first["B"])
	require.Contains(t, []model.LabelValue{ids["A"], ids["B"]}, first["C"])
	require.Len(t, p.assignedAlerts, 3)
	firstAnchor, otherAnchor := a, b
	if first["C"] == ids["B"] {
		firstAnchor, otherAnchor = b, a
	}
	for n := 2; n <= 4; n++ {
		got := poll(start.Add(time.Duration(n)*time.Minute), otherAnchor, c, firstAnchor)
		require.Equal(t, first, got, "a nearer candidate in another incident must not move an assigned alert")
	}
	require.Len(t, p.groupsCollection.assignments, 2, "new live assignments must not accumulate in the historical lookup")
}

func TestProcessorLiveAssignmentPrecedesOlderHistory(t *testing.T) {
	p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"24h","from":"end"}]}`))
	start := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
	mt := model.TimeFromUnixNano(start.UnixNano())
	labels := model.LabelSet{"alertname": "A", "node": "n1"}
	p.groupsCollection.assignments = []*historicalAssignment{
		{labels: maps.Clone(labels), start: mt.Add(-20 * time.Minute), end: mt.Add(-9 * time.Minute), id: "old-1"},
		{labels: maps.Clone(labels), start: mt.Add(-20 * time.Minute), end: mt.Add(-2 * time.Minute), id: "old-2"},
	}
	first := poll(start, labels)
	require.NotEmpty(t, first["A"])
	// One old tolerance window expires, but the live identity is already known.
	require.Equal(t, first, poll(start.Add(2*time.Minute), labels))
	require.Equal(t, mt.Add(-2*time.Minute), p.groupsCollection.assignments[1].end, "conflicting history must not be extended")
	require.Empty(t, p.groupsCollection.forcedRoots)
}

func TestProcessorAssignmentMemoScope(t *testing.T) {
	for _, tt := range []struct {
		name        string
		next        time.Duration
		newNode     bool
		emptyPoll   bool
		preservedID bool
	}{
		{"past matcher window", 2 * time.Minute, false, false, true},
		{"tolerance boundary", 10 * time.Minute, false, false, true},
		{"past tolerance", 10*time.Minute + time.Millisecond, false, false, false},
		{"backward time", -time.Minute, false, false, false},
		{"changed labels", 30 * time.Second, true, false, false},
		{"resolved alert", 2 * time.Minute, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"1m","from":"end"}]}`))
			start := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
			labels := model.LabelSet{"alertname": "A", "node": "n1"}
			first := poll(start, labels)["A"]
			if tt.emptyPoll {
				require.Empty(t, poll(start.Add(30*time.Second)))
			}
			if tt.newNode {
				labels["node"] = "n2"
			}
			got := poll(start.Add(tt.next), labels)["A"]
			require.NotEmpty(t, got)
			require.Equal(t, tt.preservedID, first == got)
			require.Empty(t, p.groupsCollection.assignments)
			require.Empty(t, p.groupsCollection.forcedRoots)
		})
	}
}

func TestProcessorPreservesIdentityWithoutMatchers(t *testing.T) {
	p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"1m","from":"end"}]}`))
	start := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
	labels := model.LabelSet{"alertname": "A"}
	first := poll(start, labels)
	require.NotEmpty(t, first["A"])
	require.Equal(t, first, poll(start.Add(time.Minute), labels))
	require.Empty(t, p.groupsCollection.Groups, "identity preservation must not bypass required labels")
	require.Empty(t, p.groupsCollection.forcedRoots)
}

func TestProcessorMemoRefreshesSelectedTemporalMatcher(t *testing.T) {
	for _, from := range []string{"start", "end"} {
		t.Run(from, func(t *testing.T) {
			p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{},"within":"5m","from":"`+from+`"}]}`))
			start := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
			a := model.LabelSet{"alertname": "A"}
			id := poll(start, a)["A"]
			for n := 1; n <= 20; n++ {
				require.Equal(t, id, poll(start.Add(time.Duration(n)*time.Minute), a)["A"])
			}
			require.Len(t, p.groupsCollection.Groups, 1)
			require.Equal(t, start.Add(20*time.Minute), p.groupsCollection.Groups[0].referenceTime().Time().UTC())
			require.Empty(t, p.groupsCollection.assignments)
			require.Empty(t, p.groupsCollection.forcedRoots, "normal polling must not use synthetic recovery roots")
			got := poll(start.Add(21*time.Minute), a, model.LabelSet{"alertname": "B"})
			require.Equal(t, id, got["A"])
			require.Equal(t, id, got["B"], "new alerts must see the refreshed temporal window")
		})
	}
}

func TestProcessorMemoDoesNotRefreshUnselectedMatchers(t *testing.T) {
	p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"exact":true},"within":"24h","from":"end"},{"match":{},"within":"5m","from":"start"}]}`))
	start := time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC)
	a := model.LabelSet{"alertname": "A"}
	id := poll(start, a)["A"]
	require.Equal(t, id, poll(start.Add(6*time.Minute), a)["A"])
	for _, matcher := range p.groupsCollection.Groups {
		if matcher.strategy.operator == "" {
			require.Equal(t, start, matcher.referenceTime().Time().UTC(), "an exact match must not refresh a temporal strategy")
		}
	}
	got := poll(start.Add(7*time.Minute), a, model.LabelSet{"alertname": "B"})
	require.Equal(t, id, got["A"])
	require.NotEqual(t, id, got["B"])
}
