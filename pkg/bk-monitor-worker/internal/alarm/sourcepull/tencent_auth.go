// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepull

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"time"
)

func sha256hex(s string) string {
	b := sha256.Sum256([]byte(s))
	return hex.EncodeToString(b[:])
}

func hmacsha256(s, key string) string {
	hashed := hmac.New(sha256.New, []byte(key))
	hashed.Write([]byte(s))
	return string(hashed.Sum(nil))
}

// 腾讯云api auth 算法
const tc3Algorithm = "TC3-HMAC-SHA256"

// 根据请求参数生成腾讯云验证token
func tencentAuthorization(reqTimestamp int64, tencentApiAuth tencentAuth,
	host, payload, httpRequestMethod string,
) string {
	// step 1: build canonical request string
	service := strings.Split(host, ".")[0]
	canonicalURI := "/"
	canonicalQueryString := ""
	canonicalHeaders := "content-type:application/json; charset=utf-8\n" + "host:" + host + "\n"
	signedHeaders := "content-type;host"
	hashedRequestPayload := sha256hex(payload)
	canonicalRequest := fmt.Sprintf("%s\n%s\n%s\n%s\n%s\n%s",
		httpRequestMethod,
		canonicalURI,
		canonicalQueryString,
		canonicalHeaders,
		signedHeaders,
		hashedRequestPayload)

	// step 2: build string to sign
	date := time.Unix(reqTimestamp, 0).UTC().Format("2006-01-02")
	credentialScope := fmt.Sprintf("%s/%s/tc3_request", date, service)
	hashedCanonicalRequest := sha256hex(canonicalRequest)
	string2sign := fmt.Sprintf("%s\n%d\n%s\n%s",
		tc3Algorithm,
		reqTimestamp,
		credentialScope,
		hashedCanonicalRequest)

	// step 3: build sign string and signature
	secretDate := hmacsha256(date, "TC3"+tencentApiAuth.SecretKey)
	secretService := hmacsha256(service, secretDate)
	secretSigning := hmacsha256("tc3_request", secretService)
	signature := hex.EncodeToString([]byte(hmacsha256(string2sign, secretSigning)))

	// step 4: build tencent cloud api authorization
	authorization := fmt.Sprintf("%s Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		tc3Algorithm,
		tencentApiAuth.SecretID,
		credentialScope,
		signedHeaders,
		signature)

	return authorization
}

// 配置腾讯云认证header信息
func setTencentAuth(request *http.Request, tencentApiAuth tencentAuth, payload string) {
	host := request.URL.Host
	timestamp := time.Now().Unix()
	// build tencent cloud api authorization
	authorization := tencentAuthorization(timestamp, tencentApiAuth, host, payload, request.Method)

	request.Header.Add("Host", host)
	request.Header.Add("X-TC-Timestamp", fmt.Sprintf("%d", timestamp))
	request.Header.Add("X-TC-Action", tencentApiAuth.Action)
	request.Header.Add("X-TC-Version", tencentApiAuth.Version)
	request.Header.Add("X-TC-Region", tencentApiAuth.Region)
	request.Header.Add("Authorization", authorization)
}
