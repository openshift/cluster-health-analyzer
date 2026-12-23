package processor

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"

	"maps"

	"github.com/openshift/cluster-health-analyzer/pkg/common"
)

// Priority bounds: lower value takes precedence. Default rules ship at
// MaxRulePriority so user rules always match first.
const (
	MinRulePriority = 0
	MaxRulePriority = 100
)

// IncidentRuleSpec configures matcher generation, precedence, and time windows.
type IncidentRuleSpec struct {
	Priority   int32          `json:"priority,omitempty" yaml:"priority,omitempty"`
	Strategies []StrategySpec `json:"strategies" yaml:"strategies"`
}

type StrategySpec struct {
	Within        string                 `json:"within" yaml:"within"`
	From          string                 `json:"from" yaml:"from"`
	ExcludeAlerts []model.LabelSet       `json:"excludeAlerts,omitempty" yaml:"excludeAlerts,omitempty"`
	Match         map[string]interface{} `json:"match" yaml:"match"`
}

const (
	windowFromEnd         = "end"
	windowFromStart       = "start"
	withinDurationPattern = `^([0-9]+(\.[0-9]+)?(h|m|s))+$`
)

// MaxRuleWindow bounds the matching window of a strategy. It matches the
// history horizon loaded at startup, so every configured window can be
// reconstructed from the loaded history.
const MaxRuleWindow = 7 * 24 * time.Hour

var withinDurationRE = regexp.MustCompile(withinDurationPattern)

type parsedStrategy struct {
	Within    time.Duration
	Retention time.Duration
	From      string
	Priority  int32
	RuleName  string
	Order     int
	Expand    bool
	operator  string
	Keys      []model.LabelName
	Excluded  []common.LabelsSubsetMatcher
}

func (s *parsedStrategy) allows(labels model.LabelSet) bool {
	for _, excluded := range s.Excluded {
		if matched, _ := excluded.Matches(labels); matched {
			return false
		}
	}
	return true
}

func (s *parsedStrategy) exactTimelineKey() string {
	return s.From + fmt.Sprint(s.Excluded)
}

type parsedRule struct {
	Name       string
	Priority   int32
	Strategies []*parsedStrategy
}

// RulesSnapshot is immutable after publication by the watcher.
type RulesSnapshot struct {
	rules []*parsedRule
}

func parseRule(name string, spec IncidentRuleSpec) (*parsedRule, error) {
	if name == "" {
		return nil, fmt.Errorf("rule name is required")
	}
	if len(spec.Strategies) == 0 {
		return nil, fmt.Errorf("at least one strategy is required")
	}
	if spec.Priority < MinRulePriority || spec.Priority > MaxRulePriority {
		return nil, fmt.Errorf("priority must be between %d and %d", MinRulePriority, MaxRulePriority)
	}

	rule := &parsedRule{Name: name, Priority: spec.Priority}
	exactRetention := make(map[string]time.Duration)
	for i, strategy := range spec.Strategies {
		if strategy.Match == nil {
			return nil, fmt.Errorf("strategy %d: match is required", i)
		}
		if len(strategy.Match) > 1 {
			return nil, fmt.Errorf("strategy %d: match operators cannot be combined", i)
		}
		if len(strategy.Within) > 32 || !withinDurationRE.MatchString(strategy.Within) {
			return nil, fmt.Errorf("strategy %d: within must be a positive duration using h, m, or s", i)
		}
		within, err := time.ParseDuration(strategy.Within)
		if err != nil || within <= 0 {
			return nil, fmt.Errorf("strategy %d: within must be a positive duration", i)
		}
		if within > MaxRuleWindow {
			return nil, fmt.Errorf("strategy %d: within must be at most %s", i, MaxRuleWindow)
		}
		if strategy.From != windowFromEnd && strategy.From != windowFromStart {
			return nil, fmt.Errorf("strategy %d: from must be end or start", i)
		}
		parsed := &parsedStrategy{
			Within: within, Retention: max(24*time.Hour, within), From: strategy.From, Priority: spec.Priority,
			RuleName: name, Order: i, Expand: true,
		}
		for operator, value := range strategy.Match {
			parsed.operator = operator
			switch operator {
			case "exact":
				if exact, ok := value.(bool); !ok || !exact {
					return nil, fmt.Errorf("strategy %d: exact must be true", i)
				}
				parsed.Expand = false
				parsed.Retention = max(120*time.Hour, within)
			case "allOf", "anyOf":
				keys, ok := value.([]interface{})
				if !ok || len(keys) == 0 {
					return nil, fmt.Errorf("strategy %d: label keys must be a nonempty array", i)
				}
				seen := make(map[string]bool, len(keys))
				for _, value := range keys {
					key, ok := value.(string)
					if !ok || !model.UTF8Validation.IsValidLabelName(key) || seen[key] {
						return nil, fmt.Errorf("strategy %d: label keys must be valid and unique strings", i)
					}
					seen[key] = true
					parsed.Keys = append(parsed.Keys, model.LabelName(key))
				}
			default:
				return nil, fmt.Errorf("strategy %d: unsupported match operator", i)
			}
		}
		if parsed.operator == "" && len(strategy.ExcludeAlerts) > 0 {
			return nil, fmt.Errorf("strategy %d: temporal strategy cannot filter individual alerts", i)
		}
		for _, labels := range strategy.ExcludeAlerts {
			if len(labels) == 0 {
				return nil, fmt.Errorf("strategy %d: excluded alert selector cannot be empty", i)
			}
			for key := range labels {
				if !model.UTF8Validation.IsValidLabelName(string(key)) {
					return nil, fmt.Errorf("strategy %d: excluded alert selector has an invalid label key", i)
				}
			}
			parsed.Excluded = append(parsed.Excluded, common.LabelsSubsetMatcher{Labels: labels})
		}
		if parsed.operator == "exact" {
			key := parsed.exactTimelineKey()
			exactRetention[key] = max(exactRetention[key], parsed.Retention)
		}
		rule.Strategies = append(rule.Strategies, parsed)
	}
	// Exact alternatives must survive together so fallback hits restore recent precedence.
	for _, strategy := range rule.Strategies {
		if strategy.operator == "exact" {
			strategy.Retention = exactRetention[strategy.exactTimelineKey()]
		}
	}
	return rule, nil
}

// rulesConfig is the `rules` section of the cluster-health-analyzer ConfigMap.
type rulesConfig struct {
	Rules []ruleConfig `json:"rules" yaml:"rules"`
}

type ruleConfig struct {
	Name       string           `json:"name" yaml:"name"`
	Priority   yaml.Node        `json:"priority,omitempty" yaml:"priority,omitempty"`
	Strategies []strategyConfig `json:"strategies" yaml:"strategies"`
}

type strategyConfig struct {
	Within string                 `yaml:"within"`
	From   string                 `yaml:"from"`
	Match  map[string]interface{} `yaml:"match"`
	// Pointers distinguish YAML null from an explicitly empty label value.
	ExcludeAlerts []map[model.LabelName]*model.LabelValue `yaml:"excludeAlerts,omitempty"`
}

// yaml.v3 silently drops null string keys and null entries in slices of structs.
// Check their positions before typed decoding can turn a malformed match into {}.
func rejectStructuralNulls(node *yaml.Node) error {
	for i, child := range node.Content {
		if child.ShortTag() == "!!null" {
			switch {
			case node.Kind == yaml.MappingNode && i%2 == 0:
				return fmt.Errorf("line %d: mapping key cannot be null", child.Line)
			case node.Kind == yaml.SequenceNode:
				return fmt.Errorf("line %d: list entry cannot be null", child.Line)
			}
		}
		if err := rejectStructuralNulls(child); err != nil {
			return err
		}
	}
	return nil
}

// parseRulesConfig parses the `rules.yaml` payload of the analyzer ConfigMap
// and returns the rules sorted by priority and name.
func parseRulesConfig(data []byte) ([]*parsedRule, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("invalid rules config: %w", err)
	}
	if err := rejectStructuralNulls(&doc); err != nil {
		return nil, fmt.Errorf("invalid rules config: %w", err)
	}

	// Node.Decode does not support KnownFields, so retain strict decoding here.
	var config rulesConfig
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return nil, fmt.Errorf("invalid rules config: %w", err)
	}
	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("invalid rules config: expected a single document")
	}
	if len(config.Rules) == 0 {
		return nil, fmt.Errorf("invalid rules config: at least one rule is required")
	}
	rules := make([]*parsedRule, 0, len(config.Rules))
	names := make(map[string]bool, len(config.Rules))
	for i, entry := range config.Rules {
		if names[entry.Name] {
			return nil, fmt.Errorf("invalid rule %d: duplicate name %q", i, entry.Name)
		}
		names[entry.Name] = true
		var priority int32
		if entry.Priority.Kind != 0 {
			// Decoding directly into int32 silently truncates YAML floats.
			if entry.Priority.ShortTag() != "!!int" {
				return nil, fmt.Errorf("invalid rule %d: priority must be an integer", i)
			}
			if err := entry.Priority.Decode(&priority); err != nil {
				return nil, fmt.Errorf("invalid rule %d: priority: %w", i, err)
			}
		}
		spec := IncidentRuleSpec{Priority: priority}
		for j, strategy := range entry.Strategies {
			s := StrategySpec{Within: strategy.Within, From: strategy.From, Match: strategy.Match}
			for _, selector := range strategy.ExcludeAlerts {
				labels := make(model.LabelSet, len(selector))
				for key, value := range selector {
					if value == nil {
						return nil, fmt.Errorf("invalid rule %d: strategy %d: excludeAlerts label %q cannot be null", i, j, key)
					}
					labels[key] = *value
				}
				s.ExcludeAlerts = append(s.ExcludeAlerts, labels)
			}
			spec.Strategies = append(spec.Strategies, s)
		}
		rule, err := parseRule(entry.Name, spec)
		if err != nil {
			return nil, fmt.Errorf("invalid rule %d: %w", i, err)
		}
		rules = append(rules, rule)
	}
	sortRules(rules)
	return rules, nil
}

// LoadRulesFile loads the rules section of the analyzer config for offline
// simulation and tests. The file holds the same payload as the ConfigMap key.
func LoadRulesFile(path string) (*RulesSnapshot, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseRules(data)
}

// ParseRules accepts a full ConfigMap manifest or the bare rules.yaml payload.
func ParseRules(data []byte) (*RulesSnapshot, error) {
	var resource struct {
		Kind string            `yaml:"kind"`
		Data map[string]string `yaml:"data"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&resource); err == nil && resource.Kind == "ConfigMap" {
		var extra interface{}
		if err := decoder.Decode(&extra); err != io.EOF {
			return nil, fmt.Errorf("expected a single config document")
		}
		payload, found := resource.Data[RulesConfigKey]
		if !found {
			return nil, fmt.Errorf("config is missing the %s key", RulesConfigKey)
		}
		data = []byte(payload)
	}
	rules, err := parseRulesConfig(data)
	if err != nil {
		return nil, err
	}
	return &RulesSnapshot{rules: rules}, nil
}
func NewGroupsCollection(rules *RulesSnapshot) (*GroupsCollection, error) {
	if rules == nil || len(rules.rules) == 0 {
		return nil, fmt.Errorf("no valid IncidentRules loaded")
	}
	return &GroupsCollection{rules: rules}, nil
}

// rootGroupMatchers attaches temporal matchers to a newly created incident.
func (rules *RulesSnapshot) rootGroupMatchers(interval Interval, rootGroupID string) []*GroupMatcher {
	var groups []*GroupMatcher
	for _, rule := range rules.rules {
		for _, strategy := range rule.Strategies {
			if strategy.operator != "" {
				continue
			}
			groups = append(groups, &GroupMatcher{
				GroupID: rootGroupID, RootGroupID: rootGroupID,
				matcherTimeline: &matcherTimeline{Start: interval.Start, Modified: interval.Start, End: interval.End},
				strategy:        strategy,
			})
		}
	}
	return groups
}

// hasAllLabels reports whether every key is present in the label set.
func hasAllLabels(labels model.LabelSet, keys []model.LabelName) bool {
	for _, key := range keys {
		if _, ok := labels[key]; !ok {
			return false
		}
	}
	return true
}

// hasAnyLabel reports whether any key is present in the label set.
func hasAnyLabel(labels model.LabelSet, keys []model.LabelName) bool {
	for _, key := range keys {
		if _, ok := labels[key]; ok {
			return true
		}
	}
	return false
}

// claimingPriority returns the lowest numeric priority among label-based
// strategies that allow the alert and have the required labels.
func (rules *RulesSnapshot) claimingPriority(labels model.LabelSet) (int32, bool) {
	best := int32(math.MaxInt32)
	for _, rule := range rules.rules {
		for _, s := range rule.Strategies {
			if s.operator == "" || !s.allows(labels) || s.Priority >= best {
				continue
			}
			switch s.operator {
			case "allOf":
				if !hasAllLabels(labels, s.Keys) {
					continue
				}
			case "anyOf":
				if !hasAnyLabel(labels, s.Keys) {
					continue
				}
			}
			best = s.Priority
		}
	}
	return best, best != math.MaxInt32
}

// filterClaimedMatchers removes lower-priority matchers from a freshly generated slice.
func (rules *RulesSnapshot) filterClaimedMatchers(labels model.LabelSet, groups []*GroupMatcher) []*GroupMatcher {
	claim, claimed := rules.claimingPriority(labels)
	if !claimed {
		return groups
	}
	return slices.DeleteFunc(groups, func(g *GroupMatcher) bool {
		return g.strategy.Priority > claim
	})
}

func (rules *RulesSnapshot) alertGroupMatchers(interval Interval) []*GroupMatcher {
	var groups []*GroupMatcher
	for _, rule := range rules.rules {
		// Equivalent exact strategies share observations so fallback windows stay current.
		exactTimelines := make(map[string]*matcherTimeline)
		for _, strategy := range rule.Strategies {
			if strategy.operator == "" || !strategy.allows(interval.Metric) {
				continue
			}
			var labels []model.LabelSet
			switch strategy.operator {
			case "exact":
				// Clone the labels: the caller may mutate the alert's map (for
				// example by adding group_id), and the matcher must keep the
				// observation's original labels.
				labels = append(labels, maps.Clone(interval.Metric))
			case "allOf":
				// All listed labels are mandatory: skip the strategy when any
				// is missing, so a missing label cannot narrow or empty the
				// selector.
				if hasAllLabels(interval.Metric, strategy.Keys) {
					labels = append(labels, getMapSubset(interval.Metric, strategy.Keys...))
				}
			case "anyOf":
				// Keep the legacy map iteration semantics for equally ranked matchers.
				for key, value := range getMapSubset(interval.Metric, strategy.Keys...) {
					labels = append(labels, model.LabelSet{key: value})
				}
			}
			for _, selector := range labels {
				timeline := &matcherTimeline{Start: interval.Start, Modified: interval.Start, End: interval.End}
				if strategy.operator == "exact" {
					key := strategy.exactTimelineKey()
					if previous := exactTimelines[key]; previous != nil {
						timeline = previous
					} else {
						exactTimelines[key] = timeline
					}
				}
				groups = append(groups, &GroupMatcher{
					matcherTimeline: timeline,
					Matchers:        []common.LabelsSubsetMatcher{{Labels: selector}},
					strategy:        strategy,
				})
			}
		}
	}
	return groups
}
