# HDFS HA 部署

本方案使用 RocksDB 作为运行时状态后端，HDFS 保存 Checkpoint、Savepoint 和 HA 元数据。按目标 HDFS 的 URI 和存储前缀配置对应路径。

## HDFS 准备

本例使用 HDFS nameservice `hdfs-default`。为 Flink 运行用户创建并授予读写权限：

```text
/flink/ha/bk-monitor-datalink-rum-precompute-ha
/flink/checkpoints/bk-monitor-datalink-rum-precompute-ha
/flink/savepoints/bk-monitor-datalink-rum-precompute-ha
```

`core-site.xml` 和 `hdfs-site.xml` 应来自当前接入的 HDFS 存储配置。将其作为 ConfigMap 挂载到提交容器、JobManager 和 TaskManager。

`core-site.xml`：

```xml
<?xml version="1.0"?>
<configuration>
  <property>
    <name>fs.defaultFS</name>
    <value>hdfs://hdfs-default</value>
  </property>
</configuration>
```

`hdfs-site.xml`：

```xml
<?xml version="1.0"?>
<configuration>
  <property>
    <name>dfs.nameservices</name>
    <value>hdfs-default</value>
  </property>
  <property>
    <name>dfs.ha.namenodes.hdfs-default</name>
    <value>nn1,nn2</value>
  </property>
  <property>
    <name>dfs.namenode.rpc-address.hdfs-default.nn1</name>
    <value>hdfs-namenode-0.hdfs-headless.example.svc.cluster.local:9000</value>
  </property>
  <property>
    <name>dfs.namenode.rpc-address.hdfs-default.nn2</name>
    <value>hdfs-namenode-1.hdfs-headless.example.svc.cluster.local:9000</value>
  </property>
  <property>
    <name>dfs.client.failover.proxy.provider.hdfs-default</name>
    <value>org.apache.hadoop.hdfs.server.namenode.ha.ConfiguredFailoverProxyProvider</value>
  </property>
  <property>
    <name>dfs.client.socket-timeout</name>
    <value>300000</value>
  </property>
  <property>
    <name>dfs.client.block.write.replace-datanode-on-failure.enable</name>
    <value>true</value>
  </property>
  <property>
    <name>dfs.client.block.write.replace-datanode-on-failure.best-effort</name>
    <value>true</value>
  </property>
  <property>
    <name>dfs.client.block.write.replace-datanode-on-failure.policy</name>
    <value>ALWAYS</value>
  </property>
  <property>
    <name>dfs.replication</name>
    <value>2</value>
  </property>
  <property>
    <name>ipc.client.connect.timeout</name>
    <value>60000</value>
  </property>
</configuration>
```

接入其他 HDFS 时，更新这两个客户端 XML、HDFS URI 和存储前缀。配置文件中的 nameservice、NameNode 地址必须与目标 HDFS 一致。

## 操作步骤

手工准备 HDFS ConfigMap 并提交作业的完整顺序见[操作步骤中的 HDFS HA 部分](K8sJobFlow%20Operation%20Steps.md#hdfs-ha)。按其中步骤生成 YAML 文件，并通过 `kubectl apply -f` 部署。

Checkpoint、Savepoint 和 HA 元数据路径分别为 `<HDFS_URI>/<HDFS_PREFIX>/checkpoints/bk-monitor-datalink-rum-precompute-ha`、`<HDFS_URI>/<HDFS_PREFIX>/savepoints/bk-monitor-datalink-rum-precompute-ha` 和 `<HDFS_URI>/<HDFS_PREFIX>/ha/bk-monitor-datalink-rum-precompute-ha`。其他集群配置见[部署方案总览](K8sJobFlow%20Submit.md)。
