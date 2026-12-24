package bkapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

func TestLookupDoesNotHoldCanceledQuery(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		fmt.Fprint(w, `{"data":[{"bk_username":"virtual"}]}`)
	}))
	defer server.Close()
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	oldClient := userAPIClient
	userAPIClient = server.Client()
	t.Cleanup(func() { userAPIClient = oldClient })
	api := &BkDataAPI{bkAPI: &BkAPI{}, adminLogin: "login", userAPIURL: server.URL}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := api.queryUsername(ctx, "tenant", AdminUserName)
		done <- err
	}()
	<-started
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceled caller waited for the shared HTTP lookup")
	}
	unblock()
	username, err := api.queryUsername(context.Background(), "tenant", AdminUserName)
	require.NoError(t, err)
	require.Equal(t, "virtual", username)
	require.EqualValues(t, 1, calls.Load())
}

func TestConfiguredQueryAuth(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/api/bk-user/prod/api/v3/open/tenant/virtual-users/-/lookup/", r.URL.Path)
		require.Equal(t, "login_name", r.URL.Query().Get("lookup_field"))
		require.Equal(t, "service+login", r.URL.Query().Get("lookups"))
		require.JSONEq(t, `{"bk_app_code":"app","bk_app_secret":"secret"}`, r.Header.Get(BkAPIAuthorization))
		tenant := r.Header.Get("X-Bk-Tenant-Id")
		if tenant == "missing" {
			fmt.Fprint(w, `{"code":0,"data":[]}`)
			return
		}
		fmt.Fprintf(w, `{"code":0,"data":[{"bk_username":%q}]}`, tenant+"-virtual")
	}))
	defer server.Close()
	oldClient := userAPIClient
	userAPIClient = server.Client()
	t.Cleanup(func() { userAPIClient = oldClient })

	t.Setenv("BKAPP_USER_API_BASE_URL", "")
	t.Setenv("BK_COMPONENT_API_URL", server.URL)
	api := &BkDataAPI{
		bkAPI:      &BkAPI{authConfig: map[string]string{BkAppCodeKey: "app", BkSecretKey: "secret", BkUserNameKey: AdminUserName}},
		authConfig: map[string]string{BkDataAuthenticationMethodKey: "user", BkUserNameKey: AdminUserName},
		adminLogin: "service+login", userAPIURL: userAPIBaseURL("", ""),
	}
	oldMode := viper.GetBool("http.multi_tenant_mode")
	setMode := func(multi bool) {
		viper.Set("http.multi_tenant_mode", multi)
		LoadConfig()
	}
	t.Cleanup(func() { setMode(oldMode) })
	input := map[string]string{"Content-Type": "application/json"}
	for _, tc := range []struct {
		multi            bool
		tenant, wantUser string
	}{
		{false, "system", "default-virtual"}, {false, "", "default-virtual"},
		{true, "first", "first-virtual"}, {true, "second", "second-virtual"}, {true, "first", "first-virtual"},
	} {
		setMode(tc.multi)
		auth, headers, err := QueryAuth(context.Background(), api, tc.tenant, input)
		require.NoError(t, err)
		require.Equal(t, tc.wantUser, auth[BkUserNameKey])
		for _, key := range []string{BkAPIAuthorization, BkDataAuthorization} {
			var decoded map[string]string
			require.NoError(t, json.Unmarshal([]byte(headers[key]), &decoded))
			require.Equal(t, tc.wantUser, decoded[BkUserNameKey])
		}
	}
	require.EqualValues(t, 3, calls.Load())
	require.Len(t, input, 1, "request headers must not mutate shared options")
	for _, tenant := range []string{"", "missing", "missing"} {
		_, _, err := QueryAuth(context.Background(), api, tenant, input)
		require.Error(t, err)
	}
	require.EqualValues(t, 5, calls.Load(), "a missing tenant fails locally, unsuccessful lookups are retried")

	api.authConfig[BkDataAuthenticationMethodKey] = "token"
	api.authConfig[BkDataDataTokenKey] = "test-token"
	auth, _, err := QueryAuth(context.Background(), api, "missing", input)
	require.NoError(t, err)
	require.Equal(t, AdminUserName, auth[BkUserNameKey])
	require.Equal(t, "test-token", auth[BkDataDataTokenKey])
	api.authConfig[BkDataAuthenticationMethodKey], api.adminLogin = "user", ""
	setMode(false)
	auth, _, err = QueryAuth(context.Background(), api, "missing", input)
	require.NoError(t, err)
	require.Equal(t, AdminUserName, auth[BkUserNameKey])
	require.EqualValues(t, 5, calls.Load())
	t.Setenv("BKAPP_USER_API_BASE_URL", server.URL+"/custom/")
	require.Equal(t, server.URL+"/custom/", userAPIBaseURL("", ""))
}

func TestLegacyBKUserGateway(t *testing.T) {
	t.Setenv("BKAPP_USER_API_BASE_URL", "")
	t.Setenv("BK_COMPONENT_API_URL", "")
	require.Equal(t, "https://example.test/api/bk-user/prod/", userAPIBaseURL("https://example.test/", "api/bk-base/preview/v3/queryengine"))
	require.Equal(t, "https://example.test/gateway/api/bk-user/prod/", userAPIBaseURL("https://example.test/gateway/api/bk-base", "other-stage/resource"))
	require.Empty(t, userAPIBaseURL("https://dedicated.example.test", "prod/v3/queryengine"))
	require.Empty(t, userAPIBaseURL("", "api/bk-base/prod/v3/queryengine"))
	api := &BkDataAPI{
		bkAPI: &BkAPI{}, adminLogin: "login",
		authConfig: map[string]string{BkDataAuthenticationMethodKey: "user"},
	}
	_, _, err := QueryAuth(context.Background(), api, "tenant", nil)
	require.ErrorContains(t, err, "BKAPP_USER_API_BASE_URL or BK_COMPONENT_API_URL")
}

func TestQueryUser(t *testing.T) {
	api := &BkDataAPI{
		bkAPI:      &BkAPI{authConfig: map[string]string{BkUserNameKey: AdminUserName}},
		authConfig: map[string]string{BkDataAuthenticationMethodKey: "user"},
		// The original lookup would return an error without a BKUser route.
		adminLogin: "service-login",
	}
	ctx := WithQueryUser(context.Background(), "resource", "", "", "resolved-user")
	auth, headers, err := QueryAuth(ctx, api, "resource", nil)
	require.NoError(t, err)
	require.Equal(t, "resolved-user", auth[BkUserNameKey])
	for _, key := range []string{BkAPIAuthorization, BkDataAuthorization} {
		var decoded map[string]string
		require.NoError(t, json.Unmarshal([]byte(headers[key]), &decoded))
		require.Equal(t, auth[BkUserNameKey], decoded[BkUserNameKey])
	}
	_, _, err = QueryAuth(ctx, api, "another-resource", nil)
	require.ErrorIs(t, err, errQueryUser)
	for _, key := range []string{metadata.SpaceUIDHeader, metadata.SkipSpaceHeader} {
		_, _, err = QueryAuth(ctx, api, "resource", map[string]string{key: "different"})
		require.ErrorIs(t, err, errQueryUser)
	}
	_, _, err = QueryAuth(context.Background(), api, "resource", nil)
	require.ErrorContains(t, err, "BKUser admin lookup")

	api.authConfig[BkDataAuthenticationMethodKey] = "token"
	auth, _, err = QueryAuth(ctx, api, "another-resource", nil)
	require.NoError(t, err)
	require.Equal(t, AdminUserName, auth[BkUserNameKey])
}

func TestQueryUserSourceObservations(t *testing.T) {
	provider := sdktrace.NewTracerProvider()
	t.Cleanup(func() { require.NoError(t, provider.Shutdown(context.Background())) })
	counts := func(t *testing.T) map[string]float64 {
		t.Helper()
		result := map[string]float64{}
		families, err := prometheus.DefaultGatherer.Gather()
		require.NoError(t, err)
		for _, family := range families {
			if family.GetName() == "unify_query_bkbase_query_user_auth_total" {
				for _, metric := range family.Metric {
					require.Len(t, metric.Label, 1)
					require.Equal(t, "source", metric.Label[0].GetName())
					result[metric.Label[0].GetValue()] = metric.Counter.GetValue()
				}
			}
		}
		return result
	}
	for _, tc := range []struct {
		name, method, tenant, adminLogin, source string
		withUser, wantError, standalone          bool
	}{
		{name: "caller", method: "user", tenant: "tenant", withUser: true, source: "caller"},
		{name: "legacy", method: "user", tenant: "tenant", source: "legacy"},
		{name: "token", method: "token", tenant: "tenant", withUser: true},
		{name: "standalone body fields", method: "user", tenant: "tenant", withUser: true, standalone: true},
		{name: "different tenant", method: "user", tenant: "other", withUser: true, wantError: true},
		{name: "failed lookup", method: "user", tenant: "tenant", adminLogin: "login", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, span := provider.Tracer("test").Start(context.Background(), "query")
			if tc.withUser {
				ctx = WithQueryUser(ctx, "tenant", "", "", "example-user")
			}
			api := &BkDataAPI{
				bkAPI:      &BkAPI{authConfig: map[string]string{BkUserNameKey: AdminUserName}},
				authConfig: map[string]string{BkDataAuthenticationMethodKey: tc.method},
				adminLogin: tc.adminLogin,
			}
			if tc.standalone {
				// Independent storage keeps its original request body, even in user mode.
				config := GetBkDataAPI().authConfig
				key := BkDataAuthenticationMethodKey
				original := config[key]
				config[key] = tc.method
				t.Cleanup(func() { config[key] = original })
				api = nil
			}
			before := counts(t)
			auth, _, err := QueryAuth(ctx, api, tc.tenant, nil)
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.method, auth[BkDataAuthenticationMethodKey])
			}
			span.End()
			attributes := span.(sdktrace.ReadOnlySpan).Attributes()
			if tc.source == "" {
				require.Empty(t, attributes)
			} else {
				require.Equal(t, []attribute.KeyValue{attribute.String("bkbase-query-user-source", tc.source)}, attributes)
				before[tc.source]++
			}
			require.Equal(t, before, counts(t))
		})
	}
}
