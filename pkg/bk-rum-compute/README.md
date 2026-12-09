# rum-compute

`rum-compute` 是[蓝鲸监控](https://github.com/TencentBlueKing/bk-monitor)的 Flink 作业。从 Kafka 读取浏览器事件，生成访问快照和分钟指标。

|输出|聚合粒度|存储|
|---|---|---|
|Session 快照|每个会话窗口的页面数、请求数和错误数等|Elasticsearch|
|View 快照|每个页面窗口的动作、资源和性能数据|Elasticsearch|
|分钟指标|按标签统计 PV、UV、访问结果、错误、页面体验、API 和静态资源|VictoriaMetrics|

## 构建

需要 Maven 和 JDK 21 toolchain，配置方式见 [构建与运行](docs/overview/source_compile.md)。项目使用 Flink 2.2.1，编译目标为 Java 11。

```bash
mvn clean package
```

产物为 `target/rum-compute-1.0.jar`。

## 运行

示例通过 Flink CLI 提交。先准备 Kafka、Elasticsearch 和 Remote Write 接收端，按需设置环境变量 `BK_TOKEN`。

```bash
flink run \
  -c com.tencent.bk.bkmonitor.rum.RumPrecomputeJob \
  target/rum-compute-1.0.jar \
  --kafka.bootstrap.servers localhost:29092 \
  --kafka.topic rum-events \
  --kafka.startup.mode earliest \
  --sink.type es \
  --sink.es.hosts http://localhost:9200 \
  --sink.vm.url http://localhost:4318/prometheus/write \
  --sink.vm.token "${BK_TOKEN}" \
  --sink.vm.result-table-id 2_rum_metrics
```

默认还会向 `rum-events-late` 写入 Session 审计事件，需提前创建该 topic。完整配置和本地环境准备见 [构建与运行](docs/overview/source_compile.md)，集群提交方式见 [部署](docs/overview/operation.md)。

升级旧作业前需查看 [状态与索引升级说明](docs/overview/architecture.md#恢复与升级)。旧租户 key 或缺少 `window_id` 的状态不能直接恢复。

## 文档

- [文档目录](docs/README.md)
- [参数说明](docs/overview/parameters.md)
- [数据流与状态](docs/overview/architecture.md)
- [Flink SQL 指标扩展](docs/development.md)与[指标口径](docs/Precalculate-metrics.md)
- [预计算字段](docs/Precalculate-index-fields.md)与[索引命名](docs/index-naming.md)
- [贡献指南](CONTRIBUTING.md)

## 许可

[MIT License](LICENSE)。
