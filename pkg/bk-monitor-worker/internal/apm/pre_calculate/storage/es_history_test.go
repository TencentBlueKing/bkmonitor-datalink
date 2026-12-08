// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package storage

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	elasticsearch "github.com/elastic/go-elasticsearch/v7"
)

type trackedESResponse struct {
	io.Reader
	closes int
}

func (body *trackedESResponse) Close() error {
	body.closes++
	return nil
}

type esTestTransport func(*http.Request) (*http.Response, error)

func (transport esTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestESQueryClosesResponse(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "successful search", status: http.StatusOK, body: `{"hits":{"hits":[]}}`},
		{name: "malformed search response", status: http.StatusOK, body: `{"hits":{"hits":[}`},
		{name: "HTTP error response", status: http.StatusBadRequest, body: `{"error":"invalid query"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &trackedESResponse{Reader: strings.NewReader(tc.body)}
			client, err := elasticsearch.NewClient(elasticsearch.Config{
				Addresses: []string{"http://example.test"},
				Transport: esTestTransport(func(request *http.Request) (*http.Response, error) {
					if request.URL.Path == "/" {
						// The client's first request verifies the ES product separately.
						return &http.Response{
							StatusCode: http.StatusOK,
							Header:     http.Header{"X-Elastic-Product": []string{"Elasticsearch"}},
							Body:       io.NopCloser(strings.NewReader("{}")),
							Request:    request,
						}, nil
					}
					return &http.Response{
						StatusCode: tc.status,
						Header:     http.Header{"X-Elastic-Product": []string{"Elasticsearch"}},
						Body:       body,
						Request:    request,
					}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			es := esStorage{ctx: context.Background(), client: client}
			_, err = es.Query(EsQueryData{Converter: func(body io.ReadCloser) (any, error) {
				return nil, VisitESSearchHits(body, func(map[string]any) error { return nil })
			}})
			if wantError := tc.name != "successful search"; (err != nil) != wantError {
				t.Fatalf("got error %v, expect error: %v", err, wantError)
			}
			if body.closes != 1 {
				t.Fatalf("response closed %d times, want 1", body.closes)
			}
		})
	}
}
