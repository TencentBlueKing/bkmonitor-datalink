# Flink Kubernetes Operator 手工部署

本文通过 Operator 的 `FlinkDeployment` Application 模式手工部署 RUM 作业。

| 项目 | 示例配置 |
| --- | --- |
| Flink / Operator | 2.2.1 / 1.14.0 |
| 命名空间 | `blueking` |
| 状态存储 | 共享 RWX PVC，启用 Kubernetes HA、Checkpoint 和 Savepoint |
| Kafka | SASL_SSL / PLAIN |
| Elasticsearch | 账号密码认证 |

**准备工具：** `kubectl`、Helm、Docker、Maven，以及集群可访问的镜像仓库。执行前请根据实际环境替换 YAML 中的示例值；不需要认证时，同步调整 Secret 和 Pod 配置。

> **部署前确认**
>
> Operator 官方兼容列表包含 Flink 2.2；仍需核对集群中的 Operator 版本、CRD 和 Kubernetes 版本。Operator 与现有 JobFlow 是独立方案，不要同时运行消费同一业务数据的两套作业。

## 1. 安装或检查 Operator

### 检查现有 Operator

如果集群已有兼容 Operator，跳过安装，确认其监听 `blueking`，并确认 CRD 中包含 `v2_2`。

### 安装 Operator

若需新装，先由集群管理员按 [cert-manager 官方安装说明](https://cert-manager.io/docs/installation/) 安装 cert-manager，再安装 Operator：

```bash
helm repo add flink-operator-repo https://downloads.apache.org/flink/flink-kubernetes-operator-1.14.0/
helm repo update
helm install flink-kubernetes-operator flink-operator-repo/flink-kubernetes-operator \
  --version 1.14.0 --namespace flink-operator --create-namespace
kubectl -n flink-operator get deployment,pods
kubectl get crd flinkdeployments.flink.apache.org
kubectl explain flinkdeployment.spec.flinkVersion
```

Operator 的 webhook 默认依赖 cert-manager；如采用命名空间范围安装，须确保 Operator 获准监听并管理 `blueking`。参考 [Operator 安装](https://nightlies.apache.org/flink/flink-kubernetes-operator-docs-release-1.14/docs/operations/helm/)和 [RBAC](https://nightlies.apache.org/flink/flink-kubernetes-operator-docs-release-1.14/docs/operations/rbac/)。

## 2. 构建作业运行镜像

### 打包作业

Operator 的 `local:///` JAR 必须位于 Flink 运行镜像中，现有 Alpine 应用镜像不能直接作为 Flink 运行镜像。项目根目录执行：

```bash
mvn clean package
```

### 构建并推送镜像

在项目根目录创建 `Dockerfile.operator`（`FROM` 替换成目标集群可用的 Flink 2.2.1 Java 17 镜像）：

```dockerfile
FROM apache/flink:2.2.1-scala_2.12-java17
COPY target/rum-compute-1.0.jar /opt/flink/usrlib/rum-compute-1.0.jar
```

构建并推送，将镜像地址替换为实际值：

```bash
docker buildx build --platform linux/amd64 --push \
  -f Dockerfile.operator -t registry.example.com/team/rum-flink:replace-me .
```

示例使用 PVC，不需要 HDFS/COS 连接器。如果改用 HDFS 或 COS，可先按[运行镜像构建](Build%20Image.md)构建含对应连接器的镜像，再以它为 `FROM`，并为 JobManager、TaskManager 提供客户端配置和凭据。

## 3. 创建命名空间、权限和持久卷

### 准备资源清单

按目标集群的存储配置修改 `storageClassName`；PVC 必须支持多个节点共享读写，且 Flink 运行用户有读写权限。存储目录属于该 FlinkDeployment，不与其他作业共用。以下文件保存为 `rum-operator-prerequisites.yaml`：

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: blueking
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: bk-rum-flink
  namespace: blueking
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: bk-rum-flink
  namespace: blueking
rules:
  - apiGroups: [""]
    resources: ["pods", "services", "configmaps"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
  - apiGroups: ["apps"]
    resources: ["deployments"]
    verbs: ["get", "list", "watch", "create", "update", "patch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: bk-rum-flink
  namespace: blueking
subjects:
  - kind: ServiceAccount
    name: bk-rum-flink
    namespace: blueking
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: bk-rum-flink
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: bk-rum-operator-state
  namespace: blueking
spec:
  accessModes: [ReadWriteMany]
  storageClassName: replace-with-rwx-storage-class
  resources:
    requests:
      storage: 100Gi
```

### 应用并检查

```bash
kubectl apply -f rum-operator-prerequisites.yaml
kubectl -n blueking wait --for=jsonpath='{.status.phase}'=Bound pvc/bk-rum-operator-state --timeout=120s
kubectl -n blueking auth can-i create pods --as=system:serviceaccount:blueking:bk-rum-flink
kubectl -n blueking auth can-i create configmaps --as=system:serviceaccount:blueking:bk-rum-flink
```

`auth can-i --as` 需要当前操作者具有 impersonate 权限；无此权限时由管理员检查。PVC 绑定成功不代表容器必然有目录写权限，需在部署后检查日志及实际 Checkpoint。

## 4. 配置作业参数与 Kafka 信任库

### 创建作业配置 Secret

将下列内容保存为 `rum-operator-secret.yaml`，替换 Kafka、ES 地址和凭据。`task.json` 是扁平 JSON，所有值必须为字符串；不设置 `parallelism`，让 Operator 的 `job.parallelism` 控制并行度，不设置 `checkpoint.storage.path`，沿用下方 Flink 配置。该文件含明文密码，不要提交版本库。

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: bk-rum-operator-config
  namespace: blueking
type: Opaque
stringData:
  task.json: |
    {
      "kafka.bootstrap.servers": "kafka-1.example.com:9093,kafka-2.example.com:9093",
      "kafka.topic": "rum-events",
      "kafka.group.id": "rum-session-precompute",
      "kafka.startup.mode": "committed",
      "kafka.security.protocol": "SASL_SSL",
      "kafka.sasl.mechanism": "PLAIN",
      "kafka.sasl.username": "replace-with-kafka-user",
      "kafka.sasl.password": "replace-with-kafka-password",
      "sink.type": "es",
      "sink.es.hosts": "http://elasticsearch:9200",
      "sink.es.username": "replace-with-es-user",
      "sink.es.password": "replace-with-es-password",
      "late.sink.type": "kafka",
      "late.kafka.topic": "rum-events-late"
    }
  java-tool-options: "-Djavax.net.ssl.trustStore=/opt/rum/tls/truststore.p12 -Djavax.net.ssl.trustStoreType=PKCS12 -Djavax.net.ssl.trustStorePassword=replace-with-truststore-password"
```

输入和审计输出在未显式指定 `late.kafka.bootstrap.servers` 时使用同一 Kafka 及认证。若审计集群不同，明确配置 `late.kafka.bootstrap.servers` 和对应 `late.kafka.security.protocol`、`late.kafka.sasl.*`，两侧证书链均需受信任。Kafka 返回的 advertised listener 域名也必须能从 Pod 解析、访问，并与证书名称匹配。

### 创建信任库 Secret

准备包含 Kafka 服务端 CA 的 PKCS12 信任库，确认文件名和密码与上述配置一致。以下命令将现有信任库作为 Secret 挂载；不把信任库写入镜像：

```bash
kubectl apply -f rum-operator-secret.yaml
kubectl -n blueking create secret generic bk-rum-kafka-truststore \
  --from-file=truststore.p12=/path/to/truststore.p12
```

### 信任库使用范围

项目不透传任意 `kafka.ssl.*` 参数；示例通过 `JAVA_TOOL_OPTIONS` 配置 JVM 信任库，并同时注入 JobManager 与 TaskManager。该信任库对 JVM 中其他 TLS 客户端也生效：如果 ES 使用 HTTPS 或其他组件依赖特定 CA，也需确保它们的证书链在此信任库中。信任库密码包含在 Secret 引用的 JVM 参数中，运行时可能对有权限查看进程环境或日志的人可见，应限制 Secret 和 Pod 访问权限。参数启动时读取，更新 Secret 后需要受控重启或升级作业。

## 5. 部署 FlinkDeployment

### 准备部署清单

将以下内容保存为 `rum-flinkdeployment.yaml`，替换 `image`。Operator 创建 JobManager；JobManager 按 slot 需求创建 TaskManager。资源值只是起步示例，需要按实际吞吐和状态量调整。

```yaml
apiVersion: flink.apache.org/v1beta1
kind: FlinkDeployment
metadata:
  name: bk-rum-precompute
  namespace: blueking
spec:
  image: registry.example.com/team/rum-flink:replace-me
  flinkVersion: v2_2
  serviceAccount: bk-rum-flink
  flinkConfiguration:
    taskmanager.numberOfTaskSlots: "1"
    state.backend.type: rocksdb
    execution.checkpointing.storage: filesystem
    execution.checkpointing.dir: file:///opt/flink/state/checkpoints/bk-rum-precompute
    execution.checkpointing.savepoint-dir: file:///opt/flink/state/savepoints/bk-rum-precompute
    high-availability.type: kubernetes
    high-availability.storageDir: file:///opt/flink/state/ha/bk-rum-precompute
  podTemplate:
    spec:
      containers:
        - name: flink-main-container
          env:
            - name: JAVA_TOOL_OPTIONS
              valueFrom:
                secretKeyRef:
                  name: bk-rum-operator-config
                  key: java-tool-options
          volumeMounts:
            - name: rum-state
              mountPath: /opt/flink/state
            - name: rum-config
              mountPath: /opt/rum/config
              readOnly: true
            - name: kafka-truststore
              mountPath: /opt/rum/tls
              readOnly: true
      volumes:
        - name: rum-state
          persistentVolumeClaim:
            claimName: bk-rum-operator-state
        - name: rum-config
          secret:
            secretName: bk-rum-operator-config
            items:
              - key: task.json
                path: task.json
        - name: kafka-truststore
          secret:
            secretName: bk-rum-kafka-truststore
  jobManager:
    resource:
      memory: "2048m"
      cpu: 1
  taskManager:
    resource:
      memory: "4096m"
      cpu: 1
  job:
    jarURI: local:///opt/flink/usrlib/rum-compute-1.0.jar
    entryClass: com.tencent.bk.bkmonitor.rum.RumPrecomputeJob
    args: ["--config", "/opt/rum/config/task.json"]
    parallelism: 2
    upgradeMode: last-state
    state: running
```

### 检查并提交

```bash
kubectl apply --dry-run=server -f rum-flinkdeployment.yaml
kubectl apply -f rum-flinkdeployment.yaml
kubectl -n blueking get flinkdeployment bk-rum-precompute -w
```

`last-state` 依赖可访问且可恢复的 HA 元数据和 Checkpoint。首次部署没有旧状态，按 `kafka.startup.mode` 启动；状态恢复时使用状态中的 Kafka 位点。启动参数可能被序列化到 Flink 作业图、状态及相关存储中，Secret 挂载不能替代对 CR、Flink API、日志和持久卷的访问控制。

## 6. 验证与运维

### 查看资源和日志

```bash
kubectl -n blueking describe flinkdeployment bk-rum-precompute
kubectl -n blueking get pods,services,pvc
kubectl -n blueking get events --sort-by=.lastTimestamp
kubectl -n blueking logs deployment/bk-rum-precompute -c flink-main-container --tail=200
kubectl -n blueking port-forward svc/bk-rum-precompute-rest 8081:8081
```

### 验证数据链路

在 Flink UI 检查作业为 RUNNING、Source 分区已分配、至少一次 Checkpoint 完成；向输入 Topic 发送可识别的测试事件，核对 ES 输出及需要时的审计 Topic。查看 JobManager 与 TaskManager 日志中的 TLS/SASL 错误，并确认 PVC 上存在 Checkpoint。只看到 Pod Running 并不能证明数据链路正常。

### 升级与恢复

升级前确认状态兼容性和成功的 Checkpoint/Savepoint；按 Operator 的 [作业管理](https://nightlies.apache.org/flink/flink-kubernetes-operator-docs-release-1.14/docs/custom-resource/job-management/)执行升级或暂停，等待状态完成后再处理资源。不要直接删除 FlinkDeployment、PVC 或 HA 元数据来重启作业：删除 FlinkDeployment 会清除恢复所需的状态信息，重新创建不能假定自动恢复。`last-state` 的恢复依赖元数据和状态文件，不等同于外部 ES/Kafka Sink 的端到端 exactly-once。
