# 部署

## 提交方式

| 场景 | 说明 |
| --- | --- |
| Flink CLI | 见 [构建与运行](source_compile.md) |
| Flink Web UI / REST API | 见 [作业提交](../../k8s-deploy/REST%20API%20Submit.md) |
| Flink Kubernetes Operator | 见 [Operator 手工部署](../../k8s-deploy/Flink%20Kubernetes%20Operator.md) |
| JobFlow 平台 | 见 [JobFlow 接入](../../k8s-deploy/K8sJobFlow%20Submit.md) |

作业入口为 `com.tencent.bk.bkmonitor.rum.RumPrecomputeJob`，产物为 `target/rum-compute-1.0.jar`。

## Kubernetes 配置

Kubernetes Application 模式默认使用 RocksDB 和 Pod `emptyDir` 临时存储，不创建 PV；需要持久化恢复时，可按 [JobFlow 提交方案](../../k8s-deploy/K8sJobFlow%20Submit.md)选择共享 PV、HDFS、COS 或本地 PV。直接部署 Flink 集群时，[flink-standalone.yaml](../../k8s-deploy/flink-standalone.yaml) 和 [flink-default.yaml](../../k8s-deploy/flink-default.yaml) 是独立方案，当前均定义了 PVC。两类部署方式分别按各自 YAML 操作步骤执行。

- `flink-default.yaml` 启用 Kubernetes HA，运行两个 JobManager 和两个 TaskManager；包含 ConfigMap RBAC、JobManager Pod IP 注册和 JobManager PDB。
- `flink-standalone.yaml` 保留单 JobManager 的非 HA 配置。

两份配置均包含：

- 挂载到 `/opt/flink/state` 的 `bk-monitor-datalink-flink-state` PVC，申请 `ReadWriteMany` 和 `100Gi`，需要对应的存储支持。
- Checkpoint 和 Savepoint 文件目录；调度参数由作业的 `checkpoint.*` 控制。
- JobManager Service 和 Ingress。对外访问前需要配置访问控制。

`flink-default.yaml` 的 HA 元数据、Checkpoint 和 Savepoint 都依赖所有 Flink Pod 共享的 RWX PVC；部署前确认 StorageClass 支持 RWX，且 Flink 运行用户可读写挂载目录。JobManager 反亲和性是首选规则，资源不足时两个副本仍可能调度到同一节点。

## 配置与升级

`--config` 指向 JSON 文件。部署到 Kubernetes 时可通过 Secret 挂载，并让执行入口类的进程读取该文件。

集群作业通过 Flink 的管理接口停止。Web UI 提交后的入口进程不会持续等待作业，不能依赖其 JVM 关闭钩子管理作业。

升级前检查 [状态兼容要求](architecture.md#恢复与升级)。兼容版本可通过 Flink 的 Savepoint 恢复参数提交；旧租户 key 或缺少 `window_id` 的状态需冷启动并处理历史数据。

## GC 日志与 OOM 诊断

本项目运行在 **Flink 2.2.1 + JDK 17/21**，Java 8 时代的 `-XX:+PrintGCDetails` / `-XX:+PrintGCDateStamps` 已移除，不可使用。

[flink-default.yaml](../../k8s-deploy/flink-default.yaml) 与 [flink-standalone.yaml](../../k8s-deploy/flink-standalone.yaml) 已在 `env.java.opts.taskmanager` 中默认追加以下诊断参数：

```text
-Xlog:gc*,gc+age=trace:file=/opt/flink/log/gc-tm-%p.log:time,uptime,level,tags:filecount=5,filesize=50m \
-XX:+HeapDumpOnOutOfMemoryError \
-XX:HeapDumpPath=/opt/flink/state \
-XX:+ExitOnOutOfMemoryError
```

- **GC 滚动日志**：写入 `/opt/flink/log/gc-tm-<pid>.log`，最多保留 5 个文件、单文件 50 MiB，可用 GCViewer / GCEasy 分析停顿分布。
- **OOM 堆转储**：发生 `OutOfMemoryError` 时自动将 `java_pid<pid>.hprof` 写入挂载的持久卷 `/opt/flink/state`（Pod 重建后不丢失），写完后立即退出由 Kubernetes 拉起新 Pod；排查完成后请及时清理 `.hprof` 文件，避免占用 PVC 空间。
- **Application Mode 提交**：若通过 `flink run-application` 覆盖配置，请使用 `-Denv.java.opts.taskmanager="..."` 并保留原有 `--add-opens` 与 G1GC 参数（注意不要传已废弃的 `-Denv.java.opts`）。
