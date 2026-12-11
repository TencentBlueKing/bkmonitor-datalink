package cmdb

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	internaljson "github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/internal/json"
)

// 用 HTTP 入口的解码器检查每个子查询能独立保留业务 Trace 选项。
func TestSharedTopologyQueryPreservesDynamicTrace(t *testing.T) {
	const input = `{"query_list":[
		{"timestamp":1700000000,"sources":[{"source_type":"apm_service"}],"dynamic":["trace"]},
		{"timestamp":1700000000,"sources":[{"source_type":"apm_service"}]}
	]}`
	var request SharedTopologyRequest
	require.NoError(t, internaljson.Unmarshal([]byte(input), &request))
	require.Len(t, request.QueryList, 2)

	for i, tc := range []struct {
		name string
		want []string
	}{
		{name: "requested", want: []string{"trace"}},
		{name: "omitted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(request.QueryList[i])
			require.NoError(t, err)
			var query map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(encoded, &query))
			if tc.want == nil {
				require.NotContains(t, query, "dynamic")
				return
			}
			require.Contains(t, query, "dynamic")
			var got []string
			require.NoError(t, json.Unmarshal(query["dynamic"], &got))
			require.Equal(t, tc.want, got)
		})
	}
}
