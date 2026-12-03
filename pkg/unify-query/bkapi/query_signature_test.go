// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package bkapi

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

// Fixed wire values are shared with the Python sender's regression test.
func TestDirectQuerySignature(t *testing.T) {
	const key = "e3d233317999d99fa2d4608a3e39f9b6f5393b7aec9cf422fc571e647b5a0ebc"
	const proof = "sample-app:1700000000:fed972558a7f4fc385c3ec4ab4399c56bdb866586579f1f11c005da52e1535d7"
	const now = 1700000000
	own := newQueryUserVerifier("sample-app", "example-secret", "")
	trusted := newQueryUserVerifier("other-app", "", "sample-app:"+key)
	require.Equal(t, key, hex.EncodeToString(own.key))
	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/query/ts", nil)
		r.Header.Set(metadata.QueryUsernameHeader, "uid-a")
		r.Header.Set(metadata.TenantIDHeader, "tenant-a")
		r.Header.Set(metadata.BkQuerySourceHeader, "strategy:1,2")
		r.Header.Set(metadata.SpaceUIDHeader, "bkcc__1")
		return r
	}
	scope := metadata.User{TenantID: "tenant-a", SpaceUID: "bkcc__1"}
	capture := func(r *http.Request, proofs []string, at int64) context.Context {
		for _, value := range proofs {
			r.Header.Add(QuerySignatureHeader, value)
		}
		ctx := directQueryUserAt(r, at)
		require.Empty(t, r.Header.Values(QuerySignatureHeader))
		return ctx
	}
	for _, v := range []queryUserVerifier{own, trusted} {
		r := request()
		ctx := capture(r, []string{proof}, now)
		// Later handlers can mutate the request. The verifier uses the fields and time at ingress.
		r.Header.Set(metadata.QueryUsernameHeader, "later-user")
		r.URL.Path = "/later"
		api := &BkDataAPI{queryUserVerifier: v}
		account, err := api.executionUsername(ctx, scope, "legacy", true)
		require.NoError(t, err)
		require.Equal(t, "uid-a", account)
		for _, changed := range []metadata.User{
			{TenantID: "other", SpaceUID: scope.SpaceUID},
			{TenantID: scope.TenantID, SpaceUID: "another-space"},
			{TenantID: scope.TenantID, SpaceUID: scope.SpaceUID, SkipSpace: "caller"},
		} {
			_, err := api.executionUsername(ctx, changed, "legacy", true)
			require.ErrorIs(t, err, errQueryUser)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*http.Request)
	}{
		{"username", func(r *http.Request) { r.Header.Set(metadata.QueryUsernameHeader, "other") }},
		{"tenant", func(r *http.Request) { r.Header.Set(metadata.TenantIDHeader, "other") }},
		{"source", func(r *http.Request) { r.Header.Set(metadata.BkQuerySourceHeader, "backend") }},
		{"space", func(r *http.Request) { r.Header.Set(metadata.SpaceUIDHeader, "other") }},
		{"skip space", func(r *http.Request) { r.Header.Set(metadata.SkipSpaceHeader, "sample-app") }},
		{"method", func(r *http.Request) { r.Method = http.MethodGet }},
		{"path", func(r *http.Request) { r.URL.Path = "/other" }},
		{"duplicate account", func(r *http.Request) { r.Header.Add(metadata.QueryUsernameHeader, "uid-a") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request()
			tc.change(r)
			_, err := (&BkDataAPI{queryUserVerifier: own}).executionUsername(capture(r, []string{proof}, now), scope, "legacy", true)
			require.ErrorIs(t, err, errQueryUser)
		})
	}
	for _, tc := range []struct {
		v      queryUserVerifier
		proofs []string
		at     int64
	}{
		{own, []string{proof}, now + 61}, {own, []string{proof}, now - 6},
		{own, []string{proof, proof}, now}, {own, []string{"sample-app:bad"}, now},
		{own, []string{"unknown:bad", proof}, now},
		{newQueryUserVerifier("sample-app", "changed", ""), []string{proof}, now},
		{newQueryUserVerifier("", "", "broken"), []string{proof}, now},
		{newQueryUserVerifier("", "", "different-app:"+key), []string{proof}, now},
	} {
		_, err := (&BkDataAPI{queryUserVerifier: tc.v}).executionUsername(capture(request(), tc.proofs, tc.at), scope, "legacy", true)
		require.ErrorIs(t, err, errQueryUser)
	}
	for _, v := range []queryUserVerifier{{}, newQueryUserVerifier("different-app", "another-secret", "")} {
		account, err := (&BkDataAPI{queryUserVerifier: v}).executionUsername(capture(request(), []string{proof}, now), scope, "legacy", true)
		require.NoError(t, err)
		require.Equal(t, "legacy", account)
	}
}
