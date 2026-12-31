// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

// Package cmdbcache reads the CMDB caches that bk-monitor-worker maintains, so
// alarmd can enrich a series with the facts its strategy filters on.
//
// The caches are a bypass around the Python alert chain: bmw refreshes them
// from CMDB by resource watch plus a periodic full pass, in this same
// repository. Reading them therefore does not tie the Go chain's completeness
// to Python being alive.
//
// The whole host cache is held in memory and replaced wholesale on refresh.
// A per-series Redis lookup would add roughly one round trip per evaluation on
// top of the runtime traffic; the cache is a few thousand hosts, so a snapshot
// costs a few megabytes and turns matching into a map lookup.
package cmdbcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-redis/redis/v8"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/contract"
)

const (
	hostCacheSuffix            = "cache.cmdb.host"
	serviceInstanceCacheSuffix = "cache.cmdb.service_instance"
	topoCacheSuffix            = "cache.cmdb.topo"
	// agentCacheSuffix is the agent id -> host id hash the platform's CMDB
	// cache writer publishes beside the host hash (Python's
	// HostAgentIDManager, the cmdb.agent_id hash).
	agentCacheSuffix       = "cache.cmdb.agent_id"
	hostTopoRefreshedField = "cache.cmdb_last_refresh_all_time.host_topo"
	// hostTopoPublishedField is when the CMDB cache writer published the
	// host and topology hashes this index read: a String of epoch seconds it
	// writes in the same atomic step as the hashes, only when a publish
	// succeeds. hostTopoRefreshedField is another writer's attempt time,
	// written whether its pass succeeded or not; the two are kept apart.
	hostTopoPublishedField = "cache.cmdb_published_at.host_topo"
	// serviceInstancePublishedField is the same writer's publish time for
	// the service instance hash, which it publishes in a group of its own on
	// its own schedule. Not judged on: it is read only to know whether that
	// hash has moved since the held index read it (Store.Refresh).
	serviceInstancePublishedField = "cache.cmdb_published_at.service_instance"
	scanBatch                     = int64(1000)
	// clusterBusinessCacheSuffix is the BCS cluster -> business hash the
	// platform's CMDB cache writer publishes beside the host hash, in the
	// same round: field the cluster id, value the business id in decimal.
	clusterBusinessCacheSuffix = "cache.cmdb.bcs_cluster_business"
	// MaxClusterBusinesses bounds the clusters one load keeps. A tenant has
	// clusters by the hundreds, a large one by the thousands; a hash past
	// this is not a cluster list, and loading it whole would put an
	// unbounded writer mistake into every replica's memory. Clusters past
	// the bound are counted as truncated and attribute as unmapped.
	MaxClusterBusinesses = 1 << 16
	// namespaceBusinessCacheSuffix is the BCS cluster + namespace ->
	// business hash published beside it: field "cluster|namespace", value
	// the business id in decimal.
	namespaceBusinessCacheSuffix = "cache.cmdb.bcs_namespace_business"
	// MaxNamespaceBusinesses bounds the namespaces one load keeps, on the
	// same reasoning as MaxClusterBusinesses at a namespace's scale.
	MaxNamespaceBusinesses = 1 << 18
)

// HostFacts is what enrichment knows about one host.
//
// It is a record of facts, not a projection for one filter: new fullers add
// fields here and nothing downstream reads it positionally. TopoNodes is a set
// because a host belongs to every node on every topology link it has - a host
// in three modules carries three chains of business, set and module, and a
// target naming any one of them includes it.
type HostFacts struct {
	HostID     string
	IP         string
	CloudID    string
	BusinessID string
	TopoNodes  []string
	State      string
	// AgentID is the agent the host record says it carries: the agent hash
	// places a record on a host only when the host agrees (host.py:207-221).
	AgentID string
	// ModelID and ModelInstID are the canonical instance identity the writer
	// adds beside the host id. Empty on a record written before it did.
	ModelID     string
	ModelInstID string
	// address is the tenant and ip_cloud key of the host's target address,
	// empty when the writer put no whole one on it: how an ip_cloud target
	// maps its hosts to the keys records are read by.
	address hostAddress
	read    recordRead
}

// recordRead is the record some facts were read from, by its text, and how
// many of its topology nodes were refused: what a later load needs to file
// the same facts again for the same text without reading it.
type recordRead struct {
	text         recordText
	refusedNodes int32
}

// ServiceInstanceFacts is what enrichment knows about one service instance:
// the host it runs on and the topology of its module. An instance sits in
// exactly one module, so unlike a host it has one chain, and a target naming
// any node of that chain includes it.
type ServiceInstanceFacts struct {
	ID        string
	HostID    string
	IP        string
	CloudID   string
	TopoNodes []string
	read      recordRead
}

// Index is an immutable snapshot. The facts it holds are never changed once
// filed, and an index read over another holds the other's facts for every
// record that is the same in both. Refreshes publish a new one; readers keep
// using the one they hold, so a refresh never leaves a half-built view visible.
type Index struct {
	byIdentity map[string]*HostFacts
	// byAgent is the agent id -> host id hash; agentsUnreadable says this
	// load could not read it, so a record named by an agent cannot be placed
	// by it and its host facts are unavailable rather than unknown.
	byAgent          map[string]string
	agentsUnreadable bool
	// byHostID is the canonical host presence table already used to deduplicate
	// a load. An absent address is not evidence that the host was deleted.
	byHostID         map[string]*HostFacts
	hosts            int
	serviceInstances map[string]*ServiceInstanceFacts
	// byNode is the reverse of every host's topology links, keyed by
	// "biz|obj|inst": the hosts a dynamic topology reference resolves to.
	// Built once per load so a resolution is a lookup, never a scan.
	byNode map[string][]*HostFacts
	// hostedNodes are the "obj|inst" nodes that hold a host under any
	// business, so a reference under the wrong business can be told from a
	// node that holds no host anywhere.
	hostedNodes map[string]struct{}
	// topoNodes are the "obj|inst" fields of the topology cache, read so a
	// reference to a node that does not exist can be told apart from a node
	// that exists and holds no host. Nil when the topology cache was not
	// read; empty when it was read and holds nothing.
	topoNodes map[string]struct{}
	// byModelInstance is every host that carries the canonical (model,
	// instance) identity, keyed "model|instance": how a model_inst_id target
	// read by host identity finds the host a static member names. models are
	// the models those hosts carry.
	byModelInstance map[string]*HostFacts
	models          map[string]struct{}
	// hostsAt is the hosts at each target address and how many: an address
	// two hosts of one tenant share names neither of them. It holds only
	// hosts the writer put a whole target address on, so a cache whose
	// writer puts none costs nothing here.
	hostsAt           map[hostAddress]addressHosts
	builtAt           time.Time
	sourceRefreshedAt time.Time
	// publishedAt is when the writer published what this index read, and
	// zero when the writer publishes no such time.
	publishedAt time.Time
	// serviceInstancePublishedAt is when the writer published the service
	// instance hash this index read, zero when it says nothing about it.
	serviceInstancePublishedAt time.Time
	// clusterBusiness is the business of each BCS cluster the writer
	// published, by cluster id: how a global business Plan's event on
	// Kubernetes data that names no business finds the one it belongs to.
	// Read in the same load as the hosts, and optional to it: a mapping
	// that cannot be read does not stop the hosts from refreshing.
	clusterBusiness businessMapping
	// namespaceBusiness is the business of each namespace of a cluster, by
	// "cluster|namespace", consulted before the cluster's own business: a
	// namespace of a cluster shared across businesses belongs to the
	// business using it. Optional in the same way.
	namespaceBusiness businessMapping
	// refused is what this load read of the host and service instance
	// hashes and could not use.
	refused RefusedRecords
	// refusedInstanceNodes is how many of refused.TopoNodes the service
	// instance hash's records had, so that hash can be read again alone.
	refusedInstanceNodes int
}

// RefusedRecords is what one load read of the host and service instance
// hashes and could not use: fields whose record does not decode, and the
// topology nodes of decoded records that do not decode to an object and a
// numeric instance. Each is taken as absent, as it always was - a record
// the writer got wrong is the same as one it deleted - and a node lost
// this way is one a topology target silently does not match. These say how
// many; the records themselves are read back from the cache by field.
//
// Hosts counts fields, not hosts: the writer publishes every host under
// its "ip|cloud" field and its host id field, so one bad host record is
// usually two, and a record that does not decode cannot say which host it
// is. A topology node is counted once per record, and a host's once, from
// the first of its two fields that is read.
type RefusedRecords struct {
	Hosts            int
	ServiceInstances int
	TopoNodes        int
}

func (refused *RefusedRecords) host() { refused.Hosts++ }

func (refused *RefusedRecords) serviceInstance() { refused.ServiceInstances++ }

func (refused *RefusedRecords) topoNodes(nodes int) { refused.TopoNodes += nodes }

// MappingStats describes one published business mapping the index read:
// the entries held, the fields the latest load that read the hash left out
// as not a positive business or past the bound, and whether the latest load
// could not read it (the entries and counts are then the last read's) or
// found no hash under its key (nothing is held).
type MappingStats struct {
	Held       int
	Refused    int
	Truncated  int
	ReadFailed bool
	// Missing says the latest load found no hash under the mapping's key.
	Missing bool
}

func (mapping businessMapping) stats() MappingStats {
	return MappingStats{Held: len(mapping.entries), Refused: mapping.refused, Truncated: mapping.truncated,
		ReadFailed: mapping.readFailed, Missing: mapping.missing}
}

// businessMapping is one published "key -> business" hash read into the
// index: the entries held, and the fields the load left out - refused for a
// business that is not a positive integer or an empty key, truncated past
// the bound.
//
// readFailed says this load could not read the hash at all. The mapping is
// optional beside the hosts it is published with, so a read that fails -
// a hash the writer wrote as another type, one scan that timed out - must
// not hold back the host index every strategy filters on. The load goes on
// without it and says so; the store then carries the entries of the index
// it replaces, so one failed read does not turn every mapped event into an
// unmapped one, and the flag stays up until a read succeeds. It is tried
// again at every refresh, alone when the hosts are not read again
// (ReadUnreadMappings).
//
// missing says this load found no hash under the key. The writer cannot
// state an empty mapping: it publishes a mapping by renaming a staging hash
// over the key and deleting the staging placeholder, and a hash left with no
// fields does not exist in Redis. So a tenant with no clusters, a mapping the
// writer left out of every round since its key expired (it leaves a mapping
// out of a round whose query failed, and the old one stands until its TTL),
// and a writer that does not publish it at all all read as a missing key.
// The writer already keeps its last good mapping through its own failed
// rounds, up to the key's TTL; a key gone is past that, and the reader does
// not extend it. A missing key maps nothing, and it is named (missing), so an
// event that would have used it is counted unmapped with the reason in view.
type businessMapping struct {
	entries    map[string]string
	refused    int
	truncated  int
	readFailed bool
	missing    bool
}

// add records one page of field, value pairs, up to bound entries.
func (mapping *businessMapping) add(fields []string, bound int) {
	if mapping.entries == nil {
		mapping.entries = make(map[string]string)
	}
	for index := 0; index+1 < len(fields); index += 2 {
		key := strings.TrimSpace(fields[index])
		if key == "" {
			mapping.refused++
			continue
		}
		if _, seen := mapping.entries[key]; seen {
			continue
		}
		business, err := strconv.ParseInt(strings.TrimSpace(fields[index+1]), 10, 64)
		if err != nil || business <= 0 {
			mapping.refused++
			continue
		}
		if len(mapping.entries) >= bound {
			mapping.truncated++
			continue
		}
		mapping.entries[key] = strconv.FormatInt(business, 10)
	}
}

// carriedFrom is this mapping, or, when this load could not read the key, the
// previous one - its entries and its counts - flagged read_failed, however
// many loads in a row fail. A missing key and a hash whose every field was
// refused were both read: they stand as read, with no entries.
func (mapping businessMapping) carriedFrom(previous businessMapping) businessMapping {
	if !mapping.readFailed {
		return mapping
	}
	previous.readFailed, previous.missing = true, false
	return previous
}

// LookupModelInstance finds the host carrying the canonical (model,
// instance) identity, and false when the cache lists none.
func (index *Index) LookupModelInstance(model, instance string) (*HostFacts, bool) {
	if index == nil || model == "" || instance == "" {
		return nil, false
	}
	facts, found := index.byModelInstance[model+"|"+instance]
	return facts, found
}

// ListsModel says the cache lists at least one host under the canonical
// model: a static member of that model the index does not find is a host
// that is gone, not a model the cache cannot place.
func (index *Index) ListsModel(model string) bool {
	if index == nil {
		return false
	}
	_, listed := index.models[model]
	return listed
}

// TopologyAnswer is what the index says about one dynamic topology
// reference.
type TopologyAnswer struct {
	// Resolved says the index can answer at all: it holds hosts and it read
	// the topology cache. Without it Hosts being empty means nothing.
	Resolved bool
	// NodeKnown says the topology cache lists the node. A reference to a
	// node the cache does not list is a dangling configuration, not an
	// empty node.
	NodeKnown bool
	// HostedElsewhere says the node holds hosts, but under another business
	// than the reference names: a node belongs to exactly one business, so
	// this is a reference written against the wrong business, not an empty
	// node either.
	HostedElsewhere bool
	Hosts           []*HostFacts
}

// Topology answers a dynamic topology reference from the reverse index. The
// hosts are read under the reference's business: the same node id under two
// businesses holds two host sets, and the reference names which. Whether
// the node exists is answered without the business, because the topology
// cache's field is "obj|inst" alone; a reference to a node that exists in
// another business therefore reads as a known node with no host here, not
// as a dangling one.
func (index *Index) Topology(businessID, objectID, instanceID string) TopologyAnswer {
	if index == nil || index.hosts == 0 || index.topoNodes == nil {
		return TopologyAnswer{}
	}
	node := objectID + "|" + instanceID
	_, known := index.topoNodes[node]
	hosts := index.byNode[businessID+"|"+node]
	_, hosted := index.hostedNodes[node]
	return TopologyAnswer{Resolved: true, NodeKnown: known, HostedElsewhere: len(hosts) == 0 && hosted, Hosts: hosts}
}

// TopologyNodes is how many nodes the topology cache listed, for health.
func (index *Index) TopologyNodes() int {
	if index == nil {
		return 0
	}
	return len(index.topoNodes)
}

func (index *Index) Hosts() int {
	if index == nil {
		return 0
	}
	return index.hosts
}

// ServiceInstances is how many service instances the index holds.
func (index *Index) ServiceInstances() int {
	if index == nil {
		return 0
	}
	return len(index.serviceInstances)
}

func (index *Index) BuiltAt() time.Time {
	if index == nil {
		return time.Time{}
	}
	return index.builtAt
}

// SourceRefreshedAt is when bmw last attempted a full host-topology pass,
// whether it succeeded or not. It is shown, not decided on.
func (index *Index) SourceRefreshedAt() time.Time {
	if index == nil {
		return time.Time{}
	}
	return index.sourceRefreshedAt
}

// PublishedAt is when the writer published the host and topology hashes this
// index read, and zero when it publishes no such time. It bounds how stale
// the facts are independently of how recently alarmd read them: a fresh read
// of a cache the writer stopped publishing is still stale.
func (index *Index) PublishedAt() time.Time {
	if index == nil {
		return time.Time{}
	}
	return index.publishedAt
}

// Lookup resolves one identity key: either "ip|cloud" or a bare host id, the
// two shapes bmw writes into the same hash.
func (index *Index) Lookup(key string) (*HostFacts, bool) {
	if index == nil || key == "" {
		return nil, false
	}
	facts, found := index.byIdentity[key]
	return facts, found
}

// LookupClusterBusiness is the business the writer published for one BCS
// cluster, and false for a cluster it did not publish.
func (index *Index) LookupClusterBusiness(clusterID string) (string, bool) {
	if index == nil || clusterID == "" {
		return "", false
	}
	business, found := index.clusterBusiness.entries[clusterID]
	return business, found
}

// LookupNamespaceBusiness is the business the writer published for one
// namespace of one BCS cluster, and false for a pair it did not publish.
func (index *Index) LookupNamespaceBusiness(clusterID, namespace string) (string, bool) {
	if index == nil || clusterID == "" || namespace == "" {
		return "", false
	}
	business, found := index.namespaceBusiness.entries[clusterID+"|"+namespace]
	return business, found
}

// ClusterBusinessStats describes the cluster mapping the index holds.
func (index *Index) ClusterBusinessStats() MappingStats {
	if index == nil {
		return MappingStats{}
	}
	return index.clusterBusiness.stats()
}

// NamespaceBusinessStats describes the namespace mapping the index holds.
func (index *Index) NamespaceBusinessStats() MappingStats {
	if index == nil {
		return MappingStats{}
	}
	return index.namespaceBusiness.stats()
}

// Refused is what the load that built this index read and could not use.
func (index *Index) Refused() RefusedRecords {
	if index == nil {
		return RefusedRecords{}
	}
	return index.refused
}

// carryOptional takes over, from the index this one replaces, the optional
// mappings this load could not read (see carriedFrom).
func (index *Index) carryOptional(previous *Index) {
	if index == nil || previous == nil {
		return
	}
	index.clusterBusiness = index.clusterBusiness.carriedFrom(previous.clusterBusiness)
	index.namespaceBusiness = index.namespaceBusiness.carriedFrom(previous.namespaceBusiness)
}

// LookupAgent finds the host an agent id names: the host the agent hash points
// at, and only if that host's own record carries the same agent id - Python
// returns nothing otherwise (host.py:207-221). The second result says the
// agent hash could not be read, which is not "no such agent".
func (index *Index) LookupAgent(agent string) (*HostFacts, bool, bool) {
	if index == nil || agent == "" {
		return nil, false, false
	}
	if index.agentsUnreadable {
		return nil, false, true
	}
	hostID, found := index.byAgent[agent]
	if !found {
		return nil, false, false
	}
	host, found := index.byHostID[hostID]
	if !found || host.AgentID != agent {
		return nil, false, false
	}
	return host, true, false
}

// LookupServiceInstance resolves one service-instance id.
func (index *Index) LookupServiceInstance(id string) (*ServiceInstanceFacts, bool) {
	if index == nil || id == "" {
		return nil, false
	}
	facts, found := index.serviceInstances[id]
	return facts, found
}

type Reader struct {
	client redis.Cmdable
	prefix string
	// loaded says a load has built an index. The first is waited on, by the
	// replica's start or by a tenant's first Slot, and runs at full speed;
	// every read after it runs beside the Slots and makes way for them.
	loaded atomic.Bool
	sleep  func(time.Duration)
}

// A read beside the Slots works for readSlice at a time and then sleeps
// readRest. It has to sleep, not only yield: a goroutine that yields is run
// again before the network is polled, so with one P a Redis answer another
// goroutine waits for would still be found only when the runtime's monitor
// looks, ten milliseconds apart. Half the P is what the read takes at most,
// and it takes about twice as long for it, against a publish minutes apart.
const (
	readSlice = 2 * time.Millisecond
	readRest  = 2 * time.Millisecond
)

// pacer makes a read that decodes many records give way. The zero pacer
// never does.
type pacer struct {
	sleep   func(time.Duration) // nil: not paced
	started time.Time
}

// arrive starts a slice: a page has just been read, and the goroutine was
// off the P waiting for it.
func (pace *pacer) arrive() {
	if pace.sleep != nil {
		pace.started = time.Now()
	}
}

// step is called between records.
func (pace *pacer) step() {
	if pace.sleep != nil && time.Since(pace.started) >= readSlice {
		pace.sleep(readRest)
		pace.started = time.Now()
	}
}

// NewReader builds a reader over the platform's CMDB cache. The prefix is the
// platform key prefix - the same one the strategy snapshot uses - and the
// cache key is derived from it, never configured separately: two spellings of
// one location is how a reader ends up silently pointed at nothing.
func NewReader(client redis.Cmdable, prefix string) (*Reader, error) {
	if client == nil {
		return nil, fmt.Errorf("alarmd cmdbcache: a redis client is required")
	}
	prefix = strings.TrimSuffix(strings.TrimSpace(prefix), ".")
	if prefix == "" {
		return nil, fmt.Errorf("alarmd cmdbcache: a non-empty platform key prefix is required")
	}
	return &Reader{client: client, prefix: prefix, sleep: time.Sleep}, nil
}

func (reader *Reader) hostKey() string {
	return reader.prefix + "." + hostCacheSuffix
}

func (reader *Reader) serviceInstanceKey() string {
	return reader.prefix + "." + serviceInstanceCacheSuffix
}

// HostCacheKey and ServiceInstanceCacheKey are the two hashes this reader
// loads, for a reader that looks up one record in them instead.
func (reader *Reader) HostCacheKey() string { return reader.hostKey() }

func (reader *Reader) ServiceInstanceCacheKey() string { return reader.serviceInstanceKey() }

func (reader *Reader) serviceInstancePublishedKey() string {
	return reader.prefix + "." + serviceInstancePublishedField
}

func (reader *Reader) refreshedKey() string {
	return reader.prefix + "." + hostTopoRefreshedField
}

func (reader *Reader) publishedKey() string {
	return reader.prefix + "." + hostTopoPublishedField
}

func (reader *Reader) topoKey() string {
	return reader.prefix + "." + topoCacheSuffix
}

func (reader *Reader) agentKey() string {
	return reader.prefix + "." + agentCacheSuffix
}

func (reader *Reader) clusterBusinessKey() string {
	return reader.prefix + "." + clusterBusinessCacheSuffix
}

func (reader *Reader) namespaceBusinessKey() string {
	return reader.prefix + "." + namespaceBusinessCacheSuffix
}

// Load builds a fresh index. It streams the hash rather than reading it whole:
// the host cache is a single large hash shared with the platform, and a
// blocking full read of it would stall every other reader.
func (reader *Reader) Load(ctx context.Context, now time.Time) (*Index, error) {
	return reader.LoadOver(ctx, now, nil)
}

// LoadOver is Load beside the index held, nil for none. It reads every hash
// whole all the same; a record whose text is the one the held index read
// under the same field is not decoded again, and the facts it had are filed
// as they are. Between two publishes few hosts change, so the new index
// costs its maps and the changed hosts, not every host a second time.
func (reader *Reader) LoadOver(ctx context.Context, now time.Time, held *Index) (*Index, error) {
	builder := newIndexBuilder(now)
	builder.held = held
	if reader.loaded.Load() {
		builder.pace.sleep = reader.sleep
	}
	// The writer's publish time is read before the hashes: a publish between
	// the two reads leaves the hashes newer than the time, so the facts read
	// at most one round older than they are, never younger.
	var published time.Time
	// A key that is not there is a writer that publishes no such time; one
	// that cannot be read fails the load, which keeps the index before it,
	// whose publish time goes on ageing - read as absent, a writer stopped
	// for hours would read as fresh.
	switch value, err := reader.client.Get(ctx, reader.publishedKey()).Result(); {
	case err == nil:
		published = parseEpochSeconds(value)
	case !errors.Is(err, redis.Nil):
		return nil, fmt.Errorf("alarmd cmdbcache: read the publish time: %w", err)
	}
	// The service instance hash's own publish time, read before that hash
	// for the same reason. It decides nothing here; a refresh compares it to
	// know whether the hash has moved, and one that cannot be read is held
	// as none, which only means the next refresh reads in full.
	var serviceInstancePublished time.Time
	if value, err := reader.client.Get(ctx, reader.serviceInstancePublishedKey()).Result(); err == nil {
		serviceInstancePublished = parseEpochSeconds(value)
	}

	if err := reader.scan(ctx, reader.hostKey(), builder.pages(builder.addFields)); err != nil {
		return nil, fmt.Errorf("alarmd cmdbcache: scan host cache: %w", err)
	}
	// The service-instance cache is a second hash the same writer maintains
	// beside the host one, published on its own time. An instance resolved
	// against a host index older than itself would place it under a module the
	// host has since left, so it is read here after the hosts, and read alone
	// (ReadServiceInstances) only beside hosts whose publish time has not
	// moved: the ones held are still the ones the writer publishes.
	if err := reader.scan(ctx, reader.serviceInstanceKey(), builder.pages(builder.addServiceInstanceFields)); err != nil {
		return nil, fmt.Errorf("alarmd cmdbcache: scan service instance cache: %w", err)
	}
	// The topology cache is read for its field names only: the node set a
	// dynamic topology reference is checked against. HKEYS is one round
	// trip over a hash of thousands of nodes, small beside the host scan.
	nodes, err := reader.client.HKeys(ctx, reader.topoKey()).Result()
	if err != nil {
		return nil, fmt.Errorf("alarmd cmdbcache: read topology cache: %w", err)
	}
	builder.addTopologyNodes(nodes)
	// The cluster mapping is a small hash the same writer publishes in the
	// same round as the hosts, read into the same snapshot so a host and a
	// cluster are never attributed from two refreshes. A missing hash maps
	// nothing and one that cannot be read is carried, both named (see
	// businessMapping); neither is a failed load.
	builder.index.clusterBusiness = reader.readMapping(ctx, reader.clusterBusinessKey(), MaxClusterBusinesses)
	builder.index.namespaceBusiness = reader.readMapping(ctx, reader.namespaceBusinessKey(), MaxNamespaceBusinesses)
	// The agent hash places a record that names its host by agent alone, as
	// Python's fuller does. A missing hash maps no agent; one that cannot be
	// read makes agent-named records' facts unavailable, not unknown.
	builder.index.byAgent = make(map[string]string)
	if err := reader.scan(ctx, reader.agentKey(), builder.pages(func(fields []string) {
		for i := 0; i+1 < len(fields); i += 2 {
			builder.pace.step()
			if agent, host := strings.TrimSpace(fields[i]), strings.TrimSpace(fields[i+1]); agent != "" && host != "" {
				if facts := builder.seen[host]; facts != nil && facts.AgentID == agent {
					// The host's own text for both, not a second one.
					agent, host = facts.AgentID, facts.HostID
				}
				builder.index.byAgent[agent] = host
			}
		}
	})); err != nil {
		builder.index.byAgent, builder.index.agentsUnreadable = nil, true
	}
	index := builder.index

	if refreshed, err := reader.client.Get(ctx, reader.refreshedKey()).Result(); err == nil {
		index.sourceRefreshedAt = parseEpochSeconds(refreshed)
	}
	index.publishedAt = published
	index.serviceInstancePublishedAt = serviceInstancePublished
	reader.loaded.Store(true)
	return index, nil
}

// ReadServiceInstances is the held index with the service instance hash read
// again and everything else as it is held: for a refresh that found the host
// group where the held index has it. published is that hash's publish time
// as read before it, zero when the writer says none.
func (reader *Reader) ReadServiceInstances(ctx context.Context, held *Index, published time.Time) (*Index, error) {
	builder := newIndexBuilder(held.builtAt)
	builder.held = held
	builder.pace.sleep = reader.sleep
	if err := reader.scan(ctx, reader.serviceInstanceKey(), builder.pages(builder.addServiceInstanceFields)); err != nil {
		return nil, fmt.Errorf("alarmd cmdbcache: scan service instance cache: %w", err)
	}
	index, read := *held, builder.index
	index.serviceInstances, index.serviceInstancePublishedAt = read.serviceInstances, published
	index.refused.ServiceInstances = read.refused.ServiceInstances
	index.refused.TopoNodes += read.refusedInstanceNodes - held.refusedInstanceNodes
	index.refusedInstanceNodes = read.refusedInstanceNodes
	return &index, nil
}

// ReadUnreadMappings is the held index with the business mappings its load
// could not read read again and everything else as it is held, and whether
// any was read this time: for a refresh that found the host group, which the
// mappings are published with, where the held index has it.
func (reader *Reader) ReadUnreadMappings(ctx context.Context, held *Index) (*Index, bool) {
	index, read := *held, false
	again := func(mapping *businessMapping, key string, bound int) {
		if !mapping.readFailed {
			return
		}
		if now := reader.readMapping(ctx, key, bound); !now.readFailed {
			*mapping, read = now, true
		}
	}
	again(&index.clusterBusiness, reader.clusterBusinessKey(), MaxClusterBusinesses)
	again(&index.namespaceBusiness, reader.namespaceBusinessKey(), MaxNamespaceBusinesses)
	if !read {
		return held, false
	}
	return &index, true
}

// ServiceInstancesPublished is whether the service instance hash is there.
// Redis holds no empty hash: absent is no instance.
func (reader *Reader) ServiceInstancesPublished(ctx context.Context) (bool, error) {
	held, err := reader.client.Exists(ctx, reader.serviceInstanceKey()).Result()
	if err != nil {
		return false, fmt.Errorf("alarmd cmdbcache: look for the service instance cache: %w", err)
	}
	return held > 0, nil
}

// PublishMarks is what says, without reading the hashes, whether the cache
// has moved: the writer's publish times for the host and topology hashes and
// for the service instance hash, and whether another writer's refresh time
// is there.
type PublishMarks struct {
	HostTopo        time.Time
	ServiceInstance time.Time
	OtherWriter     bool
}

// ReadPublishMarks reads the marks in one round trip. A key that is not
// there is a writer that publishes no such time, and its time is zero.
func (reader *Reader) ReadPublishMarks(ctx context.Context) (PublishMarks, error) {
	values, err := reader.client.MGet(ctx, reader.publishedKey(), reader.serviceInstancePublishedKey(), reader.refreshedKey()).Result()
	if err != nil {
		return PublishMarks{}, fmt.Errorf("alarmd cmdbcache: read the publish marks: %w", err)
	}
	var marks PublishMarks
	if value, ok := values[0].(string); ok {
		marks.HostTopo = parseEpochSeconds(value)
	}
	if value, ok := values[1].(string); ok {
		marks.ServiceInstance = parseEpochSeconds(value)
	}
	marks.OtherWriter = values[2] != nil
	return marks, nil
}

// readMapping reads one optional "key -> business" hash. A read that fails
// part way is dropped whole: half a mapping would map some clusters from
// this round and leave the rest unmapped, which reads like a writer that
// left them out.
func (reader *Reader) readMapping(ctx context.Context, key string, bound int) businessMapping {
	var mapping businessMapping
	fields := 0
	if err := reader.scan(ctx, key, func(page []string) { fields += len(page); mapping.add(page, bound) }); err != nil {
		return businessMapping{readFailed: true}
	}
	if fields == 0 {
		// Redis holds no empty hash: no field is no key.
		return businessMapping{missing: true}
	}
	return mapping
}

// scan streams one hash through consume, a page at a time.
func (reader *Reader) scan(ctx context.Context, key string, consume func([]string)) error {
	var cursor uint64
	for {
		fields, next, err := reader.client.HScan(ctx, key, cursor, "", scanBatch).Result()
		if err != nil {
			return err
		}
		consume(fields)
		cursor = next
		if cursor == 0 {
			return nil
		}
	}
}

// indexBuilder accumulates scanned fields. It exists so the host-count and
// de-duplication rules can be exercised without a Redis.
type indexBuilder struct {
	index *Index
	seen  map[string]*HostFacts
	// read is the host of each record filed, by the record's text: the
	// writer publishes one text under both of a host's fields, and the
	// second is filed without being decoded. The text itself is not kept.
	read map[recordText]*HostFacts
	// held is the index the one built replaces, nil for none.
	held   *Index
	shared sharedText
	pace   pacer
}

// sharedText is the text the facts of one build share. The topology nodes a
// host sits on are those of every host in its modules, and its business,
// state, model and cloud area those of most: each is held once.
type sharedText struct {
	names map[string]string
	// nodes is each set of nodes by its text, and known the sets already
	// in it, by their first node's place.
	nodes map[string][]string
	known map[*string]struct{}
	key   []byte
}

func (shared *sharedText) name(text string) string {
	if held, found := shared.names[text]; found {
		return held
	}
	shared.names[text] = text
	return text
}

func (shared *sharedText) nodesKey(nodes []string) []byte {
	shared.key = shared.key[:0]
	for _, node := range nodes {
		shared.key = append(append(shared.key, node...), 0)
	}
	return shared.key
}

// set is nodes, in order, as the one set of them held.
func (shared *sharedText) set(nodes []string) []string {
	if len(nodes) == 0 {
		return nodes
	}
	if held, found := shared.nodes[string(shared.nodesKey(nodes))]; found {
		return held
	}
	for position, node := range nodes {
		nodes[position] = shared.name(node)
	}
	shared.keep(nodes)
	return nodes
}

// keep has the sets and names of facts taken from the held index shared by
// the ones read beside them.
func (shared *sharedText) keep(nodes []string, names ...string) {
	if len(nodes) == 0 {
		return
	}
	if _, found := shared.known[&nodes[0]]; found {
		return
	}
	shared.known[&nodes[0]] = struct{}{}
	if _, found := shared.nodes[string(shared.nodesKey(nodes))]; !found {
		shared.nodes[string(shared.key)] = nodes
	}
	for _, node := range nodes {
		shared.name(node)
	}
	for _, name := range names {
		shared.name(name)
	}
}

// recordText stands for a record's text: two independent 64-bit hashes of
// it. Two of a million different texts share both with a chance of about one
// in 10^27.
type recordText [2]uint64

var recordSeeds = [2]maphash.Seed{maphash.MakeSeed(), maphash.MakeSeed()}

func recordTextOf(payload string) recordText {
	return recordText{maphash.String(recordSeeds[0], payload), maphash.String(recordSeeds[1], payload)}
}

// pages is consume, told to start its slice as each page arrives.
func (builder *indexBuilder) pages(consume func([]string)) func([]string) {
	return func(fields []string) {
		builder.pace.arrive()
		consume(fields)
	}
}

func newIndexBuilder(now time.Time) *indexBuilder {
	seen := make(map[string]*HostFacts)
	return &indexBuilder{
		index: &Index{
			byIdentity: make(map[string]*HostFacts), byHostID: seen, serviceInstances: make(map[string]*ServiceInstanceFacts),
			byNode: make(map[string][]*HostFacts), hostedNodes: make(map[string]struct{}), builtAt: now,
			byModelInstance: make(map[string]*HostFacts), models: make(map[string]struct{}),
			hostsAt: make(map[hostAddress]addressHosts),
		},
		seen: seen, read: make(map[recordText]*HostFacts),
		shared: sharedText{names: make(map[string]string), nodes: make(map[string][]string), known: make(map[*string]struct{})},
	}
}

// addTopologyNodes records the node set the topology cache lists.
func (builder *indexBuilder) addTopologyNodes(fields []string) {
	builder.index.topoNodes = make(map[string]struct{}, len(fields))
	for _, field := range fields {
		if field == "" {
			continue
		}
		builder.index.topoNodes[field] = struct{}{}
	}
}

// addToNodes files a host under every node it sits on, under its business.
func (builder *indexBuilder) addToNodes(facts *HostFacts) {
	if facts.BusinessID == "" {
		return
	}
	for _, node := range facts.TopoNodes {
		key := facts.BusinessID + "|" + node
		builder.index.byNode[key] = append(builder.index.byNode[key], facts)
		builder.index.hostedNodes[node] = struct{}{}
	}
}

// addServiceInstanceFields consumes an HSCAN page of the service-instance
// hash: alternating instance id and record. The record carries its own id;
// the field is what the writer keyed it by, and a disagreement between the
// two is the writer's defect, so the field wins as the lookup key.
func (builder *indexBuilder) addServiceInstanceFields(fields []string) {
	for position := 0; position+1 < len(fields); position += 2 {
		builder.pace.step()
		identity, payload := fields[position], fields[position+1]
		text := recordTextOf(payload)
		facts := builder.held.serviceInstanceRead(identity, text)
		if facts != nil {
			builder.shared.keep(facts.TopoNodes, facts.CloudID)
		} else {
			read, refusedNodes, err := DecodeServiceInstanceRecord(identity, payload)
			if err != nil {
				builder.index.refused.serviceInstance()
				continue
			}
			facts = read
			facts.read = recordRead{text: text, refusedNodes: int32(refusedNodes)}
			facts.CloudID, facts.TopoNodes = builder.shared.name(facts.CloudID), builder.shared.set(facts.TopoNodes)
		}
		builder.index.refused.topoNodes(int(facts.read.refusedNodes))
		builder.index.refusedInstanceNodes += int(facts.read.refusedNodes)
		if identity == facts.ID {
			identity = facts.ID
		}
		builder.index.serviceInstances[identity] = facts
	}
}

// hostRead and serviceInstanceRead are the facts this index read under a
// field from a record of that text, nil when it read another there, or none.
func (index *Index) hostRead(field string, text recordText) *HostFacts {
	if index == nil {
		return nil
	}
	if facts := index.byIdentity[field]; facts != nil && facts.read.text == text {
		return facts
	}
	return nil
}

func (index *Index) serviceInstanceRead(field string, text recordText) *ServiceInstanceFacts {
	if index == nil {
		return nil
	}
	if facts := index.serviceInstances[field]; facts != nil && facts.read.text == text {
		return facts
	}
	return nil
}

// addFields consumes an HSCAN page: alternating field and value.
func (builder *indexBuilder) addFields(fields []string) {
	for position := 0; position+1 < len(fields); position += 2 {
		builder.pace.step()
		identity, payload := fields[position], fields[position+1]
		text := recordTextOf(payload)
		if existing, read := builder.read[text]; read {
			builder.identify(identity, existing)
			continue
		}
		if facts := builder.held.hostRead(identity, text); facts != nil {
			if existing := builder.seen[facts.HostID]; existing != nil {
				builder.identify(identity, existing)
				continue
			}
			builder.shared.keep(facts.TopoNodes, facts.BusinessID, facts.CloudID, facts.State, facts.ModelID, facts.address.tenant)
			builder.file(identity, facts)
			continue
		}
		wire, err := decodeWireHost(payload)
		if err != nil {
			// One malformed record must not blind the whole filter.
			builder.index.refused.host()
			continue
		}
		// bmw writes every host twice, under its "ip|cloud" key and under its
		// host id. Both identities must resolve, but the host counts once and
		// shares one record - counting fields instead of hosts reports twice
		// the fleet. The second is known by its host id before the rest of it
		// is read, so its topology is not built only to be dropped.
		if hostID := numberText(wire.HostID); hostID != "" {
			if existing, found := builder.seen[hostID]; found {
				builder.identify(identity, existing)
				builder.read[text] = existing
				continue
			}
		}
		facts, refusedNodes := hostFactsOf(wire)
		facts.read = recordRead{text: text, refusedNodes: int32(refusedNodes)}
		shared := &builder.shared
		facts.TopoNodes = shared.set(facts.TopoNodes)
		facts.BusinessID, facts.CloudID, facts.State = shared.name(facts.BusinessID), shared.name(facts.CloudID), shared.name(facts.State)
		facts.ModelID, facts.address.tenant = shared.name(facts.ModelID), shared.name(facts.address.tenant)
		if facts.ModelInstID == facts.HostID {
			facts.ModelInstID = facts.HostID
		}
		if facts.HostID != "" {
			builder.read[text] = facts
		}
		builder.file(identity, facts)
	}
}

// identify has a field name a host already filed, by the host's own text
// where the field is one of its keys.
func (builder *indexBuilder) identify(identity string, facts *HostFacts) {
	switch identity {
	case facts.HostID:
		identity = facts.HostID
	case facts.address.key:
		identity = facts.address.key
	}
	builder.index.byIdentity[identity] = facts
}

// file puts a host not filed yet everywhere the index finds it by.
func (builder *indexBuilder) file(identity string, facts *HostFacts) {
	index := builder.index
	index.hosts++
	index.refused.topoNodes(int(facts.read.refusedNodes))
	builder.identify(identity, facts)
	builder.addToNodes(facts)
	if facts.HostID == "" {
		return
	}
	builder.seen[facts.HostID] = facts
	if facts.ModelID != "" && facts.ModelInstID != "" {
		index.byModelInstance[facts.ModelID+"|"+facts.ModelInstID] = facts
		index.models[facts.ModelID] = struct{}{}
	}
	if facts.address != (hostAddress{}) {
		at := index.hostsAt[facts.address]
		at.count++
		at.host = facts
		if at.count > 1 {
			at.host = nil
		}
		index.hostsAt[facts.address] = at
	}
}

// addressOf is the tenant and ip_cloud key of a record's target address,
// empty when the record has no whole one or names no host.
func addressOf(wire wireHost, hostID string) hostAddress {
	tenant := strings.TrimSpace(wire.TenantID)
	if wire.TargetAddress == nil || hostID == "" || tenant == "" {
		return hostAddress{}
	}
	ip, ipRead := contract.CanonicalIPv4(wire.TargetAddress.IP)
	cloud, cloudRead := contract.CanonicalCloudArea(wire.TargetAddress.CloudID)
	if !ipRead || !cloudRead {
		return hostAddress{}
	}
	return hostAddress{tenant: tenant, key: contract.IPCloudKey(ip, cloud)}
}

// HostAddress is the tenant and ip_cloud key of the host the id names, and
// false when the writer put no whole target address on it.
func (index *Index) HostAddress(hostID string) (tenant, key string, found bool) {
	if index == nil {
		return "", "", false
	}
	host := index.byHostID[hostID]
	if host == nil || host.address == (hostAddress{}) {
		return "", "", false
	}
	return host.address.tenant, host.address.key, true
}

// AddressHost is the host at an address of a tenant, and how many hosts of
// the tenant are at it: nil beside a count above one, which is an address
// that names no one host.
func (index *Index) AddressHost(tenant, key string) (*HostFacts, int) {
	if index == nil {
		return nil, 0
	}
	at := index.hostsAt[hostAddress{tenant: tenant, key: key}]
	return at.host, at.count
}

// hostAddress is one host's tenant and the ip_cloud key of its target
// address.
type hostAddress struct {
	tenant, key string
}

// addressHosts is the host at one tenant's address, when there is exactly
// one, and how many there are.
type addressHosts struct {
	host  *HostFacts
	count int
}

type wireHost struct {
	HostID     json.Number                  `json:"bk_host_id"`
	InnerIP    string                       `json:"bk_host_innerip"`
	CloudID    json.Number                  `json:"bk_cloud_id"`
	BusinessID json.Number                  `json:"bk_biz_id"`
	State      string                       `json:"bk_state"`
	TopoLinks  map[string][]json.RawMessage `json:"topo_link"`
	// AgentID is read as any scalar: a record whose agent is written as a
	// number is not refused for it.
	AgentID json.RawMessage `json:"bk_agent_id"`
	// ModelID and ModelInstID are the canonical instance identity the
	// writer adds beside the host id, for a target plan whose rule reads
	// records by model and instance.
	ModelID     string          `json:"model_id"`
	ModelInstID json.RawMessage `json:"model_inst_id"`
	// TenantID and TargetAddress are the host's tenant and its trusted IPv4
	// address and cloud area, which the writer puts on a host only when its
	// source carries both whole. An ip_cloud target reads hosts by them.
	TenantID      string             `json:"bk_tenant_id"`
	TargetAddress *wireTargetAddress `json:"target_address"`
}

type wireTargetAddress struct {
	IP      json.RawMessage `json:"bk_target_ip"`
	CloudID json.RawMessage `json:"bk_target_cloud_id"`
}

type wireServiceInstance struct {
	ID        json.Number                  `json:"service_instance_id"`
	HostID    json.Number                  `json:"bk_host_id"`
	IP        string                       `json:"ip"`
	CloudID   json.Number                  `json:"bk_cloud_id"`
	TopoLinks map[string][]json.RawMessage `json:"topo_link"`
}

type wireTopoNode struct {
	ObjectID   string      `json:"bk_obj_id"`
	InstanceID json.Number `json:"bk_inst_id"`
}

func decodeHost(payload string) (*HostFacts, error) {
	wire, err := decodeWireHost(payload)
	if err != nil {
		return nil, err
	}
	facts, _ := hostFactsOf(wire)
	return facts, nil
}

// decodeWireHost is the one step of reading a host record that can refuse
// it. What follows it - the topology nodes - cannot fail.
func decodeWireHost(payload string) (wireHost, error) {
	var wire wireHost
	// Unmarshal reads the text where it is; a Decoder first copies it into
	// a buffer it grows to the record's size. They differ on text after the
	// record, which only Unmarshal refuses: what it refuses, the Decoder
	// reads again and decides.
	if err := json.Unmarshal([]byte(payload), &wire); err == nil {
		return wire, nil
	}
	wire = wireHost{}
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&wire); err != nil {
		return wireHost{}, err
	}
	return wire, nil
}

// DecodeHostRecord reads one host record as a load reads it: the facts the
// index would hold for it, or the error that has a load skip it. A load
// takes a record it cannot decode as absent and only counts it, naming the
// first by its field (Index.Refused), so this is how one such record is read
// back and told apart from a host the cache does not have.
func DecodeHostRecord(payload string) (*HostFacts, error) {
	return decodeHost(payload)
}

// DecodeServiceInstanceRecord is DecodeHostRecord for the service-instance
// hash, whose load it is: the record under field, its id the field's when
// the record names none, and how many of its topology nodes were refused.
func DecodeServiceInstanceRecord(field, payload string) (*ServiceInstanceFacts, int, error) {
	facts, refusedNodes, err := decodeServiceInstance(payload)
	if err != nil {
		return nil, 0, err
	}
	if facts.ID == "" {
		facts.ID = field
	}
	return facts, refusedNodes, nil
}

// hostFactsOf is a host record's facts from its decoded fields, and how many
// of its topology nodes were refused.
func hostFactsOf(wire wireHost) (*HostFacts, int) {
	nodes, refusedNodes := topoNodes(wire.TopoLinks)
	facts := &HostFacts{
		HostID:      numberText(wire.HostID),
		IP:          wire.InnerIP,
		CloudID:     numberText(wire.CloudID),
		BusinessID:  numberText(wire.BusinessID),
		State:       wire.State,
		TopoNodes:   nodes,
		AgentID:     rawScalarText(wire.AgentID),
		ModelID:     strings.TrimSpace(wire.ModelID),
		ModelInstID: rawScalarText(wire.ModelInstID),
	}
	if facts.CloudID == "" {
		facts.CloudID = "0"
	}
	facts.address = addressOf(wire, facts.HostID)
	return facts, refusedNodes
}

// decodeServiceInstance reads one service instance record, and how many of
// its topology nodes were refused.
func decodeServiceInstance(payload string) (*ServiceInstanceFacts, int, error) {
	decoder := json.NewDecoder(strings.NewReader(payload))
	decoder.UseNumber()
	var wire wireServiceInstance
	if err := decoder.Decode(&wire); err != nil {
		return nil, 0, err
	}
	nodes, refusedNodes := topoNodes(wire.TopoLinks)
	facts := &ServiceInstanceFacts{
		ID:        numberText(wire.ID),
		HostID:    numberText(wire.HostID),
		IP:        wire.IP,
		CloudID:   numberText(wire.CloudID),
		TopoNodes: nodes,
	}
	if facts.CloudID == "" {
		// Python's fuller writes the instance's cloud as it is; the cache
		// writer takes it from the host, where an absent cloud is the direct
		// area, the same default the host decoder applies.
		facts.CloudID = "0"
	}
	return facts, refusedNodes, nil
}

// topoNodes flattens the links of a record into its node set. Every link
// contributes its whole chain: a host in several modules sits under several
// sets, and a target naming any of those nodes includes it. A node that
// does not decode to an object and a numeric instance is left out and
// counted as refused; the chains of one record share their upper nodes, so
// a refused node is counted once per record by its text, as the nodes kept
// are by their key.
func topoNodes(links map[string][]json.RawMessage) ([]string, int) {
	nodes := make(map[string]struct{})
	var refused map[string]struct{}
	refuse := func(raw json.RawMessage) {
		if refused == nil {
			refused = make(map[string]struct{})
		}
		refused[string(raw)] = struct{}{}
	}
	for _, link := range links {
		for _, raw := range link {
			var node wireTopoNode
			if err := json.Unmarshal(raw, &node); err != nil {
				refuse(raw)
				continue
			}
			instance := numberText(node.InstanceID)
			if node.ObjectID == "" || instance == "" {
				refuse(raw)
				continue
			}
			nodes[node.ObjectID+"|"+instance] = struct{}{}
		}
	}
	flat := make([]string, 0, len(nodes))
	for node := range nodes {
		flat = append(flat, node)
	}
	sort.Strings(flat)
	return flat, len(refused)
}

func numberText(value json.Number) string {
	text := strings.TrimSpace(value.String())
	if text == "" {
		return ""
	}
	if parsed, err := strconv.ParseFloat(text, 64); err == nil && parsed == float64(int64(parsed)) {
		return strconv.FormatInt(int64(parsed), 10)
	}
	return text
}

// parseEpochSeconds reads a writer's time marker: epoch seconds, the one
// shape either writer writes. Anything else reads as no time - for the
// publish time, the index is then aged by alarmd's own read instead.
func parseEpochSeconds(value string) time.Time {
	seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

// rawScalarText reads a JSON string or number as text, without the "zero is
// absent" rule numberText applies and without failing the record: a model
// instance id may be any text, the platform emits it as a string, and a
// shape this reader does not expect is an empty identity, not a lost host.
func rawScalarText(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	if err := decoder.Decode(&number); err != nil {
		return ""
	}
	return numberText(number)
}
