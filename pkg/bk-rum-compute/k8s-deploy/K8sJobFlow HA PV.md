# 可选 HA：RocksDB + 共享 PV

本方案使用 RocksDB 保存 TaskManager 的运行时状态；RocksDB 工作数据位于 TaskManager 本地，Flink Checkpoint、Savepoint 和 Kubernetes HA 元数据保存在共享 PV 上的文件系统目录。

## 存储准备

部署流程会在 `blueking` 命名空间创建 `bk-monitor-datalink-rum-precompute-ha-state` PVC，请求 `100Gi`、`ReadWriteMany`，并等待其绑定 PV。集群默认 StorageClass 必须支持持久化 RWX 卷，且所有 JobManager、TaskManager 均能读写挂载目录。若集群没有合适的默认 StorageClass，请先配置支持 RWX 的存储，或在 `delivery/manifests/ha-pv.yaml` 中指定 StorageClass。

不要将此方案绑定到单节点本地卷：HA JobManager 发生节点故障后，接管节点也必须能访问原有 checkpoint 和 HA 元数据。

## 操作步骤

按[YAML 操作步骤中的共享 RWX PV 部分](K8sJobFlow%20Operation%20Steps.md#ha共享-rwx-pv可选)创建 PVC，再按[提交步骤](K8sJobFlow%20Operation%20Steps.md#3-创建-pod-template-configmap)渲染 Pod Template 和 Job YAML 并通过 `kubectl apply -f` 部署。

Checkpoint、Savepoint 和 HA 元数据目录分别为：

```text
file:///opt/flink/state/checkpoints/bk-monitor-datalink-rum-precompute-ha
file:///opt/flink/state/savepoints/bk-monitor-datalink-rum-precompute-ha
file:///opt/flink/state/ha/bk-monitor-datalink-rum-precompute-ha
```

PV 挂载到 `/opt/flink/state`，JobManager 和 TaskManager 共用同一 PVC。`task.json` 未设置 `checkpoint.storage.path` 时，作业使用上述 Checkpoint 目录。

部署后检查 PVC 已绑定，并确认两个 JobManager 和 TaskManager 均挂载该卷：

```bash
kubectl -n blueking get pvc bk-monitor-datalink-rum-precompute-ha-state
kubectl -n blueking get pods
```
