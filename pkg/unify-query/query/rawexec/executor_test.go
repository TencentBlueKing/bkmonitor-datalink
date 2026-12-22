package rawexec

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/query/structured"
	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/tsdb"
	routerInfluxdb "github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/router/influxdb"
)

type stubRawInstance struct {
	tsdb.Instance
	fn func(ctx context.Context, qry *metadata.Query, start, end time.Time, dataCh chan<- map[string]any) (int64, int64, *metadata.ResultTableOption, error)
}

func (s *stubRawInstance) QueryRawData(ctx context.Context, qry *metadata.Query, start, end time.Time, dataCh chan<- map[string]any) (int64, int64, *metadata.ResultTableOption, error) {
	return s.fn(ctx, qry, start, end, dataCh)
}

func TestExecutorIsolatesMetadataAndTracksPerTargetIssues(t *testing.T) {
	metadata.InitMetadata()
	parentCtx := metadata.InitHashID(context.Background())
	metadata.SetUser(parentCtx, &metadata.User{TenantID: "tenant_a", SpaceUID: "bkcc__100"})
	metadata.GetQueryParams(parentCtx).SetTime(time.Unix(10, 0), time.Unix(10, 0), time.Unix(20, 0), time.Minute, "s", "UTC")
	metadata.SetStatus(parentCtx, metadata.QueryRawPartial, "parent status")

	esMissingPrefix := structured.BuildTsDBFromResultTableDetail("missing.es", &routerInfluxdb.ResultTableDetail{
		TableId:     "missing.es",
		StorageId:   11,
		StorageType: metadata.ElasticsearchStorageType,
		DB:          "",
		SourceType:  "log",
	})
	esGood := structured.BuildTsDBFromResultTableDetail("apm_global.shared_trace_0001", &routerInfluxdb.ResultTableDetail{
		TableId:     "apm_global.shared_trace_0001",
		StorageId:   27,
		StorageType: metadata.ElasticsearchStorageType,
		DB:          "trace_pool01",
		Measurement: "__default__",
		SourceType:  "log",
	})
	dorisFail := structured.BuildTsDBFromResultTableDetail("100_bkapm.trace_shop", &routerInfluxdb.ResultTableDetail{
		TableId:     "100_bkapm.trace_shop",
		StorageId:   40,
		StorageType: metadata.BkSqlStorageType,
		DB:          "100_trace_cold",
		Measurement: "doris",
	})

	exec := &Executor{
		ResolveInstance: func(ctx context.Context, qry *metadata.Query) tsdb.Instance {
			return &stubRawInstance{
				fn: func(ctx context.Context, q *metadata.Query, start, end time.Time, dataCh chan<- map[string]any) (int64, int64, *metadata.ResultTableOption, error) {
					// 验证子执行上下文未继承父 Status，且使用本次 QueryTs 的时间窗
					require.Nil(t, metadata.GetStatus(ctx))
					require.Equal(t, int64(1796608790), start.Unix())
					require.Equal(t, int64(1796608870), end.Unix())

					if q.StorageID == "40" {
						return 0, 0, nil, errors.New("doris timeout")
					}
					dataCh <- map[string]any{"trace_id": "T1", "span_id": "C1"}
					return 1, 1, &metadata.ResultTableOption{SearchAfter: []any{1796608800000000, "T1", "C1"}}, nil
				},
			}
		},
	}

	qts := &structured.QueryTs{
		SpaceUid:  "bkcc__100",
		Start:     "1796608790",
		End:       "1796608870",
		Limit:     100,
		OrderBy:   structured.OrderBy{"-end_time", "-trace_id", "-span_id"},
		QueryList: []*structured.Query{{ReferenceName: "a", DataSource: structured.BkApm, TableID: "apm_global.shared_trace_0001"}},
		TsDBMap: map[string]structured.TsDBs{
			"a": {esMissingPrefix, esGood, dorisFail},
		},
	}

	res, err := exec.ExecutePage(parentCtx, qts)
	require.NoError(t, err)
	require.Len(t, res.PlannedTargets, 3)
	require.Len(t, res.SkippedTargets, 1)
	require.Equal(t, "missing_index_prefix", res.SkippedTargets[0].Reason)
	require.Len(t, res.FailedTargets, 1)
	require.Equal(t, "target_query_failed", res.FailedTargets[0].Reason)
	require.Len(t, res.Rows, 1)
	require.Equal(t, "T1", res.Rows[0]["trace_id"])

	// 父上下文 QueryParams 与 Status 完全不受污染
	require.Equal(t, int64(10), metadata.GetQueryParams(parentCtx).Start.Unix())
	require.Equal(t, "parent status", metadata.GetStatus(parentCtx).Message)
}
