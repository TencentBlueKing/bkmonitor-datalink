# Kubernetes Application 模式提交 Flink 任务

默认使用 RocksDB 和 Pod `emptyDir` 临时存储，不创建 PV。JobManager 使用单副本、无 HA；Pod 被重建后临时状态丢失，不能依靠本地 Checkpoint 恢复。

部署操作按 [YAML 操作步骤](K8sJobFlow%20Operation%20Steps.md) 执行，使用 `kubectl apply -f` 应用渲染后的 YAML，不依赖特定集群地址或节点名。

| 方案 | HA | 状态后端 | Checkpoint 存储 |
| --- | --- | --- | --- |
| Pod 临时存储（默认） | 否 | RocksDB | Pod `emptyDir` |
| 共享 PV | 是 | RocksDB | RWX PVC |
| HDFS | 是 | RocksDB | HDFS |
| 腾讯云 COS | 是 | RocksDB | COS |
| 本地 PV | 否 | RocksDB | 单节点 PV |

## 通用准备

在项目根目录准备作业参数文件，并设置镜像地址：

```bash
cp /path/to/task.json k8s-deploy/delivery/config/task.json
```

将操作步骤中的 `APP_IMAGE` 和 `FLINK_IMAGE` 替换成可由集群拉取的镜像地址。`task.json` 格式见[扁平 JSON 配置](../docs/overview/source_compile.md#配置文件)；部署时会将其写入 ConfigMap，限制 ConfigMap 的读取权限。

各方案的存储准备、权限和部署步骤见独立文档：

- [HA：RocksDB + 共享 PV](K8sJobFlow%20HA%20PV.md)
- [HDFS HA](K8sJobFlow%20HDFS.md)
- [腾讯云 COS HA](K8sJobFlow%20COS.md)
- [本地 PV 非 HA](K8sJobFlow%20Local%20PV.md)

设置 `task.json` 的 `checkpoint.storage.path` 会覆盖方案默认的 Checkpoint 目录；默认临时存储模式下应保持未设置。切换前先完成 Savepoint；旧集群 REST Service 仍存在时不要重复提交。

应用镜像构建见[镜像构建](Build%20Image.md)。默认资源位于 `blueking` namespace，名称使用 `bk-monitor-datalink-` 前缀。
