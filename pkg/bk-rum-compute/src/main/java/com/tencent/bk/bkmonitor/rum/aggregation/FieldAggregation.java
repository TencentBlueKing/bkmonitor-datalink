// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.aggregation;

import com.tencent.bk.bkmonitor.rum.model.Resource;
import com.tencent.bk.bkmonitor.rum.model.RumEvent;
import com.tencent.bk.bkmonitor.rum.model.Span;
import java.util.List;
import java.util.Map;
import java.util.function.Function;
import javax.annotation.Nullable;

/**
 * 把分散在累加器 / Process 函数中的「字段规则」收敛成可复用的原子规则。
 *
 * <p>每条事件到来时,累加器按声明顺序遍历 {@link FieldRule} 列表,每条规则把 RumEvent 中的候选值
 * 投影到目标字段。所有规则按 O(1) 设计,调用时机与频次与抽象前一致(每条事件一次),不改变
 * timer / State TTL / emit 节奏 / 事件时间字段语义。
 *
 * <p>典型用法：
 * <pre>{@code
 * private static final List<FieldAggregation.FieldRule<MyDoc>> FIELD_RULES = List.of(
 *     FieldAggregation.firstNonEmpty(
 *         FieldAggregation.fromAttribute("view.phase"),
 *         MyDoc::getPhase, MyDoc::setPhase),
 *     FieldAggregation.firstNonNegativeLong(
 *         (event, resource, attributes) ->
 *             SpanAttributes.getAttributeLong(attributes, "view.loading_time"),
 *         MyDoc::getViewLoadingTime, MyDoc::setViewLoadingTime)
 * );
 *
 * public void add(RumEvent event) {
 *     Map<String, Object> attributes = attributesOf(event);
 *     Resource resource = resourceOf(event);
 *     FieldAggregation.applyAll(FIELD_RULES, this, event, resource, attributes);
 * }
 *
 * public void merge(MyDoc other) {
 *     FieldAggregation.mergeAll(FIELD_RULES, this, other);
 * }
 * }</pre>
 */
public final class FieldAggregation {

  private FieldAggregation() {}

  /** target 上的字段读取。 */
  @FunctionalInterface
  public interface Getter<T, V> {
    V get(T target);
  }

  /** target 上的字段写入。 */
  @FunctionalInterface
  public interface Setter<T, V> {
    void set(T target, V value);
  }

  /** 字段候选值来源。一次事件处理会复用已提取的嵌套对象。 */
  @FunctionalInterface
  public interface FieldSource<V> {
    V get(
        RumEvent event,
        @Nullable Resource resource,
        @Nullable Map<String, Object> attributes);
  }

  /** 来源：{@code resource} 上的字段；resource 缺失时候选值为 null。消除规则区重复的三元防御。 */
  public static <V> FieldSource<V> fromResource(Function<Resource, V> getter) {
    return (event, resource, attributes) -> resource == null ? null : getter.apply(resource);
  }

  /** 来源：{@code event.getSpan()} 上的字段；span 缺失时候选值为 null。 */
  public static <V> FieldSource<V> fromSpan(Function<Span, V> getter) {
    return (event, resource, attributes) -> {
      Span span = event.getSpan();
      return span == null ? null : getter.apply(span);
    };
  }

  /** 来源：span attributes 上的字符串属性；key 缺失时候选值为 null，值会 trim（与原提取语义一致）。 */
  public static FieldSource<String> fromAttribute(String key) {
    return (event, resource, attributes) ->
        attributes == null ? null : attributeText(attributes, key);
  }

  /** 同一事件中优先取主属性，缺失或空白时读取兼容字段。 */
  public static FieldSource<String> fromAttribute(String key, String fallbackKey) {
    return (event, resource, attributes) -> {
      if (attributes == null) {
        return null;
      }
      String value = attributeText(attributes, key);
      return value != null ? value : attributeText(attributes, fallbackKey);
    };
  }

  @Nullable
  private static String attributeText(Map<String, Object> attributes, String key) {
    Object value = attributes.get(key);
    if (value == null) {
      return null;
    }
    String text = String.valueOf(value).trim();
    return text.isEmpty() ? null : text;
  }

  /** 同一字段的事件更新与窗口合并策略。两种操作都只写入 target。 */
  public interface FieldRule<T> {
    /** 从只读事件提取候选值。 */
    void apply(
        T target,
        RumEvent event,
        @Nullable Resource resource,
        @Nullable Map<String, Object> attributes);

    /** 将右侧窗口的已聚合值合入左侧窗口，不重新解析事件。 */
    void merge(T target, T source);
  }

  private abstract static class FirstValueRule<T, V> implements FieldRule<T> {
    private final Getter<T, V> getter;
    private final Setter<T, V> setter;

    FirstValueRule(Getter<T, V> getter, Setter<T, V> setter) {
      this.getter = getter;
      this.setter = setter;
    }

    @Override
    public void merge(T target, T source) {
      // 已聚合的空字符串和 0 都是存量值，只有 null 表示缺失。
      if (getter.get(target) != null) {
        return;
      }
      V value = getter.get(source);
      if (value != null) {
        setter.set(target, value);
      }
    }
  }

  /**
   * 字符串字段「首次非空保留」。
   *
   * <p>candidate 为 null 或 trim 后为空时不写;target 当前值非空时也不写(保留首次有效样本)。
   * target 已有值时不会再计算 candidate，避免重复解析输入。candidate 不做 trim,以便与 {@code
   * SpanAttributes.getAttributeStringTrimmed} 等已 trim 过的候选值组合时保留调用方的语义。
   */
  public static <T> FieldRule<T> firstNonEmpty(
      FieldSource<String> source, Getter<T, String> getter, Setter<T, String> setter) {
    return firstNonEmpty(source, getter, setter, setter);
  }

  /** 展示字段仅在首次接收事件时截断，合并窗口时用原始 setter 复制存储值。 */
  public static <T> FieldRule<T> firstNonEmpty(
      FieldSource<String> source,
      Getter<T, String> getter,
      Setter<T, String> setter,
      Setter<T, String> eventSetter) {
    return new FirstValueRule<>(getter, setter) {
      @Override
      public void apply(
          T target,
          RumEvent event,
          @Nullable Resource resource,
          @Nullable Map<String, Object> attributes) {
        String current = getter.get(target);
        if (current != null && !current.isEmpty()) {
          return;
        }
        String candidate = source.get(event, resource, attributes);
        if (candidate == null || candidate.trim().isEmpty()) {
          return;
        }
        eventSetter.set(target, candidate);
      }
    };
  }

  /**
   * 任意包装类型字段「首次非 null 保留」。
   *
   * <p>candidate 为 null 不写;candidate 非 null 且 target 当前为 null 时写入。target 已有值时不会再计算
   * candidate。适合版本号、bkBizId(Integer)、traceId(String 之外的)等纯标识类字段。
   */
  public static <T, V> FieldRule<T> firstNonNullBoxed(
      FieldSource<V> source, Getter<T, V> getter, Setter<T, V> setter) {
    return new FirstValueRule<>(getter, setter) {
      @Override
      public void apply(
          T target,
          RumEvent event,
          @Nullable Resource resource,
          @Nullable Map<String, Object> attributes) {
        if (getter.get(target) != null) {
          return;
        }
        V candidate = source.get(event, resource, attributes);
        if (candidate == null) {
          return;
        }
        setter.set(target, candidate);
      }
    };
  }

  /**
   * 包装 Long 字段「首次非负保留」。
   *
   * <p>candidate 为 null 或小于 0 时不写;candidate {@code >= 0} 且 target 当前为 null 时写入。target
   * 已有值时不会再计算 candidate。适合 loading_time 等保留首次有效值的耗时字段。
   */
  public static <T> FieldRule<T> firstNonNegativeLong(
      FieldSource<Long> source, Getter<T, Long> getter, Setter<T, Long> setter) {
    return firstNonNullBoxed(
        (event, resource, attributes) -> {
          Long candidate = source.get(event, resource, attributes);
          return candidate == null || candidate < 0L ? null : candidate;
        },
        getter,
        setter);
  }

  /**
   * 按声明顺序对 target 批量应用规则列表。每条规则共享当前事件的嵌套对象引用。
   */
  public static <T> void applyAll(
      List<FieldRule<T>> rules,
      T target,
      RumEvent event,
      @Nullable Resource resource,
      @Nullable Map<String, Object> attributes) {
    for (FieldRule<T> rule : rules) {
      rule.apply(target, event, resource, attributes);
    }
  }

  /** 按声明顺序合并两个窗口，source 保持只读。 */
  public static <T> void mergeAll(List<FieldRule<T>> rules, T target, T source) {
    for (FieldRule<T> rule : rules) {
      rule.merge(target, source);
    }
  }
}
