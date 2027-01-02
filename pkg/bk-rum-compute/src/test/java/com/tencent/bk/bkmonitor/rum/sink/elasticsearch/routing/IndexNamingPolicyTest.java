// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.sink.elasticsearch.routing;

import static org.assertj.core.api.Assertions.assertThat;
import static org.assertj.core.api.Assertions.assertThatThrownBy;

import java.time.LocalDate;
import java.util.stream.Stream;
import org.junit.jupiter.api.Nested;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.Arguments;
import org.junit.jupiter.params.provider.EnumSource;
import org.junit.jupiter.params.provider.MethodSource;

/**
 * {@link IndexNamingPolicy} 单元测试。
 *
 * <p>覆盖四块：① 常量契约；② view / session 索引名生成；③ 路由 / 节点 key 生成；④ 输入校验。{@link
 * CrossFamilyContractTest} 是与 BK-Monitor Python 端的「绝对契约」——修改任何字符串拼接规则前必须同步 Python 端，
 * 并更新该测试。
 */
class IndexNamingPolicyTest {

  // ────────────────────────── 常量契约 ──────────────────────────

  @Nested
  class ConstantsTest {

    @Test
    void dateFormatIsYyyyMMdd() {
      assertThat(IndexNamingPolicy.DATE_FORMAT).isEqualTo("yyyyMMdd");
    }

    @Test
    void writePrefixIsWriteUnderscore() {
      assertThat(IndexNamingPolicy.WRITE_PREFIX).isEqualTo("write_");
    }

    @Test
    void writeDateSeparatorIsUnderscore() {
      assertThat(IndexNamingPolicy.WRITE_DATE_SEPARATOR).isEqualTo("_");
    }

    @Test
    void nodeKeySeparatorIsDash() {
      assertThat(IndexNamingPolicy.NODE_KEY_SEPARATOR).isEqualTo("-");
    }

    @Test
    void routeKeySeparatorIsColon() {
      assertThat(IndexNamingPolicy.ROUTE_KEY_SEPARATOR).isEqualTo(":");
    }
  }

  // ─────────────────────── VIEW / SESSION 家族契约 ───────────────────────

  @ParameterizedTest
  @MethodSource("familyFormattingCases")
  void formatsFamilyNames(
      IndexFamily family,
      int shard,
      LocalDate date,
      String logicalTable,
      String indexSet,
      String writeIndex,
      String searchPattern,
      String businessPrefix) {
    assertThat(IndexNamingPolicy.logicalTable(family, shard)).isEqualTo(logicalTable);
    assertThat(IndexNamingPolicy.indexSet(family, shard)).isEqualTo(indexSet);
    assertThat(IndexNamingPolicy.writeIndex(family, shard, date)).isEqualTo(writeIndex);
    assertThat(IndexNamingPolicy.searchPattern(family, shard)).isEqualTo(searchPattern);
    assertThat(family.businessPrefix()).isEqualTo(businessPrefix);
  }

  static Stream<Arguments> familyFormattingCases() {
    return Stream.of(
        Arguments.of(
            IndexFamily.VIEW,
            1,
            LocalDate.of(2026, 9, 10),
            "rum_global_view.precalculate_auto_1",
            "rum_global_view_precalculate_auto_1",
            "write_20260910_rum_global_view_precalculate_auto_1",
            "rum_global_view_precalculate_auto_1*",
            "rum_global_view."),
        Arguments.of(
            IndexFamily.SESSION,
            5,
            LocalDate.of(2026, 1, 1),
            "rum_global_session.precalculate_auto_5",
            "rum_global_session_precalculate_auto_5",
            "write_20260101_rum_global_session_precalculate_auto_5",
            "rum_global_session_precalculate_auto_5*",
            "rum_global_session."));
  }

  @ParameterizedTest
  @EnumSource(IndexFamily.class)
  void rejectsShardZeroForEveryFamily(IndexFamily family) {
    assertThatThrownBy(() -> IndexNamingPolicy.logicalTable(family, 0))
        .isInstanceOf(IllegalArgumentException.class);
  }

  @Test
  void namingSupportsShardCountsAboveDefault() {
    assertThat(IndexNamingPolicy.logicalTable(IndexFamily.VIEW, 6))
        .isEqualTo("rum_global_view.precalculate_auto_6");
  }

  // ────────────────────────── 路由 key ───────────────────────────

  @Nested
  class RouteKeyTest {

    @Test
    void appRouteKeyFormat() {
      assertThat(IndexNamingPolicy.routeKey(123L, "myApp")).isEqualTo("123:myApp");
    }

    @Test
    void appRouteKeyAcceptsZeroBizId() {
      assertThat(IndexNamingPolicy.routeKey(0L, "app")).isEqualTo("0:app");
    }

    @Test
    void appRouteKeyRejectsNullAppName() {
      assertThatThrownBy(
          () -> IndexNamingPolicy.routeKey(1L, null))
          .isInstanceOf(IllegalArgumentException.class);
    }

    @Test
    void appRouteKeyRejectsEmptyAppName() {
      assertThatThrownBy(
          () -> IndexNamingPolicy.routeKey(1L, ""))
          .isInstanceOf(IllegalArgumentException.class);
    }

    @Test
    void appRouteKeyRejectsBlankAppName() {
      assertThatThrownBy(
          () -> IndexNamingPolicy.routeKey(1L, "  "))
          .isInstanceOf(IllegalArgumentException.class);
    }
  }

  // ────────────────────────── 节点 key ───────────────────────────

  @Nested
  class NodeKeyTest {

    @Test
    void formatIsClusterIdDashTableName() {
      assertThat(
          IndexNamingPolicy.nodeKey(3L, "rum_global_view.precalculate_auto_1"))
          .isEqualTo("3-rum_global_view.precalculate_auto_1");
    }

    @Test
    void acceptsZeroClusterId() {
      assertThat(
          IndexNamingPolicy.nodeKey(0L, "rum_global_session.precalculate_auto_1"))
          .isEqualTo("0-rum_global_session.precalculate_auto_1");
    }

    @Test
    void rejectsNullTableName() {
      assertThatThrownBy(
          () -> IndexNamingPolicy.nodeKey(1L, null))
          .isInstanceOf(IllegalArgumentException.class);
    }

    @Test
    void rejectsEmptyTableName() {
      assertThatThrownBy(
          () -> IndexNamingPolicy.nodeKey(1L, ""))
          .isInstanceOf(IllegalArgumentException.class);
    }
  }

  // ────────────────────────── 跨家族契约 ─────────────────────────
  //
  // 本测试类是 IndexNamingPolicy 与 BK-Monitor Python 端的「绝对契约」。
  // 修改任何字符串拼接规则前必须先：
  //   1. 同步 BK-Monitor Python 端 storage.py 的同名方法
  //   2. 更新本测试的预期值
  //   3. 跑跨语言集成测试确认一致
  //
  // BK-Monitor Python 参考：
  //   get_index_write_alias(index) → "write_{date:%Y%m%d}_{index}"
  //   origin_index_name = result_table_id.replace(".", "_")
  //   search_index_name = origin_index_name + "*"

  @Nested
  class CrossFamilyContractTest {

    @Test
    void allShardsLogicalTableContract() {
      for (int n = 1; n <= IndexRouter.DEFAULT_DISPERSED_COUNT; n++) {
        assertThat(
            IndexNamingPolicy.logicalTable(IndexFamily.VIEW, n))
            .isEqualTo("rum_global_view.precalculate_auto_" + n);
        assertThat(
            IndexNamingPolicy.indexSet(IndexFamily.VIEW, n))
            .isEqualTo("rum_global_view_precalculate_auto_" + n);
        assertThat(
            IndexNamingPolicy.searchPattern(IndexFamily.VIEW, n))
            .isEqualTo("rum_global_view_precalculate_auto_" + n + "*");
      }
      for (int n = 1; n <= IndexRouter.DEFAULT_DISPERSED_COUNT; n++) {
        assertThat(
            IndexNamingPolicy.logicalTable(IndexFamily.SESSION, n))
            .isEqualTo("rum_global_session.precalculate_auto_" + n);
        assertThat(
            IndexNamingPolicy.indexSet(IndexFamily.SESSION, n))
            .isEqualTo("rum_global_session_precalculate_auto_" + n);
        assertThat(
            IndexNamingPolicy.searchPattern(IndexFamily.SESSION, n))
            .isEqualTo("rum_global_session_precalculate_auto_" + n + "*");
      }
    }

    @Test
    void writeIndexDateFormatContract() {
      // 覆盖年初/年末/闰年/普通日期的契约值，BK-Monitor Python 端使用相同 strftime("%Y%m%d") 行为
      assertThat(
          IndexNamingPolicy.writeIndex(IndexFamily.VIEW, 1, LocalDate.of(2026, 1, 1)))
          .isEqualTo("write_20260101_rum_global_view_precalculate_auto_1");
      assertThat(
          IndexNamingPolicy.writeIndex(IndexFamily.SESSION, 4, LocalDate.of(2026, 9, 9)))
          .isEqualTo("write_20260909_rum_global_session_precalculate_auto_4");
      assertThat(
          IndexNamingPolicy.writeIndex(IndexFamily.SESSION, 5, LocalDate.of(2026, 12, 31)))
          .isEqualTo("write_20261231_rum_global_session_precalculate_auto_5");
      assertThat(
          IndexNamingPolicy.writeIndex(IndexFamily.VIEW, 2, LocalDate.of(2024, 2, 29)))
          .isEqualTo("write_20240229_rum_global_view_precalculate_auto_2");
    }
  }

  // ────────────────────────── 家族间契约 ─────────────────────────

  @Nested
  class CrossFamilyDistinctnessTest {

    @Test
    void familiesHaveDistinctBusinessPrefixes() {
      // VIEW 和 SESSION 现在各占独立业务域（rum_global_view / rum_global_session）
      assertThat(IndexFamily.VIEW.businessPrefix()).isEqualTo("rum_global_view.");
      assertThat(IndexFamily.SESSION.businessPrefix()).isEqualTo("rum_global_session.");
      assertThat(
          IndexFamily.SESSION.businessPrefix())
          .isNotEqualTo(IndexFamily.VIEW.businessPrefix());
    }

    @Test
    void familiesAreDistinct() {
      assertThat(
          IndexFamily.SESSION.logicalTablePrefix())
          .isNotEqualTo(IndexFamily.VIEW.logicalTablePrefix());
      assertThat(
          IndexFamily.SESSION.purpose())
          .isNotEqualTo(IndexFamily.VIEW.purpose());
    }

    @Test
    void indexSetPrefixReplacesDot() {
      assertThat(
          IndexFamily.VIEW.indexSetPrefix())
          .isEqualTo("rum_global_view_precalculate_auto_");
      assertThat(
          IndexFamily.SESSION.indexSetPrefix())
          .isEqualTo("rum_global_session_precalculate_auto_");
    }

    @Test
    void logicalTablePrefixFormat() {
      assertThat(
          IndexFamily.VIEW.logicalTablePrefix())
          .isEqualTo("rum_global_view.precalculate_auto_");
      assertThat(
          IndexFamily.SESSION.logicalTablePrefix())
          .isEqualTo("rum_global_session.precalculate_auto_");
    }

    @Test
    void nullFamilyThrows() {
      assertThatThrownBy(
          () -> IndexNamingPolicy.logicalTable(null, 1))
          .isInstanceOf(IllegalArgumentException.class);
      assertThatThrownBy(
          () -> IndexNamingPolicy.indexSet((IndexFamily) null, 1))
          .isInstanceOf(IllegalArgumentException.class);
      assertThatThrownBy(
          () -> IndexNamingPolicy.writeIndex((IndexFamily) null, 1, LocalDate.now()))
          .isInstanceOf(IllegalArgumentException.class);
      assertThatThrownBy(
          () -> IndexNamingPolicy.searchPattern((IndexFamily) null, 1))
          .isInstanceOf(IllegalArgumentException.class);
    }
  }

  // ────────────────────────── 幂等性 ────────────────────────────

  @Nested
  class StabilityTest {

    @Test
    void indexSetIsIdempotentForAlreadyUnderscored() {
      String once = IndexNamingPolicy.indexSet("rum_global_view_precalculate_auto_1");
      String twice = IndexNamingPolicy.indexSet(once);
      assertThat(twice).isEqualTo(once);
    }

    @Test
    void searchPatternIsIndexSetPlusStar() {
      for (IndexFamily family : IndexFamily.values()) {
        for (int n = 1; n <= IndexRouter.DEFAULT_DISPERSED_COUNT; n++) {
          String indexSet = IndexNamingPolicy.indexSet(family, n);
          assertThat(IndexNamingPolicy.searchPattern(family, n)).isEqualTo(indexSet + "*");
        }
      }
    }
  }
}
