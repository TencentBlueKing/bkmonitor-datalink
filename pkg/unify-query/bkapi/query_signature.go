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
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/unify-query/metadata"
)

const QuerySignatureHeader = "X-Bk-Query-Signature"
const querySignaturePurpose = "bk-monitor/uq-query-user/v1"

type queryUserVerifier struct {
	appCode  string
	key      []byte
	explicit bool
}

func signatureMAC(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

// An explicit binding holds only the query-specific key. Otherwise the sender
// must prove possession of the same app identity UQ already uses for BKBase.
func newQueryUserVerifier(code, secret, binding string) queryUserVerifier {
	if binding != "" {
		app, encoded, _ := strings.Cut(binding, ":")
		key, err := hex.DecodeString(encoded)
		if err != nil || len(key) != sha256.Size {
			key = nil
		}
		return queryUserVerifier{appCode: app, key: key, explicit: true}
	}
	if code == "" || secret == "" {
		return queryUserVerifier{}
	}
	return queryUserVerifier{appCode: code, key: signatureMAC([]byte(secret), querySignaturePurpose+":"+code)}
}

// DirectQueryUser verifies a short-lived execution identity for this request's
// source and resource scope. The signature is consumed before handlers trace
// request headers. Unconfigured deployments keep their pre-existing identity.
func DirectQueryUser(r *http.Request) context.Context {
	proof := r.Header.Values(QuerySignatureHeader)
	r.Header.Del(QuerySignatureHeader)
	ctx := r.Context()
	if len(proof) == 0 {
		return ctx
	}
	// BKBase pins its application credentials on first use. Verify against that
	// same client even when a subsequent configuration reload changes bk_api.
	return GetBkDataAPI().queryUserVerifier.bind(r, proof, time.Now().Unix())
}

func (v queryUserVerifier) bind(r *http.Request, proof []string, now int64) context.Context {
	if len(proof) != 1 {
		return WithVerifiedQueryUser(r.Context(), "", "", "", "")
	}
	app, rest, _ := strings.Cut(proof[0], ":")
	if !v.explicit && (len(v.key) == 0 || v.appCode != app) {
		return r.Context()
	}
	tenant, user := r.Header.Get(metadata.TenantIDHeader), r.Header.Get(metadata.QueryUsernameHeader)
	space := r.Header.Get(metadata.SpaceUIDHeader)
	if v.appCode == "" || v.appCode != app || len(v.key) == 0 || tenant == "" || user == "" ||
		!v.valid(r, rest, now) {
		user = ""
	}
	return WithVerifiedQueryUser(r.Context(), tenant, space, r.Header.Get(metadata.SkipSpaceHeader), user)
}

func (v queryUserVerifier) valid(r *http.Request, proof string, now int64) bool {
	timestamp, encoded, _ := strings.Cut(proof, ":")
	issued, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || issued < now-60 || issued > now+5 {
		return false
	}
	mac, err := hex.DecodeString(encoded)
	if err != nil || len(mac) != sha256.Size {
		return false
	}
	fields := []string{querySignaturePurpose, v.appCode, timestamp, r.Method, r.URL.EscapedPath()}
	for _, name := range []string{metadata.TenantIDHeader, metadata.QueryUsernameHeader, metadata.BkQuerySourceHeader, metadata.SpaceUIDHeader, metadata.SkipSpaceHeader} {
		values := r.Header.Values(name)
		if len(values) > 1 {
			return false
		}
		fields = append(fields, r.Header.Get(name))
	}
	return hmac.Equal(mac, signatureMAC(v.key, strings.Join(fields, "\n")))
}
