# 腾讯云 COS HA 部署

本方案使用 RocksDB 作为运行时状态后端，腾讯云 COS 保存 Checkpoint、Savepoint 和 HA 元数据。COSN 客户端依赖已打入 Flink 运行镜像。

## COS 准备

准备 bucket、地域和访问凭据。bucket 名称格式为 `bucketname-appid`。为 HA 元数据、Checkpoint 和 Savepoint 预留前缀，并授予凭据列举、读取、写入和删除权限。提交容器、JobManager 和 TaskManager 都必须能访问 COS endpoint。

在操作步骤中设置 `COS_REGION` 和 `COS_BUCKET`，并将 `COS_REGION` 写入 `core-site.xml`。以下以 `ap-guangzhou` 为例：

```xml
<?xml version="1.0"?>
<configuration>
  <property>
    <name>fs.cosn.credentials.provider</name>
    <value>org.apache.hadoop.fs.auth.EnvironmentVariableCredentialProvider</value>
  </property>
  <property>
    <name>fs.cosn.bucket.region</name>
    <value>ap-guangzhou</value>
  </property>
  <property>
    <name>fs.cosn.impl</name>
    <value>org.apache.hadoop.fs.CosFileSystem</value>
  </property>
  <property>
    <name>fs.AbstractFileSystem.cosn.impl</name>
    <value>org.apache.hadoop.fs.CosN</value>
  </property>
  <property>
    <name>fs.cosn.useHttps</name>
    <value>true</value>
  </property>
</configuration>
```

COSN 从 `COS_SECRET_ID` 和 `COS_SECRET_KEY` 环境变量读取凭据。复制凭据模板并填入实际值：

```bash
cp k8s-deploy/delivery/config/cos.env.example k8s-deploy/delivery/config/cos.env
```

凭据会放入 `blueking` 命名空间的 ConfigMap，并以明文保存在集群中；限制 ConfigMap 读取权限。凭据文件已加入 `.gitignore`。

## 操作步骤

手工渲染 COSN 配置、创建凭据 ConfigMap 并提交作业的完整顺序见[操作步骤中的 COS HA 部分](K8sJobFlow%20Operation%20Steps.md#腾讯云-cos-ha)。按其中步骤生成 YAML 文件，并通过 `kubectl apply -f` 部署。

Checkpoint、Savepoint 和 HA 元数据路径分别为 `cosn://<COS_BUCKET>/flink/checkpoints/bk-monitor-datalink-rum-precompute-ha`、`cosn://<COS_BUCKET>/flink/savepoints/bk-monitor-datalink-rum-precompute-ha` 和 `cosn://<COS_BUCKET>/flink/ha/bk-monitor-datalink-rum-precompute-ha`。其他集群配置见[部署方案总览](K8sJobFlow%20Submit.md)。镜像构建见[镜像构建](Build%20Image.md)。
