// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package sourcepush

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Shopify/sarama"
	"github.com/gin-gonic/gin"
	"github.com/jmespath/go-jmespath"
	"github.com/stretchr/testify/require"
)

func post(t *testing.T, receiver *Receiver, url, token, body string, status int) map[string]any {
	t.Helper()
	resp := httptest.NewRecorder()
	req := httptest.NewRequest("POST", url, strings.NewReader(body))
	req.Header.Set("X-Bk-Fta-Token", token)
	req.Header.Set("X-Request-ID", "report-1")
	router := gin.New()
	router.POST("/event/:receiverID", receiver.Receive)
	router.POST("/event/:receiverID/", receiver.Receive)
	router.ServeHTTP(resp, req)
	require.Equal(t, status, resp.Code, resp.Body.String())
	require.Equal(t, "report-1", resp.Header().Get("X-Request-ID"))
	var result map[string]any
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &result))
	require.Equal(t, status == 200, result["result"])
	require.Equal(t, "report-1", result["request_id"])
	return result
}

func TestHTTPPush(t *testing.T) {
	var sent []*sarama.ProducerMessage
	var async bool
	var sendErr error
	dst := &publisher{send: func(_ context.Context, batch []*sarama.ProducerMessage, ignore bool) error {
		sent = append(sent, batch...)
		async = ignore
		return sendErr
	}}
	s := &source{DataID: 42, PluginID: "a_b", BizID: 7, Topic: "alarm", output: dst, path: jmespath.MustCompile("a.events"), multiple: true}
	receiver := &Receiver{}
	const body = `{"a":{"events":[{"name":"first","__bk_event_id__":"old"},{"name":"second"}]}}`
	post(t, receiver, "/event/a_b_42", "good", body, 503)
	receiver.routes = map[string]map[string]*source{s.id(): {"good": s}}
	post(t, receiver, "/event/a_b/", "good", body, 404)
	post(t, receiver, "/event/a_b_42/", "", body, 401)
	post(t, receiver, "/event/a_b_42?debug=1", "bad", body, 401)
	for _, raw := range []string{"{", `{"a":{"events":{}}}`, `{"a":{"events":[{},42]}}`} {
		post(t, receiver, "/event/a_b_42", "good", raw, 400)
	}
	preview := post(t, receiver, "/event/a_b_42/?debug=1", "good", body, 200)
	require.Len(t, preview["data"], 2)
	require.Empty(t, sent)
	result := post(t, receiver, "/event/a_b_42", "good", body, 200)
	require.Nil(t, result["data"])
	require.False(t, async)
	require.Len(t, sent, 2)
	var previous any
	for i, msg := range sent {
		require.Equal(t, "alarm", msg.Topic)
		b, err := msg.Value.Encode()
		require.NoError(t, err)
		var wire map[string]any
		require.NoError(t, json.Unmarshal(b, &wire))
		require.EqualValues(t, 42, wire["bk_data_id"])
		require.Equal(t, "a_b", wire["bk_plugin_id"])
		require.NotZero(t, wire["bk_ingest_time"])
		require.Len(t, wire["data"], 1)
		event := wire["data"].([]any)[0].(map[string]any)
		require.Equal(t, []string{"first", "second"}[i], event["name"])
		require.Regexp(t, "^[a-f0-9]{32}$", event["__bk_event_id__"])
		require.NotEqual(t, previous, event["__bk_event_id__"])
		previous = event["__bk_event_id__"]
	}
	post(t, receiver, "/event/a_b_42/?ignore_result=1", "good", body, 200)
	require.True(t, async)
	sendErr = errors.New("internal broker details")
	result = post(t, receiver, "/event/a_b_42", "good", body, 500)
	require.NotContains(t, result["message"], sendErr.Error())
}

func TestGlobalReceiverFormats(t *testing.T) {
	for _, tc := range []struct{ format, body, path, key string }{
		{"json", `{"name":"alarm"}`, "", "name"},
		{"yml", "obj:\n  name: alarm", "obj", "name"},
		{"xml", "<obj><name>alarm</name></obj>", "obj", "name"},
		{"text", "alarm", "", "text"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			s := &source{PluginID: "global_12", DataID: 45, format: tc.format}
			if tc.path != "" {
				s.path = jmespath.MustCompile(tc.path)
			}
			receiver := &Receiver{routes: map[string]map[string]*source{s.id(): {"global": s}}}
			data := post(t, receiver, "/event/global_12/?debug=1", "global", tc.body, 200)["data"]
			require.Equal(t, "alarm", data.([]any)[0].(map[string]any)[tc.key])
			post(t, receiver, "/event/global_12_45", "global", tc.body, 404)
		})
	}
}
