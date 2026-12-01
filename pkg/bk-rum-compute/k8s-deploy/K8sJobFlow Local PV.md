# 本地 PV 非 HA 部署

本方案用单节点本地 PV 保存 Checkpoint 和 Savepoint，使用 RocksDB 作为 TaskManager 的运行时状态后端。只有一个 JobManager；节点故障时，其他节点无法访问本地卷，因此不提供自动故障切换。

## 本地卷准备

在目标工作节点创建目录，并授予 Flink 运行用户读写权限：

```bash
sudo mkdir -p /data/flink/bk-monitor-datalink-rum-precompute
```

设置实际的 `PV_NODE`、`PV_PATH` 和 `PV_SIZE`。`PV_NODE` 必须是节点 `kubernetes.io/hostname` 值。按操作步骤渲染 PV/PVC YAML 并应用；执行用户需要创建集群级 PV 的权限。

## 操作步骤

手工创建 PV/PVC 并提交作业的完整顺序见[操作步骤中的本地 PV 部分](K8sJobFlow%20Operation%20Steps.md#本地-pv-非-ha)。

Checkpoint 和 Savepoint 目录位于 PVC 挂载点：

```text
file:///opt/flink/state/checkpoints/bk-monitor-datalink-rum-precompute-local
file:///opt/flink/state/savepoints/bk-monitor-datalink-rum-precompute-local
```

节点故障后需恢复节点或创建并绑定可访问原数据的新卷，再从已有 Savepoint 恢复。若改用共享 RWX PVC，可选择[共享 PV HA 方案](K8sJobFlow%20HA%20PV.md)。
