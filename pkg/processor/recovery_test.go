package processor

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/openshift/cluster-health-analyzer/pkg/test/mocks"
	"github.com/openshift/cluster-health-analyzer/pkg/utils"
)

func TestRestartUsesAllMembersForTemporalMatchers(t *testing.T) {
	claimed := model.LabelSet{"alertname": "A", "tenant": "t1"}
	unclaimed := model.LabelSet{"alertname": "B"}
	other := model.LabelSet{"alertname": "D"}
	watchdog := model.LabelSet{"alertname": "Watchdog", "namespace": "openshift-monitoring"}
	for _, tc := range []struct {
		name          string
		members       []model.LabelSet
		temporalStart int
	}{
		{"claimed first", []model.LabelSet{claimed, unclaimed, other}, 1},
		{"unclaimed first", []model.LabelSet{unclaimed, claimed, other}, 0},
		{"all claimed", []model.LabelSet{claimed, {"alertname": "B", "tenant": "t2"}}, -1},
		{"Watchdog first", []model.LabelSet{watchdog, unclaimed}, -1},
		{"Watchdog last", []model.LabelSet{unclaimed, watchdog}, -1},
	} {
		for _, from := range []string{windowFromStart, windowFromEnd} {
			t.Run(tc.name+"/"+from, func(t *testing.T) {
				rules := newPriorityRules(t,
					`{"priority":0,"strategies":[{"match":{"allOf":["tenant"]},"within":"24h","from":"start"}]}`,
					`{"priority":100,"strategies":[{"match":{},"within":"15m","from":"`+from+`"}]}`)
				origin := time.Date(2024, 7, 1, 10, 0, 0, 0, time.UTC)
				start := model.TimeFromUnixNano(origin.UnixNano())
				now := origin.Add(10 * time.Minute)
				var observations, mappings []utils.RelativeInterval
				// Fixture ends are exclusive; the last sample is at minute 10.
				for n, labels := range tc.members {
					observations = append(observations, utils.RelativeInterval{Labels: maps.Clone(labels), Start: n, End: 11})
					mappings = append(mappings, utils.RelativeInterval{
						Labels: model.LabelSet{"group_id": "ID-1", "src_alertname": labels["alertname"]}, Start: n, End: 11,
					})
				}
				ctrl := gomock.NewController(t)
				loader := mocks.NewMockPrometheusLoader(ctrl)
				am := mocks.NewMockAlertManagerLoader(ctrl)
				p := &processor{loader: loader, amLoader: am, rulesSource: func() *RulesSnapshot { return rules }}
				loader.EXPECT().LoadAlertsRange(gomock.Any(), origin, now, time.Minute).
					Return(utils.RelativeIntervalsToRangeVectors(observations, start, time.Minute), nil)
				loader.EXPECT().LoadVectorRange(gomock.Any(), ClusterHealthComponentsMap, origin, now, time.Minute).
					Return(utils.RelativeIntervalsToRangeVectors(mappings, start, time.Minute), nil)
				require.NoError(t, p.InitGroupsCollection(context.Background(), origin, now, time.Minute))
				gc := p.groupsCollection
				require.Len(t, gc.assignments, len(tc.members), "each member must have an unambiguous recovered assignment")
				var temporal []*GroupMatcher
				for _, g := range gc.Groups {
					if g.strategy.operator == "" {
						temporal = append(temporal, g)
					}
				}
				var reference model.Time
				if tc.temporalStart < 0 {
					require.Empty(t, temporal, "claims and the incident-wide Watchdog safeguard must still apply")
				} else {
					require.Len(t, temporal, 1, "eligible members must seed the strategy exactly once")
					require.Equal(t, "ID-1", temporal[0].RootGroupID)
					reference = start.Add(time.Duration(tc.temporalStart) * time.Minute)
					require.Equal(t, reference, temporal[0].Start, "a later member must not backdate its matcher to the first member")
					if from == windowFromEnd {
						reference = start.Add(10 * time.Minute)
					}
					require.Equal(t, reference, temporal[0].referenceTime(), "recovery must use historical times, not restart time")
				}

				for poll := 1; poll <= 2; poll++ {
					batch := make([]model.LabelSet, 0, len(tc.members)+1)
					for _, labels := range tc.members {
						batch = append(batch, maps.Clone(labels))
					}
					if poll == 2 {
						batch = append(batch, model.LabelSet{"alertname": "C"})
					}
					at := now.Add(time.Duration(poll) * time.Minute)
					loader.EXPECT().LoadQuery(gomock.Any(), `ALERTS{alertstate="firing"}`, at).Return(batch, nil)
					am.EXPECT().SilencedAlerts().Return(nil, nil)
					got, err := p.loadAlerts(context.Background(), at)
					require.NoError(t, err)
					for _, alert := range got {
						if alert["alertname"] == "C" && tc.temporalStart < 0 {
							require.NotEqual(t, model.LabelValue("ID-1"), alert["group_id"])
						} else {
							require.Equal(t, model.LabelValue("ID-1"), alert["group_id"])
						}
					}
					if poll == 1 && tc.temporalStart >= 0 {
						require.Equal(t, reference, temporal[0].referenceTime(), "live forced-root lookups must not reset reconstructed windows")
						boundary := reference.Add(15 * time.Minute)
						probe := Interval{Metric: model.LabelSet{"alertname": "C"}, Start: boundary, End: boundary}
						require.Same(t, temporal[0], gc.bestMatch(probe, "ID-1"))
						probe.Start = boundary.Add(time.Millisecond)
						require.Nil(t, gc.bestMatch(probe, "ID-1"), "the window must still expire")
					}
				}
				if tc.temporalStart >= 0 {
					expired := temporal[0].referenceTime().Add(temporal[0].strategy.Retention + time.Millisecond)
					gc.PruneGroups(expired.Time())
					gc.forcedRoot("ID-1", Interval{Metric: unclaimed, Start: expired, End: expired})
					for _, g := range gc.Groups {
						require.NotEmpty(t, g.strategy.operator, "live root reuse must not recreate pruned temporal matchers")
					}
				}
			})
		}
	}
}

func initKnownFirst(t *testing.T, p *processor, minutes int, history ...utils.RelativeInterval) time.Time {
	t.Helper()
	origin := time.Date(2024, 7, 1, 10, 0, 0, 0, time.UTC)
	now := origin.Add(time.Duration(minutes) * time.Minute)
	start := now.Add(-168 * time.Hour)
	mapping := utils.RelativeInterval{Labels: model.LabelSet{"src_alertname": "A", "group_id": "id"}}
	for _, interval := range history {
		if interval.Labels["alertname"] == "A" {
			mapping.End = interval.End
			if ns := interval.Labels["namespace"]; ns != "" {
				mapping.Labels["src_namespace"] = ns
			}
		}
	}
	at := model.TimeFromUnixNano(origin.UnixNano())
	loader := p.loader.(*mocks.MockPrometheusLoader)
	loader.EXPECT().LoadAlertsRange(gomock.Any(), start, now, time.Minute).
		Return(utils.RelativeIntervalsToRangeVectors(history, at, time.Minute), nil)
	loader.EXPECT().LoadVectorRange(gomock.Any(), ClusterHealthComponentsMap, start, now, time.Minute).
		Return(utils.RelativeIntervalsToRangeVectors([]utils.RelativeInterval{mapping}, at, time.Minute), nil)
	require.NoError(t, p.InitGroupsCollection(context.Background(), start, now, time.Minute))
	return now
}

func TestKnownFirstDefault(t *testing.T) {
	a := model.LabelSet{"alertname": "A", "namespace": "prod", "node": "n1"}
	b := model.LabelSet{"alertname": "B", "namespace": "prod", "node": "n2"}
	for _, batch := range [][]model.LabelSet{{a, b}, {b, a}} {
		t.Run(string(batch[0]["alertname"])+" first", func(t *testing.T) {
			p, poll := newPollingProcessor(t, newTestGroupsCollection(t).rules)
			now := initKnownFirst(t, p, 1500, utils.RelativeInterval{Labels: maps.Clone(a), End: 1501})
			for _, offset := range []time.Duration{30 * time.Second, time.Minute} {
				ids := poll(now.Add(offset), batch...)
				require.Len(t, p.assignedAlerts, 2)
				require.Equal(t, map[model.LabelValue]model.LabelValue{"A": "id", "B": "id"}, ids)
			}
		})
	}
}

func TestKnownFirstLive(t *testing.T) {
	a := model.LabelSet{"alertname": "A", "node": "n1"}
	b := model.LabelSet{"alertname": "B", "node": "n1"}
	c := model.LabelSet{"alertname": "C", "node": "n2"}
	for _, batch := range [][]model.LabelSet{{a, b, c}, {b, a, c}} {
		t.Run(string(batch[0]["alertname"])+" first", func(t *testing.T) {
			p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"1m","from":"start"}]}`))
			now := initKnownFirst(t, p, 20, utils.RelativeInterval{Labels: maps.Clone(a), End: 21})
			ids := poll(now.Add(30*time.Second), batch...)
			require.Len(t, p.assignedAlerts, 3)
			require.Equal(t, model.LabelValue("id"), ids["A"])
			require.Equal(t, model.LabelValue("id"), ids["B"])
			require.NotEmpty(t, ids["C"])
			require.NotEqual(t, ids["A"], ids["C"])
		})
	}
}

func TestKnownFirstReplay(t *testing.T) {
	a := utils.RelativeInterval{Labels: model.LabelSet{"alertname": "A", "node": "n1"}, End: 2}
	b := utils.RelativeInterval{Labels: model.LabelSet{"alertname": "B", "node": "n1"}, End: 21}
	for _, history := range [][]utils.RelativeInterval{{a, b}, {b, a}} {
		t.Run(string(history[0].Labels["alertname"])+" first", func(t *testing.T) {
			p, poll := newPollingProcessor(t, testRules(t, `{"strategies":[{"match":{"allOf":["node"]},"within":"1m","from":"end"}]}`))
			now := initKnownFirst(t, p, 20, history...)
			ids := poll(now.Add(30*time.Second), model.LabelSet{"alertname": "C", "node": "n1"})
			require.Len(t, p.assignedAlerts, 1)
			require.Equal(t, model.LabelValue("id"), ids["C"])
		})
	}
}
