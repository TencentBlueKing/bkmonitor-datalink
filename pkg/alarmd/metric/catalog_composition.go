// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metric

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/controlplane"
)

// catalogCompositionCollector reports what the Catalog the leader last built
// is made of, read at scrape from the process's own state.
//
// It exists because the deployment could say how many Query Groups it owned
// and not which data sources they came from, so "the polling data sources
// are not onboarded" and "nothing at all is being compiled" read the same on
// every series there was -- and the second was the true one, for days. These
// families answer the first question directly, and the disposition partition
// answers the other half of it: of the strategies that did not become Query
// Groups, what became of them instead.
type catalogCompositionCollector struct {
	mu                sync.Mutex
	source            func() *controlplane.CatalogComposition
	queryGroups       *prometheus.Desc
	plans             *prometheus.Desc
	objects           *prometheus.Desc
	withheld          *prometheus.Desc
	noted             *prometheus.Desc
	noDataPlans       *prometheus.Desc
	plansByWireFormat *prometheus.Desc
	inertPlans        *prometheus.Desc
	retentionPoints   *prometheus.Desc
	requiredPoints    *prometheus.Desc
	slackLevels       *prometheus.Desc

	globalStrategies  *prometheus.Desc
	globalUnsupported *prometheus.Desc
}

func newCatalogCompositionCollector() *catalogCompositionCollector {
	descriptor := func(name, help string, labels ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName("", metricSubsystem, name), help, labels, nil)
	}
	const partition = "Every Query Group falls under exactly one source_semantics, so this family adds up to " +
		"the Catalog's total. A Query Group whose query reads more than one data source is counted once, " +
		"under mixed, rather than once per source: counting it per source would make the family stop adding " +
		"up, and spelling the combination out would make the label set every subset of the sources. A source " +
		"outside the supported list is other, which should stay zero while the compiler refuses such a " +
		"source. Each supported source is reported at zero when it has no Query Groups, because a source " +
		"that compiles nothing must not read the same as a source nobody asked about. Reported by the " +
		"leader only: no other replica builds a Catalog. "
	return &catalogCompositionCollector{
		queryGroups: descriptor("catalog_query_groups",
			"Query Groups in the Catalog the leader last built, by the data sources their query reads. "+
				partition+
				"A Query Group is one query shared by every Plan that wants it, so this counts querying, not "+
				"strategies -- catalog_plans counts those.", "source_semantics"),
		plans: descriptor("catalog_plans",
			"Plans in the Catalog the leader last built, by the data sources their Query Group reads. "+
				partition+
				"Against catalog_query_groups this says how many strategies share each query.", "source_semantics"),
		objects: descriptor("catalog_objects",
			"Source objects the Catalog the leader last built recorded a disposition for, by disposition. "+
				"A partition: every object counted once, including one the control plane added without "+
				"listing here, which lands under other so the partition keeps adding up. ACCEPTED became "+
				"Plans; the rest did not, and the object page says which strategies. Reported by the "+
				"leader only.", "disposition"),
		withheld: descriptor("catalog_withheld_objects",
			"Source objects the Catalog the leader last built did not run, by what happened to them and "+
				"why: every disposition but ACCEPTED and CONFIG_NOTED, whose objects run and are in "+
				"catalog_noted_objects. The disposition alone cannot be acted on: a CONFIG_REJECTED strategy has "+
				"stopped detecting, a STALE_CONFIG one is still running its last good Plan, and the reason "+
				"names the configuration that caused either. The reason is the control plane's own word, "+
				"carried as written -- a reason added at its site appears here under its name the first "+
				"scrape it has an object -- while a disposition this build does not name is counted under "+
				"other, so the partition keeps adding up. "+
				"Most pairs are absent from a scrape that had no objects under them; a few are published "+
				"at zero regardless, because their zero is a claim somebody acts on and a claim that "+
				"reads the same as 'this build does not produce that reason' is not one. Every pair "+
				"reading zero is the expected state and is also what 'nothing was computed' looks like, "+
				"so read it against catalog_objects: these pairs partition every object that is neither "+
				"ACCEPTED nor CONFIG_NOTED, the same pass produces both, and a zero that adds up against "+
				"that sum is a zero that was computed. "+
				"Reported by the leader only.", "disposition", "reason"),
		noted: descriptor("catalog_noted_objects",
			"Source objects the Catalog the leader last built runs with a note on their configuration "+
				"(CONFIG_NOTED), by reason: a part read otherwise than written, the way the platform's own "+
				"reader reads it, or one that runs as written and cannot do what it appears to, a REAL_TIME "+
				"item polled rather than read in process among them. These objects are Plans and detect; "+
				"they are not in catalog_withheld_objects, which counts what did not run. The reason is the "+
				"control plane's own word, as there. Most reasons are absent from a scrape that had no "+
				"objects under them; a few are published at zero regardless, because their zero is a claim "+
				"somebody acts on. Summed, these equal catalog_objects{disposition=\"CONFIG_NOTED\"}. "+
				"Reported by the leader only.", "reason"),
		noDataPlans: descriptor("catalog_no_data_plans",
			"Plans in the Catalog the leader last built that detect no-data, by where their expected set "+
				"comes from: the target's hosts, the groups the item has seen, or the item as a whole. "+
				"Only accepted Plans are here; one a no-data reason withheld is in "+
				"catalog_withheld_objects under that reason. "+
				"Read the two together, because a count of what is working answers nothing on its own: "+
				"these three plus catalog_withheld_objects summed over NO_DATA_CONFIG_INVALID and "+
				"NO_DATA_ROSTER_UNSUPPORTED, across every disposition, are the items that asked for "+
				"no-data detection. Summing that reason over every disposition is not optional - a "+
				"strategy refused for the first time is CONFIG_REJECTED and the same one is STALE_CONFIG "+
				"once its last good Plan is retained, so reading one disposition loses it on the round it "+
				"changes state. Reported by the leader only.", "source"),
		plansByWireFormat: descriptor("catalog_plans_by_wire_format",
			"Plans in the Catalog the leader last built, by the wire format their events are published as, "+
				"resolved the way the output sink resolves it from the frozen word and the strategy's snapshot "+
				"revision: python_compatible is the event the Python alert builder reads, standard_raw_event "+
				"the raw event the alert pipeline consumes, _other a word this build does not name. A "+
				"partition of sum(catalog_plans), every format present at zero. This is the number that "+
				"answers how many strategies publish the standard raw event; before it the word lived in "+
				"the Plan and on every event and reached no log, no metric and no page, and a reader who "+
				"searched the logs for standard_raw_event found zero lines and nearly filed that none do. "+
				"Read standard_raw_event against catalog_plans_by_wire_format{format=\"python_compatible\"} "+
				"and the source's revisions: a source that publishes no revisions sends every event the "+
				"Python-compatible way whatever the sink is wired for. Reported by the leader only.", "format"),
		requiredPoints: descriptor("catalog_required_history_points",
			"History points the Levels of the Catalog the leader last built require, summed over every "+
				"accepted Level including the no-data one. The denominator of the retention measurement: read "+
				"catalog_retained_history_points over this one for what the recovery slack in the retained history costs "+
				"the deployment. Both are points and not bytes -- bytes are what the retention pool is budgeted "+
				"in, and are read from the store's own retained-bytes metric across a release; points are their "+
				"proxy and the only one the leader can publish without reading the store. Reported by the leader only."),
		retentionPoints: descriptor("catalog_retained_history_points",
			"History points the Levels of the Catalog the leader last built retain, summed the same way. It "+
				"exceeds catalog_required_history_points by the recovery slack: the positions a recovery walk "+
				"needs to step over a rollout's hole and still reach the run of answered windows it requires. "+
				"Equal to it on a deployment where no Level passes both R5 gates, which is a real state and not "+
				"a broken one. Reported by the leader only."),
		slackLevels: descriptor("catalog_levels_with_retention_slack",
			"Levels of the Catalog the leader last built that retain more than they require, by which term of "+
				"their window dominates: window for a Level whose trigger window is the larger, recovery for one "+
				"whose consecutive-window run is. Both are counted because the slack's leading term is the trigger "+
				"window while the required size is the sum of both, so two Levels of the same required size cost "+
				"very differently and one count would hide it. Their sum is every Level both R5 gates admitted; "+
				"read it against catalog_plans for how much of the deployment pays. Reported by the leader only.", "dominant"),
		inertPlans: descriptor("catalog_inert_plans",
			"Plans in the Catalog the leader last built whose schedule cannot hold the wait their data "+
				"needs to land: their readiness boundary falls past their own completion deadline, so every "+
				"round binds every consumer unavailable and the Plan detects nothing, forever. They are "+
				"ACCEPTED and scheduled and execute, and nothing else says so -- the per-round "+
				"unavailability is indistinguishable from any other, which is why this exists. It is a "+
				"subset of catalog_plans, not a partition of it, and a steady zero is the expected reading. "+
				"Read it against sum(catalog_plans): a family whose expected value is zero cannot tell "+
				"'no Plan is inert' from 'nothing checked', and that sum is what says the check ran, "+
				"because the same loop over the same Plans produces both. Reported by the leader only."),
		globalStrategies: descriptor("catalog_global_strategies",
			"Strategies the source marks global (is_global_strategy) in the Catalog the leader last built, by "+
				"what the round did with them: accepted runs as a global strategy, global_unsupported was refused "+
				"as GLOBAL_STRATEGY_UNSUPPORTED - a strategy this build cannot yet run across businesses, which "+
				"stopped detecting unless its last good Plan was retained - and withheld was withheld for any "+
				"other reason, named in catalog_withheld_objects. A partition: the three add up to the global "+
				"strategies the source listed, each counted once whatever number of records it has, and all "+
				"three are published at zero, because 'no global strategy was refused' is a reading somebody acts "+
				"on. Reported by the leader only.", "outcome"),
		globalUnsupported: descriptor("catalog_global_strategies_unsupported",
			"The global_unsupported strategies of catalog_global_strategies by the word they were refused for "+
				"(query_kind, query_table, legacy_target, output_protocol, condition_ignored, business_dimension) and the source their query reads "+
				"(the catalog_plans source_semantics label, or promql); the pairs add up to that outcome. "+
				"This is what decides which query source alarmd learns to run globally next. Both labels are "+
				"closed sets, and only the pairs a round produced are published. Reported by the leader only.",
			"reason", "source_semantics"),
	}
}

func (c *catalogCompositionCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.queryGroups
	ch <- c.plans
	ch <- c.objects
	ch <- c.withheld
	ch <- c.noted
	ch <- c.noDataPlans
	ch <- c.plansByWireFormat
	ch <- c.inertPlans
	ch <- c.requiredPoints
	ch <- c.retentionPoints
	ch <- c.slackLevels
	ch <- c.globalStrategies
	ch <- c.globalUnsupported
}

func (c *catalogCompositionCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	source := c.source
	c.mu.Unlock()
	if source == nil {
		return
	}
	composition := source()
	if composition == nil {
		return
	}
	for semantics, count := range composition.QueryGroups {
		ch <- prometheus.MustNewConstMetric(c.queryGroups, prometheus.GaugeValue, float64(count), semantics)
	}
	for semantics, count := range composition.Plans {
		ch <- prometheus.MustNewConstMetric(c.plans, prometheus.GaugeValue, float64(count), semantics)
	}
	for disposition, count := range composition.Objects {
		ch <- prometheus.MustNewConstMetric(c.objects, prometheus.GaugeValue, float64(count), string(disposition))
	}
	for key, count := range composition.Withheld {
		ch <- prometheus.MustNewConstMetric(
			c.withheld, prometheus.GaugeValue, float64(count), string(key.Disposition), key.Reason,
		)
	}
	for reason, count := range composition.Noted {
		ch <- prometheus.MustNewConstMetric(c.noted, prometheus.GaugeValue, float64(count), reason)
	}
	for source, count := range composition.NoDataPlans {
		ch <- prometheus.MustNewConstMetric(c.noDataPlans, prometheus.GaugeValue, float64(count), string(source))
	}
	for format, count := range composition.PlansByWireFormat {
		ch <- prometheus.MustNewConstMetric(c.plansByWireFormat, prometheus.GaugeValue, float64(count), format)
	}
	ch <- prometheus.MustNewConstMetric(c.inertPlans, prometheus.GaugeValue, float64(composition.InertPlans))
	ch <- prometheus.MustNewConstMetric(c.requiredPoints, prometheus.GaugeValue, float64(composition.Retention.RequiredPoints))
	ch <- prometheus.MustNewConstMetric(c.retentionPoints, prometheus.GaugeValue, float64(composition.Retention.RetentionPoints))
	ch <- prometheus.MustNewConstMetric(c.slackLevels, prometheus.GaugeValue, float64(composition.Retention.LevelsWithSlackWindowDominant), "window")
	ch <- prometheus.MustNewConstMetric(c.slackLevels, prometheus.GaugeValue, float64(composition.Retention.LevelsWithSlackRecoveryDominant), "recovery")
	for outcome, count := range composition.GlobalStrategies {
		ch <- prometheus.MustNewConstMetric(c.globalStrategies, prometheus.GaugeValue, float64(count), outcome)
	}
	for key, count := range composition.GlobalUnsupported {
		ch <- prometheus.MustNewConstMetric(c.globalUnsupported, prometheus.GaugeValue, float64(count), key.Reason, key.QuerySource)
	}
}

// SetCatalogCompositionSource binds the process's last built Catalog
// composition to the collector. Until it is bound, and on any replica that
// never builds one, the collector emits nothing.
func (r *Recorder) SetCatalogCompositionSource(source func() *controlplane.CatalogComposition) {
	if r == nil || r.phaseTwo.catalogComposition == nil {
		return
	}
	r.phaseTwo.catalogComposition.mu.Lock()
	r.phaseTwo.catalogComposition.source = source
	r.phaseTwo.catalogComposition.mu.Unlock()
}
