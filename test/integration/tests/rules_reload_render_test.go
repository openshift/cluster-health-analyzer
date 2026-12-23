package tests

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/openshift/cluster-health-analyzer/pkg/processor"
)

func TestRulesReloadConfigManifest(t *testing.T) {
	for _, exclusions := range [][]string{nil, {"ChaRrldC123", "ChaRrldD123"}} {
		manifest := renderReloadCustomRules("cha-test", "123", exclusions...)
		_, err := processor.ParseRules([]byte(manifest))
		require.NoError(t, err, "the integration fixture must pass the production YAML parser")
		if len(exclusions) == 0 {
			require.NotContains(t, manifest, "excludeAlerts")
		}
		for _, name := range exclusions {
			require.Contains(t, manifest, "alertname: "+name)
		}
	}
}

func TestRulesReloadSavedConfigMap(t *testing.T) {
	// Cluster.Get returns the backup as JSON, with rules.yaml embedded as a string.
	valid := `{"kind":"ConfigMap","data":{"rules.yaml":"rules:\n- name: original\n  strategies: [{match: {}, within: 1h, from: start}]"}}`
	_, err := processor.ParseRules([]byte(valid))
	require.NoError(t, err)
	for _, saved := range []string{
		`{"kind":"ConfigMap","data":{}}`,
		`{"kind":"ConfigMap","data":{"rules.yaml":"rules: []"}}`,
		`{"kind":"ConfigMap","data":{"rules.yaml":"rules: ["}}`,
	} {
		_, err := processor.ParseRules([]byte(saved))
		require.Error(t, err)
	}
}

func TestRulesReloadAlertManifest(t *testing.T) {
	groups := map[string]string{"A": "g1", "B": "g1", "C": "g1", "E": "g2"}
	for _, withProbe := range []bool{false, true} {
		if withProbe {
			groups["D"] = groups["E"]
		}
		var manifest struct {
			Spec struct {
				Groups []struct {
					Rules []struct {
						Alert  string
						Labels map[string]interface{}
					}
				}
			}
		}
		require.NoError(t, yaml.Unmarshal([]byte(renderReloadAlertRule("123", groups)), &manifest))
		require.Len(t, manifest.Spec.Groups, 1)
		require.Len(t, manifest.Spec.Groups[0].Rules, len(groups))
		got := make(map[string]string)
		for _, rule := range manifest.Spec.Groups[0].Rules {
			require.Equal(t, "123", rule.Labels["test_run"], "Kubernetes requires string-valued alert labels")
			group, ok := rule.Labels["testgroup"].(string)
			require.True(t, ok)
			got[rule.Alert] = group
		}
		require.Equal(t, groups, got)
	}
}
