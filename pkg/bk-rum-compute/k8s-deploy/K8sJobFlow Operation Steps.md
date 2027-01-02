# Kubernetes Application 模式操作步骤

本文通过 YAML 文件手工部署，不调用快捷脚本。以下命令从项目根目录执行，并在同一个 Bash 会话中顺序运行。默认使用 Pod 临时存储；其他存储模式按需选择。

## 1. 准备配置与环境

构建并推送应用镜像和 Flink 运行镜像，步骤见[镜像构建](Build%20Image.md)。准备作业参数：

```bash
cp /path/to/task.json k8s-deploy/delivery/config/task.json
```

设置可由目标集群拉取的镜像地址；下方命令中的 `APP_IMAGE` 和 `FLINK_IMAGE` 需要替换为实际值：

```bash
APP_IMAGE=registry.example.com/team/bk-monitor-datalink:replace-me
FLINK_IMAGE=registry.example.com/team/flink-hadoop:replace-me
```

本方案默认部署到 `blueking` 命名空间，应用资源统一使用 `bk-monitor-datalink-` 前缀。

在 Bash 会话中准备临时目录：

```bash
set -euo pipefail
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT
```

先应用命名空间和 RBAC，再检查目标命名空间中是否已有 RUM Flink 服务：

```bash
kubectl apply -f k8s-deploy/delivery/manifests/common.yaml
kubectl -n blueking get service -o name | grep '^service/bk-monitor-datalink-rum-precompute-' || true
```

若 `blueking` 中已有对应 Flink REST Service，先停止旧作业并处理状态，再继续部署。

将启动参数文件放入 ConfigMap：

```bash
kubectl -n blueking create configmap bk-monitor-datalink-rum-precompute-config \
  --from-file=task.json=k8s-deploy/delivery/config/task.json \
  --dry-run=client -o yaml > "$WORK_DIR/task-config.yaml"
kubectl apply -f "$WORK_DIR/task-config.yaml"
```

## 2. 选择一种存储方案

每个方案都设置 Pod Template 和作业模板参数，并执行对应的存储准备命令。

### 默认：Pod 临时存储

该模式使用 RocksDB、单 JobManager 和 Pod `emptyDir`，不创建 PV。Checkpoint/Savepoint 文件只在 Pod 生命周期内存在；Pod 被删除或重新创建后，临时状态丢失，不能用于恢复。`task.json` 不要设置 `checkpoint.storage.path`。

```bash
MODE=ephemeral
POD_TEMPLATE_DIR=k8s-deploy/delivery/templates/ephemeral
POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ephemeral
JOB_TEMPLATE=k8s-deploy/delivery/jobs/ephemeral.yaml.template
JOB_PREFIX=bk-monitor-datalink-ephemeral
```

### HA：共享 RWX PV（可选）

先确认所选 StorageClass 支持持久化 RWX，再创建 PVC 并等待绑定：

```bash
MODE=ha-pv
POD_TEMPLATE_DIR=k8s-deploy/delivery/templates/ha-pv
POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ha
JOB_TEMPLATE=k8s-deploy/delivery/jobs/ha.yaml.template
JOB_PREFIX=bk-monitor-datalink-ha
HA_STORAGE_DIR=file:///opt/flink/state/ha/bk-monitor-datalink-rum-precompute-ha
CHECKPOINT_DIR=file:///opt/flink/state/checkpoints/bk-monitor-datalink-rum-precompute-ha
SAVEPOINT_DIR=file:///opt/flink/state/savepoints/bk-monitor-datalink-rum-precompute-ha

kubectl apply -f k8s-deploy/delivery/manifests/ha-pv.yaml
kubectl -n blueking wait --for=jsonpath='{.status.phase}'=Bound \
  pvc/bk-monitor-datalink-rum-precompute-ha-state --timeout=120s
```

PVC 请求 `100Gi`、`ReadWriteMany`。JobManager、TaskManager 共用挂载到 `/opt/flink/state` 的卷。

### HDFS HA

先按 [HDFS HA 配置](K8sJobFlow%20HDFS.md)填写 HDFS 地址和 XML 客户端配置，再创建客户端 ConfigMap：

```bash
MODE=hdfs
HDFS_URI=hdfs://nameservice
HDFS_PREFIX=/flink
POD_TEMPLATE_DIR=k8s-deploy/delivery/templates/ha
POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ha
JOB_TEMPLATE=k8s-deploy/delivery/jobs/ha.yaml.template
JOB_PREFIX=bk-monitor-datalink-ha
HDFS_PREFIX="${HDFS_PREFIX%/}"
HA_STORAGE_DIR="${HDFS_URI%/}${HDFS_PREFIX}/ha/bk-monitor-datalink-rum-precompute-ha"
CHECKPOINT_DIR="${HDFS_URI%/}${HDFS_PREFIX}/checkpoints/bk-monitor-datalink-rum-precompute-ha"
SAVEPOINT_DIR="${HDFS_URI%/}${HDFS_PREFIX}/savepoints/bk-monitor-datalink-rum-precompute-ha"

kubectl -n blueking create configmap bk-monitor-datalink-rum-precompute-storage-client \
  --from-file=core-site.xml=k8s-deploy/delivery/config/hdfs/core-site.xml \
  --from-file=hdfs-site.xml=k8s-deploy/delivery/config/hdfs/hdfs-site.xml \
  --dry-run=client -o yaml > "$WORK_DIR/storage-client.yaml"
kubectl apply -f "$WORK_DIR/storage-client.yaml"
```

### 腾讯云 COS HA

先按 [COS HA 配置](K8sJobFlow%20COS.md)填写 bucket、地域和 `cos.env` 凭据，再渲染客户端配置并创建 ConfigMap：

```bash
MODE=cos
COS_REGION=replace-with-region
COS_BUCKET=bucketname-1250000000
POD_TEMPLATE_DIR=k8s-deploy/delivery/templates/ha
POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ha
JOB_TEMPLATE=k8s-deploy/delivery/jobs/ha.yaml.template
JOB_PREFIX=bk-monitor-datalink-ha
HA_STORAGE_DIR="cosn://${COS_BUCKET}/flink/ha/bk-monitor-datalink-rum-precompute-ha"
CHECKPOINT_DIR="cosn://${COS_BUCKET}/flink/checkpoints/bk-monitor-datalink-rum-precompute-ha"
SAVEPOINT_DIR="cosn://${COS_BUCKET}/flink/savepoints/bk-monitor-datalink-rum-precompute-ha"

sed "s|@@COS_REGION@@|${COS_REGION}|g" \
  k8s-deploy/delivery/config/cos/core-site.xml.template \
  > "$WORK_DIR/core-site.xml"
kubectl -n blueking create configmap bk-monitor-datalink-rum-precompute-storage-client \
  --from-file=core-site.xml="$WORK_DIR/core-site.xml" \
  --dry-run=client -o yaml > "$WORK_DIR/storage-client.yaml"
kubectl apply -f "$WORK_DIR/storage-client.yaml"
kubectl -n blueking create configmap bk-monitor-datalink-rum-precompute-cos-credentials \
  --from-env-file=k8s-deploy/delivery/config/cos.env \
  --dry-run=client -o yaml > "$WORK_DIR/cos-credentials.yaml"
kubectl apply -f "$WORK_DIR/cos-credentials.yaml"
```

### 本地 PV 非 HA

先按[本地 PV 配置](K8sJobFlow%20Local%20PV.md)创建节点目录并填写 `PV_NODE`、`PV_PATH`、`PV_SIZE`，然后创建 PV/PVC：

```bash
MODE=local-pv
PV_NODE=replace-with-node-hostname
PV_PATH=/data/flink/bk-monitor-datalink-rum-precompute
PV_SIZE=100Gi
POD_TEMPLATE_DIR=k8s-deploy/delivery/templates/local-pv
POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-local
JOB_TEMPLATE=k8s-deploy/delivery/jobs/local-pv.yaml.template
JOB_PREFIX=bk-monitor-datalink-local

sed \
  -e "s|@@PV_NODE@@|${PV_NODE}|g" \
  -e "s|@@PV_PATH@@|${PV_PATH}|g" \
  -e "s|@@PV_SIZE@@|${PV_SIZE}|g" \
  k8s-deploy/delivery/manifests/local-pv.yaml.template \
  > "$WORK_DIR/local-pv.yaml"
kubectl apply -f "$WORK_DIR/local-pv.yaml"
kubectl -n blueking wait --for=jsonpath='{.status.phase}'=Bound \
  pvc/bk-monitor-datalink-rum-precompute-state --timeout=120s
```

## 3. 创建 Pod Template ConfigMap

所选 JobManager Pod Template 中的 `@@APP_IMAGE@@` 需要替换成应用镜像。TaskManager Template 不需要替换：

```bash
sed "s|@@APP_IMAGE@@|${APP_IMAGE}|g" \
  "$POD_TEMPLATE_DIR/jobmanager-pod-template.yaml.template" \
  > "$WORK_DIR/jobmanager-pod-template.yaml"
kubectl -n blueking create configmap "$POD_TEMPLATE_NAME" \
  --from-file=jobmanager-pod-template.yaml="$WORK_DIR/jobmanager-pod-template.yaml" \
  --from-file=taskmanager-pod-template.yaml="$POD_TEMPLATE_DIR/taskmanager-pod-template.yaml" \
  --dry-run=client -o yaml > "$WORK_DIR/pod-template-config.yaml"
kubectl apply -f "$WORK_DIR/pod-template-config.yaml"
```

## 4. 渲染并提交 Flink Job

Job YAML 会按所选存储方案配置目录。临时存储模式不接受 Savepoint 恢复；其他模式恢复时，确保 URI 的 scheme 与所选方案相同。

```bash
SUBMIT_JOB="${JOB_PREFIX}-$(date +%Y%m%d%H%M%S)-$$"
sed \
  -e "s|@@APP_IMAGE@@|${APP_IMAGE}|g" \
  -e "s|@@FLINK_IMAGE@@|${FLINK_IMAGE}|g" \
  -e "s|@@HA_STORAGE_DIR@@|${HA_STORAGE_DIR:-}|g" \
  -e "s|@@CHECKPOINT_DIR@@|${CHECKPOINT_DIR:-}|g" \
  -e "s|@@SAVEPOINT_DIR@@|${SAVEPOINT_DIR:-}|g" \
  -e "s|@@RESTORE_URI@@|${RESTORE_URI:-}|g" \
  -e "s|@@SUBMIT_JOB@@|${SUBMIT_JOB}|g" \
  "$JOB_TEMPLATE" > "$WORK_DIR/job.yaml"
kubectl apply -f "$WORK_DIR/job.yaml"
kubectl -n blueking logs -f "job/${SUBMIT_JOB}" -c flink-start \
  --pod-running-timeout=10m
```

## 5. 检查运行状态

确认提交 Job 已完成、JobManager 和 TaskManager 正常运行。临时存储模式的 Checkpoint 只在当前 Pod 生命周期内有效：

```bash
kubectl -n blueking get jobs,pods,services,pvc -o name | grep 'bk-monitor-datalink-' || true
kubectl -n blueking port-forward svc/bk-monitor-datalink-rum-precompute-ephemeral-rest 8081:8081
```

本地访问 `http://localhost:8081`。HA PV、HDFS、COS 和本地 PV 模式的 REST Service 名称由对应 Flink cluster ID 生成。

