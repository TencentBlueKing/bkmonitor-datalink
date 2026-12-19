// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.model;

/** Session 和 View 共享的事件计数。字段仍由各自的窗口 POJO 持有。 */
public interface EventCounters {
  int getActionCount();

  void setActionCount(int count);

  int getResourceCount();

  void setResourceCount(int count);

  int getRequestCount();

  void setRequestCount(int count);

  int getErrorCount();

  void setErrorCount(int count);

  int getRequestErrorCount();

  void setRequestErrorCount(int count);

  int getLongTaskCount();

  void setLongTaskCount(int count);

  int getFrustrationCount();

  void setFrustrationCount(int count);

  int getTraceCount();

  void setTraceCount(int count);
}
