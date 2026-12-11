// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package metadata

import (
	"context"
	"strings"
)

// User
type User struct {
	Key       string
	TenantID  string
	SpaceUID  string
	SkipSpace string

	Source string
	Name   string
	HashID string

	// AuthVerified / AuthAppCode / AuthUsername 由认证中间件（如 JWT 验签）写入，
	// 不从可伪造的普通请求头（如 Bk-Query-Source）读取，用于安全敏感决策（如护栏豁免）。
	AuthVerified bool
	AuthAppCode  string
	AuthUsername string
}

// SetAuthIdentity 记录经认证中间件验签通过后的可信身份。
func SetAuthIdentity(ctx context.Context, appCode, username string) {
	if md == nil {
		return
	}
	user := GetUser(ctx)
	user.AuthVerified = true
	user.AuthAppCode = appCode
	user.AuthUsername = username
	md.set(ctx, UserKey, user)
}

// SetUser
func SetUser(ctx context.Context, user *User) {
	if md != nil {
		user.HashID = hashID(ctx)
		arr := strings.Split(user.Key, ":")
		if len(arr) > 0 {
			user.Source = arr[0]
			if len(arr) > 1 {
				user.Name = arr[1]
			}
		}
		md.set(ctx, UserKey, user)
	}
}

// GetUser
func GetUser(ctx context.Context) *User {
	if md != nil {
		r, ok := md.get(ctx, UserKey)
		if ok {
			if v, ok := r.(*User); ok {
				return v
			}
		}
	}
	return &User{}
}

// IsSkipSpace 判断是否跳过路由信息
func (u *User) IsSkipSpace() bool {
	return u.SkipSpace != ""
}

func GetBkBizID(ctx context.Context) string {
	user := GetUser(ctx)
	bizPrefix := "bkcc__"

	if strings.HasPrefix(user.SpaceUID, bizPrefix) {
		return strings.TrimPrefix(user.SpaceUID, bizPrefix)
	} else {
		return ""
	}
}
