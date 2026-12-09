// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import static org.assertj.core.api.Assertions.assertThat;

import com.tencent.bk.bkmonitor.rum.aggregation.FieldAggregation.FieldRule;
import com.tencent.bk.bkmonitor.rum.aggregation.FieldAggregation.FieldSource;
import com.tencent.bk.bkmonitor.rum.model.Resource;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import java.util.List;
import java.util.Map;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Nested;
import org.junit.jupiter.api.Test;

/**
 * {@link FieldAggregation} 原子规则单元测试。
 *
 * <p>每个规则在最小 Holder 上验证语义；{@link ApplyAllTest} 验证批量执行的顺序。 source 用返回常量的
 * lambda（忽略入参），便于纯逻辑断言。
 */
class FieldAggregationTest {

  /** 通用 holder：覆盖字符串 / 包装 Long 字段类型。 */
  static final class Holder {
    String s;
    Long lo;
    Long nonNeg;

    String getS() {
      return s;
    }

    void setS(String v) {
      this.s = v;
    }

    Long getLo() {
      return lo;
    }

    void setLo(Long v) {
      this.lo = v;
    }

    Long getNonNeg() {
      return nonNeg;
    }

    void setNonNeg(Long v) {
      this.nonNeg = v;
    }
  }

  /** 返回常量字符串的 source（忽略事件内容）。 */
  private static FieldSource<String> constantString(String value) {
    return (event, resource, attributes) -> value;
  }

  /** 返回常量 Long 的 source（忽略事件内容）。 */
  private static FieldSource<Long> constantLong(Long value) {
    return (event, resource, attributes) -> value;
  }

  @Nested
  class FirstNonEmptyTest {

    @Test
    void writesNonEmptyCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonEmpty(constantString("phase1"), Holder::getS, Holder::setS);
      rule.apply(h, null, null, null);
      assertThat(h.s).isEqualTo("phase1");
    }

    @Test
    void ignoresNullCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonEmpty(constantString(null), Holder::getS, Holder::setS);
      rule.apply(h, null, null, null);
      assertThat(h.s).isNull();
    }

    @Test
    void ignoresBlankCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonEmpty(constantString("   "), Holder::getS, Holder::setS);
      rule.apply(h, null, null, null);
      assertThat(h.s).isNull();
    }

    @Test
    void doesNotOverwriteExistingValue() {
      Holder h = new Holder();
      h.s = "phase1";
      FieldRule<Holder> rule =
          FieldAggregation.firstNonEmpty(constantString("phase2"), Holder::getS, Holder::setS);
      rule.apply(h, null, null, null);
      assertThat(h.s).isEqualTo("phase1");
    }

    @Test
    void doesNotEvaluateSourceWhenValueAlreadyExists() {
      Holder h = new Holder();
      h.s = "phase1";
      AtomicInteger evaluations = new AtomicInteger();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonEmpty(
              (event, resource, attributes) -> {
                evaluations.incrementAndGet();
                return "phase2";
              },
              Holder::getS,
              Holder::setS);

      rule.apply(h, new RumEvent(), null, null);

      assertThat(evaluations).hasValue(0);
      assertThat(h.s).isEqualTo("phase1");
    }
  }

  @Nested
  class FirstNonNullBoxedTest {

    @Test
    void writesFirstNonNullCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonNullBoxed(constantLong(42L), Holder::getLo, Holder::setLo);
      rule.apply(h, null, null, null);
      assertThat(h.lo).isEqualTo(42L);
    }

    @Test
    void ignoresNullCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonNullBoxed(constantLong(null), Holder::getLo, Holder::setLo);
      rule.apply(h, null, null, null);
      assertThat(h.lo).isNull();
    }

    @Test
    void doesNotOverwriteExistingValue() {
      Holder h = new Holder();
      h.lo = 1L;
      FieldRule<Holder> rule =
          FieldAggregation.firstNonNullBoxed(constantLong(2L), Holder::getLo, Holder::setLo);
      rule.apply(h, null, null, null);
      assertThat(h.lo).isEqualTo(1L);
    }
  }

  @Nested
  class FirstNonNegativeLongTest {

    @Test
    void writesZeroCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonNegativeLong(
              constantLong(0L), Holder::getNonNeg, Holder::setNonNeg);
      rule.apply(h, null, null, null);
      assertThat(h.nonNeg).isEqualTo(0L);
    }

    @Test
    void ignoresNegativeCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonNegativeLong(
              constantLong(-1L), Holder::getNonNeg, Holder::setNonNeg);
      rule.apply(h, null, null, null);
      assertThat(h.nonNeg).isNull();
    }

    @Test
    void ignoresNullCandidate() {
      Holder h = new Holder();
      FieldRule<Holder> rule =
          FieldAggregation.firstNonNegativeLong(
              constantLong(null), Holder::getNonNeg, Holder::setNonNeg);
      rule.apply(h, null, null, null);
      assertThat(h.nonNeg).isNull();
    }
  }

  @Nested
  class FieldSourceTest {

    @Test
    void fromResourceReadsFieldWhenPresent() {
      Resource resource = new Resource();
      resource.setServiceName("svc");
      FieldSource<String> source = FieldAggregation.fromResource(Resource::getServiceName);
      assertThat(source.get(new RumEvent(), resource, null)).isEqualTo("svc");
    }

    @Test
    void fromResourceReturnsNullWhenResourceMissing() {
      FieldSource<String> source = FieldAggregation.fromResource(Resource::getServiceName);
      assertThat(source.get(new RumEvent(), null, null)).isNull();
    }

    @Test
    void fromSpanReadsFieldWhenPresent() {
      RumEvent event = new RumEvent();
      Span span = new Span();
      span.setAppName("app");
      event.setSpan(span);
      FieldSource<String> source = FieldAggregation.fromSpan(Span::getAppName);
      assertThat(source.get(event, null, null)).isEqualTo("app");
    }

    @Test
    void fromSpanReturnsNullWhenSpanMissing() {
      FieldSource<String> source = FieldAggregation.fromSpan(Span::getAppName);
      assertThat(source.get(new RumEvent(), null, null)).isNull();
    }

    @Test
    void fromAttributeReadsAndTrims() {
      FieldSource<String> source = FieldAggregation.fromAttribute("user.id");
      assertThat(source.get(new RumEvent(), null, Map.of("user.id", "  u1  "))).isEqualTo("u1");
    }

    @Test
    void fromAttributeReturnsNullWhenMissingOrBlank() {
      FieldSource<String> source = FieldAggregation.fromAttribute("user.id");
      assertThat(source.get(new RumEvent(), null, null)).isNull();
      assertThat(source.get(new RumEvent(), null, Map.of("user.id", "   "))).isNull();
    }
  }

  @Test
  void mergeAllCopiesOnlyMissingFieldsWithoutReadingEventSources() {
    Holder left = new Holder();
    left.lo = 42L;
    Holder right = new Holder();
    right.s = "stored";
    right.lo = 99L;
    right.nonNeg = 0L;
    List<FieldRule<Holder>> rules =
        List.of(
            FieldAggregation.firstNonEmpty(
                (event, resource, attributes) -> {
                  throw new AssertionError("窗口合并不应重新读取事件");
                },
                Holder::getS,
                Holder::setS),
            FieldAggregation.firstNonNullBoxed(constantLong(1L), Holder::getLo, Holder::setLo),
            FieldAggregation.firstNonNegativeLong(
                constantLong(2L), Holder::getNonNeg, Holder::setNonNeg));

    FieldAggregation.mergeAll(rules, left, right);

    assertThat(left.s).isEqualTo("stored");
    assertThat(left.lo).isEqualTo(42L);
    assertThat(left.nonNeg).isZero();
    assertThat(right.lo).isEqualTo(99L);
  }

  @Nested
  class ApplyAllTest {

    @Test
    void appliesRulesInOrder() {
      Holder h = new Holder();
      List<FieldRule<Holder>> rules =
          List.of(
              FieldAggregation.firstNonEmpty(constantString("first"), Holder::getS, Holder::setS),
              FieldAggregation.firstNonNullBoxed(constantLong(100L), Holder::getLo, Holder::setLo));
      FieldAggregation.applyAll(rules, h, null, null, null);
      assertThat(h.s).isEqualTo("first");
      assertThat(h.lo).isEqualTo(100L);
    }

    @Test
    void noRulesIsNoop() {
      Holder h = new Holder();
      FieldAggregation.applyAll(List.of(), h, null, null, null);
      assertThat(h.s).isNull();
      assertThat(h.lo).isNull();
    }
  }
}
