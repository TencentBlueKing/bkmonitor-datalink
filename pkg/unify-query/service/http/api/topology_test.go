package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/cmdb"
	uqjson "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/log"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

func TestTruncateTopologyErrorMessagePreservesValidJSON(t *testing.T) {
	message := strings.Repeat("界", 1364) + string([]byte{0xff}) + strings.Repeat("错误", 1000)
	truncated := truncateTopologyErrorMessage(message, topologyErrorMessageMaxBytes)
	require.LessOrEqual(t, len(truncated), topologyErrorMessageMaxBytes)
	require.True(t, utf8.ValidString(truncated))

	item, err := uqjson.Marshal(struct {
		Message string `json:"message"`
	}{Message: truncated})
	require.NoError(t, err)
	outer, err := uqjson.Marshal(struct {
		Data []json.RawMessage `json:"data"`
	}{Data: []json.RawMessage{item}})
	require.NoError(t, err)
	require.True(t, json.Valid(outer))

	var decoded struct {
		Data []struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(outer, &decoded))
	require.Len(t, decoded.Data, 1)
	require.Equal(t, truncated, decoded.Data[0].Message)
}

func TestSharedTopologyHandlerValidationCases(t *testing.T) {
	log.InitTestLogger()
	metadata.InitMetadata()
	tests := []struct {
		name          string
		rangeQuery    bool
		body          string
		status        int
		dataCodes     []int
		requestResult string
		space         string // 非空时带上空间，使请求越过空间校验，走到后面的参数校验
		message       string // 非空时断言第一项的拒绝原因
	}{
		{name: "instant 空批次", body: `{"query_list":[]}`, status: http.StatusOK, dataCodes: []int{}, requestResult: "empty"},
		{name: "range 空批次", rangeQuery: true, body: `{"query_list":[]}`, status: http.StatusOK, dataCodes: []int{}, requestResult: "empty"},
		{name: "instant 缺少时间点", body: `{"query_list":[{"sources":[{"source_type":"node"}]}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed"},
		{name: "range 缺少时间范围", rangeQuery: true, body: `{"query_list":[{"sources":[{"source_type":"node"}],"step":"1m"}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed"},
		{name: "instant 错用时间范围", body: `{"query_list":[{"timestamp":1700000000,"start_time":1700000000,"end_time":1700000060}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed"},
		{name: "range 错用时间点", rangeQuery: true, body: `{"query_list":[{"timestamp":1700000000}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed"},
		{name: "HTTP 和模型拒绝不重复计数", body: `{"query_list":[{}, {"timestamp":1700000000,"sources":[{"source_type":"node"}]}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest, http.StatusBadRequest}, requestResult: "failed"},
		{name: "非法 JSON", body: `{`, status: http.StatusBadRequest, requestResult: "rejected"},
		{name: "已替换的单根字段", body: `{"query_list":[{"timestamp":1700000000,"source_type":"node"}]}`, status: http.StatusBadRequest, requestResult: "rejected"},
		{name: "已替换的方向字段", body: `{"query_list":[{"timestamp":1700000000,"sources":[{"source_type":"node"}],"dynamic_relation_direction":"outbound"}]}`, status: http.StatusBadRequest, requestResult: "rejected"},
		{name: "旧的方向取值", body: `{"query_list":[{"timestamp":1700000000,"sources":[{"source_type":"node"}],"direction":"outbound"}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed", space: "space", message: `unsupported topology direction "outbound"`},
		{name: "未知的关系组", body: `{"query_list":[{"timestamp":1700000000,"sources":[{"source_type":"node"}],"relation_groups":["BELONGS_TO"]}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed", space: "space", message: `unsupported relation group "BELONGS_TO"`},
		{name: "未知的节点属性类型", body: `{"query_list":[{"timestamp":1700000000,"sources":[{"source_type":"node"}],"node_info_types":["host","rack"]}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed", space: "space", message: `unknown node_info_types resource type "rack"`},
		{name: "超过选择器上限", body: `{"query_list":[{"timestamp":1700000000,"sources":[{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"},{"source_type":"node"}]}]}`, status: http.StatusOK, dataCodes: []int{http.StatusBadRequest}, requestResult: "failed", space: "space", message: "topology has 21 sources"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mode := "instant"
			if tt.rangeQuery {
				mode = "range"
			}
			requestBefore := topologyOperationCounter(t, "request", mode, tt.requestResult)
			queriesBefore := topologyOperationCounter(t, "query", mode, "rejected")
			response := httptest.NewRecorder()
			ginContext, _ := gin.CreateTestContext(response)
			ginContext.Request = httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(tt.body))
			if tt.space != "" {
				ctx := metadata.InitHashID(context.Background())
				metadata.SetUser(ctx, &metadata.User{SpaceUID: tt.space})
				ginContext.Request = ginContext.Request.WithContext(ctx)
			}
			if tt.rangeQuery {
				HandlerAPIRelationV1Beta3TopologyRange(ginContext)
			} else {
				HandlerAPIRelationV1Beta3Topology(ginContext)
			}
			require.Equal(t, tt.status, response.Code)
			require.Equal(t, requestBefore+1, topologyOperationCounter(t, "request", mode, tt.requestResult))
			require.Equal(t, queriesBefore+float64(len(tt.dataCodes)), topologyOperationCounter(t, "query", mode, "rejected"))
			if tt.status != http.StatusOK {
				return
			}

			var result cmdb.SharedTopologyResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			require.Len(t, result.Data, len(tt.dataCodes))
			for index, code := range tt.dataCodes {
				require.Equal(t, code, result.Data[index].Code)
				require.NotNil(t, result.Data[index].Snapshots)
			}
			if tt.message != "" {
				require.Contains(t, result.Data[0].Message, tt.message)
			}
		})
	}
}

func TestCompactTopologyHTTPValidationContract(t *testing.T) {
	log.InitTestLogger()
	w := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(w)
	ctx.Request = httptest.NewRequest(http.MethodPost, "/test", strings.NewReader(`{"query_list":[{"response_format":"compact-v1"}]}`))
	HandlerAPIRelationV1Beta3Topology(ctx)
	require.Equal(t, http.StatusOK, w.Code)
	var response struct {
		Data []map[string]json.RawMessage `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.Len(t, response.Data, 1)
	require.Equal(t, `"compact-v1"`, string(response.Data[0]["response_format"]))
	require.Equal(t, "400", string(response.Data[0]["code"]))
	require.Equal(t, "null", string(response.Data[0]["compact"]))
	require.NotContains(t, response.Data[0], "snapshots")
}

func topologyOperationCounter(t *testing.T, scope, mode, result string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() != "unify_query_cmdb_topology_operations_total" {
			continue
		}
		for _, sample := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range sample.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["scope"] == scope && labels["query_mode"] == mode && labels["result"] == result {
				return sample.GetCounter().GetValue()
			}
		}
	}
	return 0
}
