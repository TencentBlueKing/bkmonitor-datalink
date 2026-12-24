package uq

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/alarmd/execution"
)

// A Query Group's dimension values are asked of the provider's tag_values as
// its query asks for its series: the first clause's table, metric and
// conditions as the query sends them, under the query's tenant and space,
// the dimensions asked as keys, the limit asked, over the day before the
// query's end - a shorter window the store answers by counting its data
// (015 C2 section 4.9, (d)). The listing is bounded by its budget on the
// client's clock, the one its queries are timed on (WithNow). The answer is
// read by dimension; a dimension the provider did not answer is left out,
// not listed empty.
func TestDimensionValuesAreAskedOfTagValuesAsTheQueryAsksForItsSeries(t *testing.T) {
	attempt := validAttempt(t)
	query, err := buildRequestCarrying(attempt.Spec, carriesAPMApp(attempt.Spec))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]json.RawMessage
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/query/ts/info/tag_values" {
			t.Errorf("%s %s, want POST /query/ts/info/tag_values", request.Method, request.URL.Path)
		}
		if request.Header.Get(headerQuerySource) != "alarmd-shadow" || request.Header.Get(headerTenant) != "tenant" ||
			request.Header.Get(headerSpace) != "bkcc__2" || request.Header.Get("Content-Type") != "application/json" {
			t.Errorf("headers=%v", request.Header)
		}
		if err := json.NewDecoder(request.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		_, _ = writer.Write([]byte(`{"trace_id":"t","values":{"cloud":["0"],"host":["198.51.100.1","198.51.100.2"]}}`))
	}))
	defer server.Close()
	var deadline time.Time
	transport := server.Client().Transport
	client, err := NewClient(server.URL, "alarmd-shadow", &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		deadline, _ = request.Context().Deadline()
		return transport.RoundTrip(request)
	})})
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Unix(1_800_000_000, 0)
	client.WithNow(func() time.Time { return clock })
	values, err := client.DimensionValues(context.Background(), attempt.Spec, []string{"cloud", "host", "pod"}, 10000, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if want := clock.Add(2 * time.Second); !deadline.Equal(want) {
		t.Fatalf("the listing ran until %v, want its budget on the client's clock, %v", deadline, want)
	}
	if want := map[string][]string{"cloud": {"0"}, "host": {"198.51.100.1", "198.51.100.2"}}; !reflect.DeepEqual(values, want) {
		t.Fatalf("values=%v, want %v", values, want)
	}
	clause := query.QueryList[0]
	conditions, _ := json.Marshal(clause.Conditions)
	end := requestEndOf(attempt.Spec)
	for field, want := range map[string]string{
		"table_id": strconv.Quote(clause.TableID), "metric_name": strconv.Quote(clause.FieldName),
		"conditions": string(conditions), "keys": `["cloud","host","pod"]`, "limit": "10000",
		"start_time": strconv.Quote(strconv.FormatInt(end-24*60*60, 10)), "end_time": strconv.Quote(strconv.FormatInt(end, 10)),
	} {
		if string(got[field]) != want {
			t.Fatalf("%s=%s, want %s (body %v)", field, got[field], want, got)
		}
	}
}

// A listing the provider fails, or that cannot be asked - a PromQL query
// carries no conditions to ask by - is an error, never an empty list: the
// caller cuts by the fixed alphabet for it as for no answer.
func TestDimensionValuesTheProviderCannotListAreAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusBadGateway)
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "alarmd-shadow", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	attempt := validAttempt(t)
	if values, err := client.DimensionValues(context.Background(), attempt.Spec, []string{"host"}, 10000, time.Second); err == nil {
		t.Fatalf("an HTTP 502 listed %v, want an error", values)
	}
	promQL := attempt.Spec
	promQL.PlanFacts.PromQL = &execution.PromQLQuery{Expression: "up"}
	if values, err := client.DimensionValues(context.Background(), promQL, []string{"host"}, 10000, time.Second); err == nil {
		t.Fatalf("a PromQL query listed %v, want an error", values)
	}
}

// roundTripFunc is an http.RoundTripper of a function.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return fn(request) }
