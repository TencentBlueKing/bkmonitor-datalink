// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.sink.elasticsearch;

import com.tencent.bk.bkmonitor.rum.sink.elasticsearch.routing.IndexFamily;
import com.tencent.bk.bkmonitor.rum.sink.elasticsearch.routing.IndexRouter;
import com.tencent.bk.bkmonitor.rum.sink.elasticsearch.routing.IndexRouterCache;
import java.util.LinkedHashMap;
import java.util.Map;

/** 通用预计算记录的 ES emitter。 */
public final class GenericDocumentEmitter<T extends PrecomputeRecord>
    extends AbstractDocumentEmitter<T> {

  private static final long serialVersionUID = 1L;

  GenericDocumentEmitter(
      IndexFamily family, long clusterId, int cacheMaxSize, int cacheTtlMinutes) {
    this(family, clusterId, cacheMaxSize, cacheTtlMinutes, IndexRouter.DEFAULT_DISPERSED_COUNT);
  }

  GenericDocumentEmitter(
      IndexFamily family, long clusterId, int cacheMaxSize, int cacheTtlMinutes,
      int dispersedCount) {
    super(
        new GenericDocumentAdapter<>(family),
        clusterId,
        cacheMaxSize,
        cacheTtlMinutes,
        dispersedCount);
  }

  /** 测试用：注入预构建缓存。 */
  static <T extends PrecomputeRecord> GenericDocumentEmitter<T> withCache(
      IndexFamily family, IndexRouterCache cache) {
    GenericDocumentEmitter<T> emitter = new GenericDocumentEmitter<>(family, 0L, 0, 0);
    emitter.setCacheForTest(cache);
    return emitter;
  }

  private static final class GenericDocumentAdapter<T extends PrecomputeRecord>
      implements DocumentAdapter<T> {
    private static final long serialVersionUID = 1L;

    private final IndexFamily family;

    private GenericDocumentAdapter(IndexFamily family) {
      this.family = family;
    }

    @Override
    public IndexFamily family() {
      return family;
    }

    @Override
    public boolean hasRequiredRoutingFields(T record) {
      return record.appName() != null
          && !record.appName().isBlank()
          && record.documentId() != null
          && record.indexDate() != null
          && !record.indexDate().isBlank();
    }

    @Override
    public long bkBizId(T record) {
      return record.bkBizId();
    }

    @Override
    public String appName(T record) {
      return record.appName();
    }

    @Override
    public String documentId(T record) {
      return record.documentId();
    }

    @Override
    public String indexDate(T record) {
      return record.indexDate();
    }

    @Override
    public Map<String, Object> toDocumentFields(T record) {
      return new LinkedHashMap<>(record.toDocument());
    }
  }
}
