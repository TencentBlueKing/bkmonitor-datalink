// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.
package com.tencent.bk.bkmonitor.rum.utils;

import java.time.Instant;
import java.time.ZoneOffset;

/**
 * 处理时间算术与日期格式化的共享工具。
 *
 * <p>所有方法均为无状态静态调用，专供算子内做 timer 调度与日志时间转换。
 */
public final class TimeUtils {

  /** 毫秒转微秒的乘法因子。 */
  public static final long MS_TO_US = 1_000L;

  /** 微秒转毫秒的除法因子。 */
  public static final long US_TO_MS = 1_000L;

  /** 纳秒转微秒的除法因子。 */
  public static final long NANO_TO_US = 1_000L;

  /** 秒转毫秒的乘法因子。 */
  public static final long SECOND_TO_MS = 1_000L;

  /** 分钟转毫秒的乘法因子。 */
  public static final long MINUTE_TO_MS = 60L * SECOND_TO_MS;

  /** 小时转毫秒的乘法因子，供 dedup TTL buffer 等大跨度时间换算共用。 */
  public static final long HOUR_TO_MS = 60L * MINUTE_TO_MS;

  /** 秒转微秒的乘法因子。 */
  public static final long SECOND_TO_US = SECOND_TO_MS * MS_TO_US;

  /** 4 位年份上限（9999-12-31T23:59:59.999999Z，微秒），避免 yyyyMMdd 格式化抛出 DateTimeException。 */
  public static final long MAX_VALID_EPOCH_US = 253_402_300_799_999_999L;

  private TimeUtils() {}

  /**
   * 将不同量级的正时间戳（秒 / 毫秒 / 微秒 / 纳秒）统一归一化为微秒。
   * 非正值或换算后超出 4 位年份范围的值返回 {@code 0L}。
   */
  public static long normalizeEpochMicros(long rawValue) {
    if (rawValue <= 0L) {
      return 0L;
    }
    long micros;
    if (rawValue < 100_000_000_000L) {
      micros = rawValue * SECOND_TO_US;
    } else if (rawValue < 100_000_000_000_000L) {
      micros = rawValue * MS_TO_US;
    } else if (rawValue < 100_000_000_000_000_000L) {
      micros = rawValue;
    } else {
      micros = rawValue / NANO_TO_US;
    }
    return micros > 0L && micros <= MAX_VALID_EPOCH_US ? micros : 0L;
  }

  /** 饱和毫秒转微秒，避免 long 乘法溢出。 */
  public static long millisecondsToMicros(long value) {
    if (value <= 0L) {
      return 0L;
    }
    return value > Long.MAX_VALUE / MS_TO_US ? Long.MAX_VALUE : value * MS_TO_US;
  }

  /** 饱和浮点毫秒转微秒。 */
  public static long millisecondsToMicros(double value) {
    if (!Double.isFinite(value) || value <= 0D) {
      return 0L;
    }
    double micros = value * MS_TO_US;
    return micros >= Long.MAX_VALUE ? Long.MAX_VALUE : Math.round(micros);
  }

  /** 微秒 epoch 转 UTC 日期字符串（yyyy-MM-dd），用于 ES 日索引与按天筛选。 */
  public static String toUtcDate(long timestampUs) {
    long clampedUs = Math.min(Math.max(0L, timestampUs), MAX_VALID_EPOCH_US);
    return Instant.ofEpochMilli(Math.floorDiv(clampedUs, US_TO_MS))
        .atZone(ZoneOffset.UTC)
        .toLocalDate()
        .toString();
  }
}
