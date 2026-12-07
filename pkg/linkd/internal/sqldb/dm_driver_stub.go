// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

//go:build !dameng

package sqldb

import "database/sql"

const damengEnabled = false

func openDMSQL(cfg Config) (*sql.DB, error) {
	if _, err := BuildDMDSN(cfg); err != nil {
		return nil, err
	}
	return nil, ErrDamengDriverUnavailable
}

func dmErrorCode(error) (int64, bool) {
	return 0, false
}
