# 集成测试

项目通过 Maven Failsafe（`integration-tests` profile）运行需要 Docker 环境的集成测试，包含两类测试：

- [RumJobRecoveryIT](../../src/test/java/com/tencent/bk/bkmonitor/rum/integration/RumJobRecoveryIT.java)：使用 Kafka、Elasticsearch 和 Flink MiniCluster，执行 `RumJobTopology.build` 生成的拓扑，验证故障恢复与端到端预计算结果。
- [MetricCorrectionIT](../../src/test/java/com/tencent/bk/bkmonitor/rum/sink/victoriametrics/MetricCorrectionIT.java)：使用独立 VictoriaMetrics v1.110.0 容器，验证 `VictoriaMetricsSink` 的 Remote Write 写入与 `sum_over_time` 查询在重写/重放场景下的行为。

## 运行

需要 JDK 21 toolchain、Maven 和可访问的 Docker daemon：

```bash
mvn -Pintegration-tests verify
```

普通 `mvn test` 不运行该测试。启用 profile 后，Docker 不可用会导致失败。测试结果位于 `target/failsafe-reports/`。

## `RumJobRecoveryIT` 覆盖范围

测试比较无故障执行与 TaskManager 故障恢复后的结果，检查：

- 两个租户使用相同 Session/View ID 时的状态和文档隔离。
- 已存在的活动窗口在 Checkpoint 恢复后保持同一 `window_id`；checkpoint 之后的 Kafka 记录会重放一次。
- `window_id`、ES `_id` 和索引日期。
- Session/View 业务字段及缺身份 Session 事件的 Kafka 审计投递。
- Session Window 每分钟有变化时输出快照，15 分钟空闲后输出关闭快照。
- 仓库中的两份 Elasticsearch 模板能被测试实例接受。

场景限定为同一版本、窗口仍活跃时恢复。它未覆盖 checkpoint 后新建窗口、长时间停机、JobManager HA、旧版 Savepoint 迁移和 ES 乱序写入保护。

升级要求见 [恢复与升级](architecture.md#恢复与升级)，测试实现见 [RumJobRecoveryIT](../../src/test/java/com/tencent/bk/bkmonitor/rum/integration/RumJobRecoveryIT.java)。
