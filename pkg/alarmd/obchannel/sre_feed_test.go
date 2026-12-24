// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License.

package obchannel

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/internal/redistest"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/realtimeinput"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/sre/feed"
)

// A deployment stating no feed cluster has the feed operations listed and unavailable, saying feed_unconfigured;
// invoking one is refused before anything runs.
func TestTheFeedOperationsAreUnavailableWhereNoFeedClusterIsStated(t *testing.T) {
	ops := SREOperations(SREOptions{})
	c := testChannel(t, &testAuth{}, ops...)
	for _, id := range []string{OpFeedTopicCreate, OpFeedSend, OpFeedGet, OpFeedEvents} {
		_, out := call(t, c, envelope(c, "describe", id, nil))
		if out.Error != nil {
			t.Fatalf("%s is not listed: %+v", id, out.Error)
		}
		availability := out.Result.(map[string]any)["availability"].(map[string]any)
		if availability["available"] != false || !strings.HasPrefix(availability["reason"].(string), feed.CodeUnconfigured) {
			t.Fatalf("%s availability %v, want unavailable as %s", id, availability, feed.CodeUnconfigured)
		}
	}
	_, out := call(t, c, envelope(c, "invoke", OpFeedTopicCreate, Params{"topic": feed.TopicPrefix + "e2e"}))
	if out.Error == nil || out.Error.Code != "operation_unavailable" || !strings.Contains(out.Error.Message, feed.CodeUnconfigured) {
		t.Fatalf("creating a topic with no feed cluster: %+v", out.Error)
	}
}

// feedBroker is a one-broker cluster that creates any topic and reads the configuration of created back as asked.
func feedBroker(t *testing.T, created string) *sarama.MockBroker {
	t.Helper()
	broker := sarama.NewMockBroker(t, 1)
	t.Cleanup(broker.Close)
	var entries []*sarama.ConfigEntry
	for key, value := range feed.TopicConfig() {
		entries = append(entries, &sarama.ConfigEntry{Name: key, Value: value})
	}
	broker.SetHandlerByMap(map[string]sarama.MockResponse{
		"MetadataRequest": sarama.NewMockMetadataResponse(t).SetBroker(broker.Addr(), broker.BrokerID()).SetController(broker.BrokerID()),
		"ApiVersionsRequest": sarama.NewMockWrapper(&sarama.ApiVersionsResponse{ApiVersions: []*sarama.ApiVersionsResponseBlock{
			{ApiKey: 0, MinVersion: 0, MaxVersion: 7}}}),
		"CreateTopicsRequest": sarama.NewMockCreateTopicsResponse(t),
		"DescribeConfigsRequest": sarama.NewMockWrapper(&sarama.DescribeConfigsResponse{Resources: []*sarama.ResourceResponse{
			{Type: sarama.TopicResource, Name: created, Configs: entries}}}),
	})
	return broker
}

// Every topic creation is heard once, after it ends, refused or done, with the topic it named; reading the
// registry is not an action.
func TestEveryFeedTopicCreationIsAuditedAndAReadIsNot(t *testing.T) {
	name := feed.TopicPrefix + "e2e"
	broker := feedBroker(t, name)
	provider, err := feed.New(feed.Options{Cluster: realtimeinput.Cluster{Name: "feed", Brokers: []string{broker.Addr()}},
		Store: redistest.Start(t).Client(), KeyPrefix: "alarmd:test.sre:{test}:"})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	actions := []SREAction{}
	channel, err := New(Options{Auth: postObservationAuth{}, EnvironmentID: "test", Replica: "replica-1", Operations: SREOperations(SREOptions{Feed: provider, Audit: func(action SREAction) {
		mu.Lock()
		defer mu.Unlock()
		actions = append(actions, action)
	}})})
	if err != nil {
		t.Fatal(err)
	}
	if _, out := call(t, channel, envelope(channel, "invoke", OpFeedTopicCreate, Params{"topic": "orders"})); out.Error == nil || out.Error.Code != feed.CodeTopicNameRefused {
		t.Fatalf("a name without the prefix: %+v", out.Error)
	}
	if _, out := call(t, channel, envelope(channel, "invoke", OpFeedTopicCreate, Params{"topic": name})); out.Error != nil {
		t.Fatalf("create: %+v", out.Error)
	}
	if _, out := call(t, channel, envelope(channel, "invoke", OpFeedGet, Params{})); out.Error != nil {
		t.Fatalf("get: %+v", out.Error)
	}
	// The broker's metadata does not list the topic just created: the send is refused as topic_absent.
	send := Params{"topic": name, "data_id": 9000001, "format": feed.FormatCustomReport, "interval_ms": 1000, "ticks": 1,
		"series": []any{map[string]any{"dimensions": map[string]any{"service": "checkout"}}}, "metrics": map[string]any{"rt_req": map[string]any{"constant": 1}}}
	if _, out := call(t, channel, envelope(channel, "invoke", OpFeedSend, send)); out.Error == nil || out.Error.Code != feed.CodeTopicAbsent {
		t.Fatalf("send: %+v", out.Error)
	}
	if len(actions) != 3 {
		t.Fatalf("heard %d actions after two creations, a read and a send, want 3: %+v", len(actions), actions)
	}
	if sent := actions[2]; sent.Op != OpFeedSend || sent.Name != name || sent.Result != SREResultRefused || sent.Code != feed.CodeTopicAbsent {
		t.Fatalf("send record %+v", sent)
	}
	refused, done := actions[0], actions[1]
	if refused.Op != OpFeedTopicCreate || refused.Name != "orders" || refused.Result != SREResultRefused || refused.Code != feed.CodeTopicNameRefused ||
		refused.SessionID != "post-observation-session" || refused.RequestID == "" {
		t.Fatalf("refused record %+v", refused)
	}
	if done.Op != OpFeedTopicCreate || done.Name != name || done.Kind != "KafkaTopic" || done.Result != SREResultDone || done.Code != "" {
		t.Fatalf("done record %+v", done)
	}
	if receiptEffect(refused) != SREEffectAccess || receiptEffect(done) != SREEffectChange {
		t.Fatalf("filed as %s and %s, want a refusal as an access and a creation as a change", receiptEffect(refused), receiptEffect(done))
	}
}

// A feed refusal before anything was created ends refused; a creation the cluster or the store failed, or whose
// configuration read back otherwise (the topic exists then), ends failed: it may have taken effect.
func TestAFeedCallEndsRefusedOnlyWhenNothingWasCreated(t *testing.T) {
	for code, want := range map[string]string{
		feed.CodeTopicNameRefused: SREResultRefused, feed.CodeTopicExists: SREResultRefused, feed.CodeRegistryFull: SREResultRefused,
		feed.CodeBrokerTooOld: SREResultRefused, feed.CodeInvalidEntry: SREResultRefused, feed.CodeTopicNotOurs: SREResultRefused,
		feed.CodeTopicAbsent: SREResultRefused, feed.CodeLimitExceeded + ":series": SREResultRefused, feed.CodeBusy: SREResultRefused,
		feed.CodeRunUnknown: SREResultRefused, feed.CodeRunMismatch: SREResultRefused, feed.CodeInvalidRequest: SREResultRefused,
		feed.CodeTopicConfigMismatch: SREResultFailed, feed.CodeKafkaFailed: SREResultFailed, feed.CodeStoreFailed: SREResultFailed,
		feed.CodeCallDeadline: SREResultFailed,
	} {
		if got, named := sreResult(&feed.Error{Code: code, Message: "m"}); got != want || named != code {
			t.Errorf("%s ends %s (%s), want %s", code, got, named, want)
		}
	}
}

// A series or a metric rule in a shape the feed does not read is refused by name, before anything is asked.
func TestASendInAShapeTheFeedDoesNotReadIsRefused(t *testing.T) {
	for name, params := range map[string]Params{
		"a rule key it does not read":   {"series": []any{map[string]any{"dimensions": map[string]any{}}}, "metrics": map[string]any{"m": map[string]any{"const": 1}}},
		"a series key it does not read": {"series": []any{map[string]any{"dimensions": map[string]any{}, "labels": map[string]any{}}}, "metrics": map[string]any{"m": map[string]any{"constant": 1}}},
	} {
		if _, err := sendRequest(params); err == nil {
			t.Fatalf("%s: read", name)
		} else if named, ok := err.(*feed.Error); !ok || named.Code != feed.CodeInvalidRequest {
			t.Fatalf("%s: %v, want %s", name, err, feed.CodeInvalidRequest)
		}
	}
	request, err := sendRequest(Params{"topic": "t", "data_id": json.Number("7"), "ticks": json.Number("3"), "interval_ms": json.Number("1000"),
		"series":  []any{map[string]any{"dimensions": map[string]any{"a": "b"}, "target": "192.0.2.9"}},
		"metrics": map[string]any{"m": map[string]any{"cross": map[string]any{"base": json.Number("1"), "over": json.Number("9"), "every": json.Number("3")}}}})
	if err != nil || request.DataID != 7 || request.Ticks != 3 || request.Series[0].Target != "192.0.2.9" || request.Metrics["m"].Cross == nil || request.Metrics["m"].Cross.Every != 3 {
		t.Fatalf("request %+v (%v)", request, err)
	}
}

// feed.events is offered where the feed is and the process states its event cluster; with a feed and no event
// cluster it says so.
func TestTheEventsReadNeedsTheEventCluster(t *testing.T) {
	provider, err := feed.New(feed.Options{Cluster: realtimeinput.Cluster{Name: "feed", Brokers: []string{"192.0.2.20:9092"}},
		Store: redistest.Start(t).Client(), KeyPrefix: "alarmd:test.sre:{test}:"})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		source    *feed.EventSource
		available bool
		reason    string
	}{
		{nil, false, "feed_events_unavailable"},
		{&feed.EventSource{Brokers: []string{"192.0.2.21:9092"}, Topic: "alarmd_event"}, true, ""},
	} {
		found := false
		for _, op := range SREOperations(SREOptions{Feed: provider, FeedEvents: test.source}) {
			if op.ID != OpFeedEvents {
				continue
			}
			found = true
			availability := op.Availability()
			if availability.Available != test.available || !strings.HasPrefix(availability.Reason, test.reason) {
				t.Fatalf("source %+v: availability %+v", test.source, availability)
			}
		}
		if !found {
			t.Fatalf("%s is not among the SRE operations", OpFeedEvents)
		}
	}
}
