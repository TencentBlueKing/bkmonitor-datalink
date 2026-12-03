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

type directQuerySignature struct {
	appCode, message string
	mac              []byte
}

// DirectQueryUser consumes the header before handlers trace it. Only a BKBase
// user query needs to initialize the backend client and verify this assertion.
func DirectQueryUser(r *http.Request) context.Context {
	return directQueryUserAt(r, time.Now().Unix())
}

func directQueryUserAt(r *http.Request, receivedAt int64) context.Context {
	proof := r.Header.Values(QuerySignatureHeader)
	r.Header.Del(QuerySignatureHeader)
	ctx := r.Context()
	if len(proof) == 0 {
		return ctx
	}
	if len(proof) != 1 {
		return WithVerifiedQueryUser(ctx, "", "", "", "")
	}
	return context.WithValue(ctx, queryUserKey{}, queryUser{
		tenantID:  r.Header.Get(metadata.TenantIDHeader),
		username:  r.Header.Get(metadata.QueryUsernameHeader),
		space:     r.Header.Get(metadata.SpaceUIDHeader),
		skipSpace: r.Header.Get(metadata.SkipSpaceHeader),
		signature: readDirectSignature(r, proof[0], receivedAt),
	})
}

func readDirectSignature(r *http.Request, proof string, receivedAt int64) *directQuerySignature {
	app, rest, _ := strings.Cut(proof, ":")
	sig := &directQuerySignature{appCode: app}
	timestamp, encoded, _ := strings.Cut(rest, ":")
	issued, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || issued < receivedAt-60 || issued > receivedAt+5 {
		return sig
	}
	mac, err := hex.DecodeString(encoded)
	if err != nil || len(mac) != sha256.Size {
		return sig
	}
	fields := []string{querySignaturePurpose, app, timestamp, r.Method, r.URL.EscapedPath()}
	for _, name := range []string{metadata.TenantIDHeader, metadata.QueryUsernameHeader, metadata.BkQuerySourceHeader, metadata.SpaceUIDHeader, metadata.SkipSpaceHeader} {
		values := r.Header.Values(name)
		if len(values) > 1 {
			return sig
		}
		fields = append(fields, r.Header.Get(name))
	}
	sig.message, sig.mac = strings.Join(fields, "\n"), mac
	return sig
}

// An unknown issuer without an explicit binding keeps the legacy identity.
// An invalid assertion from a configured issuer must not fall back to it.
func (v queryUserVerifier) verifiedUser(ctx context.Context) (queryUser, bool) {
	user, ok := ctx.Value(queryUserKey{}).(queryUser)
	if !ok || user.signature == nil {
		return user, ok
	}
	sig := user.signature
	if !v.explicit && (len(v.key) == 0 || sig.appCode != v.appCode) {
		return queryUser{}, false
	}
	if v.appCode == "" || sig.appCode != v.appCode || len(v.key) == 0 ||
		sig.mac == nil || !hmac.Equal(sig.mac, signatureMAC(v.key, sig.message)) {
		user.username = ""
	}
	return user, true
}
