# 构建与运行

## 环境

- Maven。
- JDK 21 toolchain；编译目标为 Java 11。
- 运行时使用 Flink 2.2.1、Kafka、Elasticsearch 7.x，以及 Prometheus Remote Write 接收端（如 VictoriaMetrics 或 bk-collector，`sink.type=es` 时使用）。
- Docker 用于本地依赖和集成测试。

在 `~/.m2/toolchains.xml` 中配置本机 JDK 21 路径：

```xml
<toolchains>
  <toolchain>
    <type>jdk</type>
    <provides><version>21</version></provides>
    <configuration><jdkHome>/path/to/jdk-21</jdkHome></configuration>
  </toolchain>
</toolchains>
```

## 构建和测试

在项目根目录执行：

```bash
mvn test
mvn package
```

产物为 `target/rum-compute-1.0.jar`，Flink 核心依赖由运行集群提供。需要 Docker 的测试见 [集成测试](integration-tests.md)。

## 本地依赖与提交

仓库提供的 Compose 配置包含 Kafka、Elasticsearch、VictoriaMetrics，以及 topic 和索引模板初始化任务：

```bash
docker compose up -d
```

使用本地 Flink 2.2.1 集群提交：

```bash
flink run \
  -c com.tencent.bk.bkmonitor.rum.RumPrecomputeJob \
  target/rum-compute-1.0.jar \
  --kafka.bootstrap.servers localhost:29092 \
  --kafka.topic rum-events \
  --kafka.startup.mode earliest \
  --sink.type stdout \
  --late.sink.type stdout
```

`stdout` 模式可直接查看快照、指标和审计事件。切换到 `sink.type=es` 后，快照写入 `sink.es.hosts`，指标发送到 `sink.vm.url`。容器部署时使用 Flink 容器可访问的地址。

## 配置文件

`--config <path>` 读取扁平 JSON 对象，所有值必须是字符串；同名命令行参数覆盖文件值。文件扩展名不影响解析（如历史 `submit.ini` 同样按 JSON 读取）。仓库根目录已提供适配本地 `docker-compose.yml` 的 [local-config.json](../../local-config.json)：

```json
{
  "job.name": "rum-compute",
  "kafka.bootstrap.servers": "localhost:29092",
  "kafka.topic": "rum-events",
  "kafka.startup.mode": "earliest",
  "sink.type": "es",
  "sink.es.hosts": "http://localhost:9200",
  "sink.vm.url": "http://localhost:8428/api/v1/write",
  "late.sink.type": "kafka"
}
```

保存配置后，以 `--config /absolute/path/local-config.json` 提交。执行 `main` 的进程必须能读取该文件。通过 Web UI 或 REST 提交时，文件应在 JobManager 上可读。含凭据的配置不要提交到仓库。

示例需要 Remote Write 接收端和审计主题 `rum-events-late`。参数默认值及约束见[参数说明](parameters.md)，集群停止与恢复见[部署](operation.md)。
