// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

// The reasons a REAL_TIME item of a strategy scoped to a space is polled for its space's filter (016 B15): the
// unified query filters the polled read by the space route, so the realtime read has to apply the same filter, and
// one it cannot have is a polled read, whose result is the unified query's.
const (
	// ReasonRealtimeSpaceRouteUnread: the space route was not read - not rendered, the read failed or did not reach
	// this space yet - and the item has never been published with a filter to keep reading under.
	ReasonRealtimeSpaceRouteUnread = "REALTIME_SPACE_ROUTE_UNREAD"
	// The details of REALTIME_SPACE_ROUTE_UNREAD: no route is rendered to read; the round's read failed; the route is
	// read, and the item's space not yet - a space new this build, read the next round.
	realtimeSpaceRouteUnconfigured = "unconfigured"
	realtimeSpaceRouteReadFailed   = "read_failed"
	realtimeSpaceRouteNotYetRead   = "not_yet_read"
	// ReasonRealtimeSpaceTableAbsent: the space route has no entry for the item's table under the strategy's space,
	// or none for the space at all: the unified query reads nothing of it there.
	ReasonRealtimeSpaceTableAbsent = "REALTIME_SPACE_TABLE_ABSENT"
	// ReasonRealtimeSpaceFilterUnsupported: the table's filter cannot be judged on a realtime point - a key that is a
	// field path rather than a label, a label the storage adds and the stream does not carry, or a value that is not
	// a string; the detail names which.
	ReasonRealtimeSpaceFilterUnsupported = "REALTIME_SPACE_FILTER_UNSUPPORTED"
	// ReasonRealtimeSpaceTablesUndecided: the item's name reads more than one result table where the unified query reads
	// it - a data label's tables, and the name itself where it is a result table too - and the space's route does not
	// put the one filter on all of them: one is outside the space, or two carry different filters. The channel reads
	// one of them, and neither its record nor its points say which, so no filter the round could put on it is the
	// unified query's for certain. The detail names the table or the two.
	ReasonRealtimeSpaceTablesUndecided = "REALTIME_SPACE_TABLES_UNDECIDED"
)

// The details of REALTIME_SPACE_TABLES_UNDECIDED, each followed by the table or tables it is about.
const (
	realtimeSpaceTableOutsideSpace = "table_outside_space"
	realtimeSpaceFiltersDiffer     = "filters_differ"
)

// realtimeScopeStorageLabels are the labels the time series storage adds to a series as it stores it, which a
// realtime point never carries (realTimeDimensionsExcluded less the two the stream does carry): a filter on one
// would refuse every point.
var realtimeScopeStorageLabels = map[string]bool{"__bk_db__": true, "__name__": true, "db": true, "result_table_id": true}

// RealtimeSpaceKey is a space a round reads the route of: the strategy's tenant, and its space scope as its polled
// read names it (QueryPlanFacts.SpaceScope, "<type>__<id>").
type RealtimeSpaceKey struct {
	Tenant string
	Space  string
}

// RealtimeTableKey is the name a REAL_TIME item of a strategy scoped to a space reads its table by - its query's
// result table, or the data label where it names none (realtimeTable) - under the strategy's tenant. The unified query
// does not look a name up in a space's route as it is: it reads it as a data label first, and as a result table too
// where it has two parts (realtimeTableCandidates), so a round reads the name's data label and, for a name of two
// parts, whether that is a result table, before it reads the space's route of either.
type RealtimeTableKey struct {
	Tenant string
	Name   string
}

// RealtimeSpaceRouteKeys are the hashes a round reads: the space route the deployment renders, and beside it, under
// the prefix the unified query names all three by, the result tables of each data label and each result table's
// detail.
type RealtimeSpaceRouteKeys struct {
	Space, DataLabel, TableDetail string
}

// The type names the unified query and the writer put after the routes' common prefix.
const (
	realtimeSpaceRouteType     = "space_to_result_table"
	realtimeDataLabelRouteType = "data_label_to_result_table"
	realtimeTableDetailType    = "result_table_detail"
)

// RealtimeSpaceRouteKeysOf is the hashes beside the space route at key, false where key is not
// "<prefix>:space_to_result_table": the other two are then not where the unified query reads them, and a round reads
// no route (REALTIME_SPACE_ROUTE_UNREAD, read_failed) rather than look the names up as they are.
func RealtimeSpaceRouteKeysOf(key string) (RealtimeSpaceRouteKeys, bool) {
	prefix, found := strings.CutSuffix(key, ":"+realtimeSpaceRouteType)
	if !found || prefix == "" {
		return RealtimeSpaceRouteKeys{Space: key}, false
	}
	return RealtimeSpaceRouteKeys{Space: key, DataLabel: prefix + ":" + realtimeDataLabelRouteType,
		TableDetail: prefix + ":" + realtimeTableDetailType}, true
}

// realtimeTableSelf is the name as the unified query reads it as a result table: its first two parts, where it has
// both (structured.TableID.Split); a name of one part is only a data label.
func realtimeTableSelf(name string) (string, bool) {
	parts := strings.Split(name, ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	return parts[0] + "." + parts[1], true
}

// realtimeTableCandidates is the result tables the unified query reads for name, in its order (SpaceFilter.DataList):
// the data label's tables, then the name itself as a result table where it has two parts, each once.
func realtimeTableCandidates(name string, labelled []string) []string {
	candidates := make([]string, 0, len(labelled)+1)
	seen := make(map[string]bool, len(labelled)+1)
	for _, table := range labelled {
		if table != "" && !seen[table] {
			seen[table] = true
			candidates = append(candidates, table)
		}
	}
	if self, ok := realtimeTableSelf(name); ok && !seen[self] {
		candidates = append(candidates, self)
	}
	return candidates
}

// RealtimeSpaceRoutes is what a round read of the space route: the spaces it asked about, and for each the hash held,
// its whole value - every table of the space, as written. Rendered says the deployment reads a space route at all;
// Answered that this round's read came back; a space asked about and not in Values is one the route does not hold.
type RealtimeSpaceRoutes struct {
	// Rendered: the deployment renders a space route to read (config.SpaceRouteRedis). One that renders none reads
	// no item of a strategy scoped to a space in process: an unread route is not an unfiltered one, and reading it so
	// would alert on other businesses' hosts (REALTIME_SPACE_ROUTE_UNREAD, unconfigured).
	Rendered bool
	Answered bool
	Asked    map[RealtimeSpaceKey]struct{}
	Values   map[RealtimeSpaceKey]string
	// TablesAsked is the names the round read; Labels each one's data label value as the hash holds it, a JSON list
	// of result tables, absent for a name that is no data label; Tables, for the result table each name of two parts
	// reads as (realtimeTableSelf), whether the hash of details holds it.
	TablesAsked map[RealtimeTableKey]struct{}
	Labels      map[RealtimeTableKey]string
	Tables      map[RealtimeTableKey]bool
}

// realtimeSpaceRouteBatch bounds the fields of one HMGET.
const realtimeSpaceRouteBatch = 500

// ReadRealtimeSpaceRoutes reads the route of spaces from the hash at key, in batches of one HMGET each. A space's
// field is "<space>" or, where the writer runs multi-tenant, "<space>|<tenant>": both are asked, and the
// tenant-qualified one is taken where the hash holds it, as the unified query in multi-tenant mode reads it. An
// error is the read that did not come back; what came back before it is not used.
func ReadRealtimeSpaceRoutes(ctx context.Context, client redis.Cmdable, keys RealtimeSpaceRouteKeys, spaces []RealtimeSpaceKey,
	tables []RealtimeTableKey,
) (RealtimeSpaceRoutes, error) {
	routes := RealtimeSpaceRoutes{Asked: make(map[RealtimeSpaceKey]struct{}, len(spaces)), Values: map[RealtimeSpaceKey]string{}}
	if client == nil || keys.Space == "" || keys.DataLabel == "" || keys.TableDetail == "" {
		return RealtimeSpaceRoutes{}, errors.New("alarmd controlplane: no space route to read")
	}
	key := keys.Space
	ordered := make([]RealtimeSpaceKey, 0, len(spaces))
	for _, space := range spaces {
		if space.Space == "" {
			continue
		}
		if _, asked := routes.Asked[space]; !asked {
			routes.Asked[space] = struct{}{}
			ordered = append(ordered, space)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Tenant != ordered[j].Tenant {
			return ordered[i].Tenant < ordered[j].Tenant
		}
		return ordered[i].Space < ordered[j].Space
	})
	for start := 0; start < len(ordered); start += realtimeSpaceRouteBatch {
		batch := ordered[start:min(start+realtimeSpaceRouteBatch, len(ordered))]
		fields := make([]string, 0, 2*len(batch))
		for _, space := range batch {
			fields = append(fields, space.Space, space.Space+"|"+space.Tenant)
		}
		values, err := client.HMGet(ctx, key, fields...).Result()
		if err != nil {
			return RealtimeSpaceRoutes{}, err
		}
		for index, space := range batch {
			plain, qualified := values[2*index], values[2*index+1]
			if text, ok := qualified.(string); ok && space.Tenant != "" {
				routes.Values[space] = text
			} else if text, ok := plain.(string); ok {
				routes.Values[space] = text
			}
		}
	}
	if err := readRealtimeTables(ctx, client, keys, tables, &routes); err != nil {
		return RealtimeSpaceRoutes{}, err
	}
	routes.Rendered, routes.Answered = true, true
	return routes, nil
}

// readRealtimeTables reads, for each name, its data label's tables - the tenant-qualified field taken where the hash
// holds it, as the space's - and, for the result table a name of two parts reads as, whether the hash of details
// holds it in either form: held is a result table, the reading that keeps an item from reading another business's.
func readRealtimeTables(ctx context.Context, client redis.Cmdable, keys RealtimeSpaceRouteKeys, tables []RealtimeTableKey,
	routes *RealtimeSpaceRoutes,
) error {
	routes.TablesAsked = make(map[RealtimeTableKey]struct{}, len(tables))
	routes.Labels, routes.Tables = map[RealtimeTableKey]string{}, map[RealtimeTableKey]bool{}
	ordered := make([]RealtimeTableKey, 0, len(tables))
	for _, table := range tables {
		if table.Name == "" {
			continue
		}
		if _, asked := routes.TablesAsked[table]; !asked {
			routes.TablesAsked[table] = struct{}{}
			ordered = append(ordered, table)
		}
	}
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].Tenant != ordered[j].Tenant {
			return ordered[i].Tenant < ordered[j].Tenant
		}
		return ordered[i].Name < ordered[j].Name
	})
	for start := 0; start < len(ordered); start += realtimeSpaceRouteBatch {
		batch := ordered[start:min(start+realtimeSpaceRouteBatch, len(ordered))]
		fields := make([]string, 0, 2*len(batch))
		for _, table := range batch {
			fields = append(fields, table.Name, table.Name+"|"+table.Tenant)
		}
		values, err := client.HMGet(ctx, keys.DataLabel, fields...).Result()
		if err != nil {
			return err
		}
		pipe := client.Pipeline()
		held := make(map[RealtimeTableKey][2]*redis.BoolCmd, len(batch))
		for index, table := range batch {
			plain, qualified := values[2*index], values[2*index+1]
			if text, ok := qualified.(string); ok && table.Tenant != "" {
				routes.Labels[table] = text
			} else if text, ok := plain.(string); ok {
				routes.Labels[table] = text
			}
			if self, ok := realtimeTableSelf(table.Name); ok {
				selfKey := RealtimeTableKey{Tenant: table.Tenant, Name: self}
				if _, queued := held[selfKey]; !queued {
					held[selfKey] = [2]*redis.BoolCmd{pipe.HExists(ctx, keys.TableDetail, self),
						pipe.HExists(ctx, keys.TableDetail, self+"|"+table.Tenant)}
				}
			}
		}
		if len(held) == 0 {
			continue
		}
		if _, err := pipe.Exec(ctx); err != nil {
			return err
		}
		for self, cmds := range held {
			routes.Tables[self] = cmds[0].Val() || cmds[1].Val()
		}
	}
	return nil
}

// key is the round key's share of the routes read: which spaces were asked, and what each held, so that a route
// that changed rebuilds the round.
func (routes RealtimeSpaceRoutes) key() string {
	if !routes.Rendered {
		return "unrendered"
	}
	if !routes.Answered {
		return "unanswered"
	}
	asked := make([]string, 0, len(routes.Asked)+len(routes.TablesAsked))
	for space := range routes.Asked {
		asked = append(asked, fmt.Sprintf("%q/%q=%q", space.Tenant, space.Space, routes.Values[space]))
	}
	for table := range routes.TablesAsked {
		self, _ := realtimeTableSelf(table.Name)
		asked = append(asked, fmt.Sprintf("table %q/%q=%q %q=%t", table.Tenant, table.Name, routes.Labels[table], self,
			routes.Tables[RealtimeTableKey{Tenant: table.Tenant, Name: self}]))
	}
	sort.Strings(asked)
	digest, err := contract.DeriveCanonicalDigestV2("alarmd-realtime-space-routes-v1", asked)
	if err != nil {
		return "undigestable:" + err.Error()
	}
	return digest
}

// realtimeSpaceEntry is one table's entry in a space's route, as the writer writes it and the unified query reads it
// (SpaceResultTable.Filters).
type realtimeSpaceEntry struct {
	Filters []map[string]any `json:"filters"`
}

// realtimeScopeRead is what a space's route said of a table: its filter, normalized, or why it gives none.
type realtimeScopeRead struct {
	scope          [][]contract.RealtimeConditionV2
	reason, detail string
	// unreadable is a value that did not decode as a route: read as a failed read, as the unified query keeps the
	// route it had when one does not decode.
	unreadable bool
}

// realtimeScopeOf is the filter value - a space's whole route - puts on the tables the unified query reads for the
// name (realtimeTableCandidates), as the round read the name's data label and whether it is a result table:
//   - none of them in the space: the unified query reads nothing of it there (REALTIME_SPACE_TABLE_ABSENT);
//   - some outside the space - a data label's table, or the name itself where it is a result table too - or two in it
//     under different filters: the channel reads one of them, its record and its points do not say which, and the
//     filter of one would let in what the unified query does not read of another
//     (REALTIME_SPACE_TABLES_UNDECIDED, the table or tables named);
//   - all in the space under one filter: that filter, whichever table the channel reads.
//
// A value, a data label's list, or a name of two parts whose detail was not read, that did not decode or was not
// read, is a read that failed.
func (routes RealtimeSpaceRoutes) realtimeScopeOf(value string, table RealtimeTableKey) realtimeScopeRead {
	var entries map[string]realtimeSpaceEntry
	if err := json.Unmarshal([]byte(value), &entries); err != nil {
		return realtimeScopeRead{unreadable: true}
	}
	var labelled []string
	if text, held := routes.Labels[table]; held {
		if err := json.Unmarshal([]byte(text), &labelled); err != nil {
			return realtimeScopeRead{unreadable: true}
		}
	}
	candidates := realtimeTableCandidates(table.Name, labelled)
	inside := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if _, found := entries[candidate]; found {
			inside = append(inside, candidate)
		}
	}
	if len(inside) == 0 {
		return realtimeScopeRead{reason: ReasonRealtimeSpaceTableAbsent, detail: dispositionDetail("the space route holds no " + table.Name)}
	}
	labels := make(map[string]bool, len(labelled))
	for _, labelledTable := range labelled {
		labels[labelledTable] = true
	}
	for _, candidate := range candidates {
		if _, found := entries[candidate]; found {
			continue
		}
		if !labels[candidate] {
			// The name itself, read as a result table: one only where the details hold it - the channel then reads it
			// before any of the data label's (by name first) - and nothing the unified query reads otherwise.
			isTable, read := routes.Tables[RealtimeTableKey{Tenant: table.Tenant, Name: candidate}]
			if !read {
				return realtimeScopeRead{unreadable: true}
			}
			if !isTable {
				continue
			}
		}
		return realtimeScopeRead{reason: ReasonRealtimeSpaceTablesUndecided,
			detail: dispositionDetail(realtimeSpaceTableOutsideSpace + " " + candidate)}
	}
	var scope realtimeScopeRead
	for index, candidate := range inside {
		read := realtimeScopeOfEntry(entries[candidate])
		if read.reason != "" {
			return read
		}
		if index == 0 {
			scope = read
			continue
		}
		if !realtimeScopesEqual(scope.scope, read.scope) {
			return realtimeScopeRead{reason: ReasonRealtimeSpaceTablesUndecided,
				detail: dispositionDetail(realtimeSpaceFiltersDiffer + " " + inside[0] + " " + candidate)}
		}
	}
	return scope
}

// realtimeScopesEqual is whether two normalized filters are the same filter.
func realtimeScopesEqual(left, right [][]contract.RealtimeConditionV2) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if realtimeScopeGroupText(left[index]) != realtimeScopeGroupText(right[index]) {
			return false
		}
	}
	return true
}

// realtimeScopeOfEntry is the filter a table's entry in a space's route puts on it, normalized, or why it gives none.
func realtimeScopeOfEntry(entry realtimeSpaceEntry) realtimeScopeRead {
	filters := make([]map[string]string, 0, len(entry.Filters))
	for index, filter := range entry.Filters {
		group := make(map[string]string, len(filter))
		for key, raw := range filter {
			text, isString := raw.(string)
			switch {
			case !isString && raw != nil:
				return realtimeScopeRead{reason: ReasonRealtimeSpaceFilterUnsupported,
					detail: dispositionDetail(fmt.Sprintf("filter %d's %s is not a string", index, key))}
			case raw == nil || text == "":
				// Dropped as the unified query drops an empty value.
				continue
			case strings.Contains(key, "."):
				return realtimeScopeRead{reason: ReasonRealtimeSpaceFilterUnsupported,
					detail: dispositionDetail(fmt.Sprintf("filter %d's %s is a field path, not a label", index, key))}
			case realtimeScopeStorageLabels[key]:
				return realtimeScopeRead{reason: ReasonRealtimeSpaceFilterUnsupported,
					detail: dispositionDetail(fmt.Sprintf("filter %d's %s is a label the storage adds", index, key))}
			}
			group[key] = text
		}
		filters = append(filters, group)
	}
	return realtimeScopeRead{scope: contract.NormalizeRealtimeScope(filters)}
}

// publishedRealtimeScopes is the filter each REAL_TIME item read in process was last published with, by item: what
// a round that cannot read the route keeps reading it under, a Leader new to its term included. An item published
// with no filter is present with none.
func publishedRealtimeScopes(lastGood *PublishedSnapshot) map[contract.RealtimeItemKey][][]contract.RealtimeConditionV2 {
	if lastGood == nil {
		return nil
	}
	scopes := map[contract.RealtimeItemKey][][]contract.RealtimeConditionV2{}
	for _, group := range lastGood.QueryGroups {
		for _, plan := range group.Plans {
			if item := plan.Plan.Realtime; item != nil {
				scopes[item.Item] = item.Scope
			}
		}
	}
	return scopes
}

// scopeOf is the filter a REAL_TIME item reads under this round, or why it is polled: none for a strategy of the
// global business, whose polled read names no space; the route's, read this round, for the space the strategy is
// scoped to; and where the route was not read for it this round, or did not decode, the filter it was last
// published with.
func (input RealtimeInput) scopeOf(candidate *realtimeCandidate, space RealtimeSpaceKey, global bool) realtimeScopeRead {
	if global {
		return realtimeScopeRead{}
	}
	routes := input.SpaceRoutes
	if !routes.Rendered {
		// No route is rendered to read: a filter published before the route was read is none, and keeping it would
		// read the item unfiltered - polled by name instead, whatever it was published with.
		return realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: realtimeSpaceRouteUnconfigured}
	}
	detail := realtimeSpaceRouteNotYetRead
	if !routes.Answered {
		detail = realtimeSpaceRouteReadFailed
	}
	if _, asked := routes.Asked[space]; routes.Answered && asked {
		value, held := routes.Values[space]
		if !held {
			return realtimeScopeRead{reason: ReasonRealtimeSpaceTableAbsent,
				detail: dispositionDetail("the space route holds no " + space.Space)}
		}
		// A name new this build is read the next round, as a space new this build is (not_yet_read).
		table := RealtimeTableKey{Tenant: space.Tenant, Name: candidate.resultTable}
		if _, named := routes.TablesAsked[table]; named {
			read := routes.realtimeScopeOf(value, table)
			if !read.unreadable {
				return read
			}
			// A route, or a data label's tables, that does not decode is a read that failed (section 4), as the
			// unified query reads it.
			detail = realtimeSpaceRouteReadFailed
		}
	}
	if scope, published := input.publishedScopes[candidate.key]; published {
		return realtimeScopeRead{scope: scope}
	}
	return realtimeScopeRead{reason: ReasonRealtimeSpaceRouteUnread, detail: detail}
}

// ReasonRealtimeScopeNarrowedNoDataUndecided notes a REAL_TIME item whose space filter this build introduces or
// narrows while it detects no-data by groups that carry none of the filter's labels: its no-data history keeps the
// groups the filter now turns away, which may then be reported absent - the known limit of b15 section 8, one line
// where it may happen, naming the Plan and the table.
const ReasonRealtimeScopeNarrowedNoDataUndecided = "REALTIME_SCOPE_NARROWED_NO_DATA_UNDECIDED"

// realtimeScopeNarrows is whether scope introduces a filter or narrows the one the item was published with: some
// group it was published with is no longer one of scope's. Widening, and no change, is not.
func realtimeScopeNarrows(previous [][]contract.RealtimeConditionV2, published bool, scope [][]contract.RealtimeConditionV2) bool {
	if len(scope) == 0 {
		return false
	}
	if !published || len(previous) == 0 {
		return true
	}
	groups := make(map[string]struct{}, len(scope))
	for _, group := range scope {
		groups[realtimeScopeGroupText(group)] = struct{}{}
	}
	for _, group := range previous {
		if _, kept := groups[realtimeScopeGroupText(group)]; !kept {
			return true
		}
	}
	return false
}

func realtimeScopeGroupText(group []contract.RealtimeConditionV2) string {
	parts := make([]string, len(group))
	for index, condition := range group {
		parts[index] = fmt.Sprintf("%q=%q", condition.Key, condition.Values)
	}
	return strings.Join(parts, ",")
}

// realtimeScopeDecidesNoData is whether the Plan's no-data groups can be judged by scope: it detects no no-data, or
// its groups carry every label of some group of the filter - the groups a narrowed filter turns away are then
// named as hosts of another business are, and not reported absent - or they carry a host's identity, whose
// leaving the business already takes it out (the out-of-business rule), so a note would only be noise.
func realtimeScopeDecidesNoData(plan FrozenPlan, scope [][]contract.RealtimeConditionV2) bool {
	noData := plan.Plan.NoData
	if noData == nil {
		return true
	}
	carried := make(map[string]bool, len(noData.AggDimension))
	for _, dimension := range noData.AggDimension {
		carried[dimension] = true
	}
	if carried["bk_target_ip"] || carried["bk_host_id"] {
		return true
	}
	for _, group := range scope {
		all := true
		for _, condition := range group {
			if !carried[condition.Key] {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// realtimeScopeNarrowedNote is the note a build writes on such a Plan (ReasonRealtimeScopeNarrowedNoDataUndecided).
func realtimeScopeNarrowedNote(sourceID, table string) ObjectDisposition {
	return ObjectDisposition{SourceID: sourceID, Scope: "PLAN", Disposition: DispositionConfigNoted,
		Reason: ReasonRealtimeScopeNarrowedNoDataUndecided, FieldPath: "items[0].no_data_config.agg_dimension",
		Detail: dispositionDetail("the space filter on " + table + " narrowed; the no-data groups carry none of its labels")}
}

// withRealtimeScope is plan reading under scope, its revision derived again: the scope is part of the Plan's meaning
// (016 B15 S4), and the candidate's Plan, cached with its document, is left as it was.
func withRealtimeScope(plan FrozenPlan, scope [][]contract.RealtimeConditionV2) (FrozenPlan, error) {
	if len(scope) == 0 || plan.Plan.Realtime == nil {
		return plan, nil
	}
	item := *plan.Plan.Realtime
	item.Scope = scope
	plan.Plan.Realtime = &item
	revision, err := contract.DeriveCanonicalDigestV2("alarmd-plan-semantics-v1", plan.Plan)
	if err != nil {
		return FrozenPlan{}, err
	}
	plan.PlanRevision = revision
	return plan, nil
}
