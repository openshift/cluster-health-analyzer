package tests

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/cluster-health-analyzer/pkg/processor"
	"github.com/openshift/cluster-health-analyzer/test/integration/framework"
)

const customRulesConfigMap = "cluster-health-analyzer-custom-rules"

func renderReloadCustomRules(namespace, runID string, excludedAlerts ...string) string {
	exclusion := ""
	if len(excludedAlerts) > 0 {
		exclusion = "            excludeAlerts:\n"
		for _, name := range excludedAlerts {
			exclusion += fmt.Sprintf("              - alertname: %s\n", name)
		}
	}
	return fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: %s
  namespace: %s
data:
  rules.yaml: |
    rules:
      - name: by-testgroup-%s
        priority: 0
        strategies:
          - match:
              allOf: [testgroup]
%s            within: 24h
            from: start
`, customRulesConfigMap, namespace, runID, exclusion)
}

func renderReloadAlertRule(runID string, alertGroups map[string]string) string {
	rules := make([]string, 0, len(alertGroups))
	for _, name := range slices.Sorted(maps.Keys(alertGroups)) {
		rules = append(rules, fmt.Sprintf(`        - alert: %s
          expr: vector(1)
          for: 30s
          labels:
            severity: warning
            test_run: %q
            testgroup: %q
`, name, runID, alertGroups[name]))
	}
	return fmt.Sprintf(`apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: cha-rules-reload-%s
  namespace: openshift-monitoring
  labels:
    prometheus: k8s
    role: alert-rules
    test-type: cha-rules-reload
spec:
  groups:
    - name: cha-rules-reload-%s
      interval: 15s
      rules:
%s`, runID, runID, strings.Join(rules, ""))
}

// Removing exclusions must preserve assigned incidents while changing how a
// new alert is grouped. Run only on a dedicated CHA installation.
var _ = Describe("Long incident rules reload scenarios", Serial, Ordered, Label("long", "rules-reload"), func() {
	It("should preserve incident assignments and adopt removed exclusions for new alerts", SpecTimeout(40*time.Minute), func(specCtx SpecContext) {
		runID := strconv.FormatInt(time.Now().UnixNano(), 10)
		alertA := "ChaRrldA" + runID
		alertB := "ChaRrldB" + runID
		alertC := "ChaRrldC" + runID
		alertD := "ChaRrldD" + runID
		alertE := "ChaRrldE" + runID
		pattern := "^ChaRrld[ABCDE]" + regexp.QuoteMeta(runID) + "$"
		chaNS := cluster.InNamespace(cfg.Namespace)
		monitoring := cluster.InNamespace("openshift-monitoring")
		client, err := framework.NewPrometheusClient(cfg.ThanosURL, cfg.ThanosToken)
		Expect(err).NotTo(HaveOccurred())

		By("Saving the custom rules ConfigMap state for restore")
		// The watcher only sees the ConfigMap in CHA's own namespace (or
		// INCIDENT_RULES_NAMESPACE), so the test reuses cfg.Namespace.
		gone, err := chaNS.IsGone(specCtx, "configmap", customRulesConfigMap)
		Expect(err).NotTo(HaveOccurred())
		preexisting := !gone
		var saved string
		if preexisting {
			saved, err = chaNS.Get(specCtx, "configmap", customRulesConfigMap)
			Expect(err).NotTo(HaveOccurred())
			// Reapplying invalid rules would leave CHA using the test snapshot.
			_, err = processor.ParseRules([]byte(saved))
			Expect(err).NotTo(HaveOccurred(), "Refusing to replace invalid %s: CHA could not restore its rules", customRulesConfigMap)
		}
		// DeferCleanup is LIFO: restore after alert cleanup, even if it fails.
		DeferCleanup(func(cleanupCtx SpecContext) {
			By("Restoring the custom rules ConfigMap")
			if preexisting {
				Expect(chaNS.Apply(cleanupCtx, saved)).To(Succeed())
			} else {
				Eventually(func() (bool, error) {
					if err := chaNS.Delete(cleanupCtx, "configmap", customRulesConfigMap); err != nil {
						return false, err
					}
					return chaNS.IsGone(cleanupCtx, "configmap", customRulesConfigMap)
				}, time.Minute, 5*time.Second).WithContext(cleanupCtx).Should(BeTrue(), "Test ConfigMap was not removed")
			}
		}, NodeTimeout(2*time.Minute))
		DeferCleanup(func(cleanupCtx SpecContext) {
			By("Removing the test PrometheusRule")
			Eventually(func() (bool, error) {
				if err := monitoring.Delete(cleanupCtx, "prometheusrule", "cha-rules-reload-"+runID); err != nil {
					return false, err
				}
				return monitoring.IsGone(cleanupCtx, "prometheusrule", "cha-rules-reload-"+runID)
			}, time.Minute, 5*time.Second).WithContext(cleanupCtx).Should(BeTrue(), "Test PrometheusRule was not removed")

			By("Waiting for test alerts and incidents to disappear")
			Eventually(func() (bool, error) {
				present, err := client.HasGroupingData(cleanupCtx, pattern, runID)
				return !present, err
			}, 5*time.Minute, 5*time.Second).WithContext(cleanupCtx).Should(BeTrue(), "Test alerts or incidents remain after cleanup")
		}, NodeTimeout(8*time.Minute))

		By("Applying custom rules that group by testgroup, excluding C and the future probe D")
		Expect(chaNS.Apply(specCtx, renderReloadCustomRules(cfg.Namespace, runID, alertC, alertD))).To(Succeed())
		// shortcut: no metric exposes the loaded rules, so wait for the
		// informer event plus one processing cycle before firing alerts;
		// firing earlier would let default rules assign the alerts first.
		time.Sleep(2 * time.Minute)

		By("Firing A, B and C in one testgroup, and E in a separate probe group")
		alertGroups := map[string]string{
			alertA: "tg-" + runID,
			alertB: "tg-" + runID,
			alertC: "tg-" + runID,
			alertE: "tg-probe-" + runID,
		}
		Expect(monitoring.Apply(specCtx, renderReloadAlertRule(runID, alertGroups))).To(Succeed())

		groupsByAlert := func() (map[string]string, error) {
			incidents, err := client.GetIncidents(specCtx, pattern, time.Time{})
			if err != nil {
				return nil, err
			}
			groups := make(map[string]string)
			for _, incident := range incidents {
				name, group := incident.Labels["src_alertname"], incident.Labels["group_id"]
				if name == "" || group == "" {
					continue
				}
				if previous, seen := groups[name]; seen && previous != group {
					return nil, fmt.Errorf("alert %s is exposed with conflicting groups %s and %s", name, previous, group)
				}
				groups[name] = group
			}
			return groups, nil
		}

		By("Waiting for A and B to share an incident, with C and E in separate incidents")
		var before map[string]string
		Eventually(func() (bool, error) {
			groups, err := groupsByAlert()
			if err != nil {
				return false, err
			}
			ready := groups[alertA] != "" && groups[alertA] == groups[alertB] &&
				groups[alertC] != "" && groups[alertC] != groups[alertA] &&
				groups[alertE] != "" && groups[alertE] != groups[alertA] && groups[alertE] != groups[alertC]
			if ready {
				before = groups
			}
			return ready, nil
		}, 10*time.Minute, 10*time.Second).WithContext(specCtx).Should(BeTrue(),
			"Expected A/B together and C/E separate; groups: %s", groupsByAlert)

		By("Removing the exclusions from the custom rules")
		Expect(chaNS.Apply(specCtx, renderReloadCustomRules(cfg.Namespace, runID))).To(Succeed())
		// As above, allow two refresh cycles before the probe gets an assignment.
		time.Sleep(2 * time.Minute)

		By("Firing D: it can join E only after adoption of the removed exclusion")
		// E's distinct group avoids ambiguity from A/B and the preserved C
		// incident both acquiring a selector for the first testgroup on reload.
		alertGroups[alertD] = alertGroups[alertE]
		Expect(monitoring.Apply(specCtx, renderReloadAlertRule(runID, alertGroups))).To(Succeed())
		Eventually(func() (string, error) {
			groups, err := groupsByAlert()
			return groups[alertD], err
		}, 10*time.Minute, 10*time.Second).WithContext(specCtx).Should(Equal(before[alertE]),
			"New alert D must join E under the updated rules, not the old exclusions")

		By("Verifying old assignments and the new probe remain stable")
		Consistently(func() (bool, error) {
			groups, err := groupsByAlert()
			if err != nil {
				return false, err
			}
			for name, id := range before {
				if groups[name] != id {
					return false, nil
				}
			}
			return groups[alertD] == before[alertE], nil
		}, 3*time.Minute, 15*time.Second).WithContext(specCtx).Should(BeTrue(),
			"Assignments changed after the rule reload; before: %v, now: %s", before, groupsByAlert)
	})
})
