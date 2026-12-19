# HDFS 与腾讯云 COS 存储配置

HA 部署可选择 HDFS 或腾讯云 COS 作为 Checkpoint、Savepoint 和 HA 元数据存储。两者使用 RocksDB 作为状态后端，客户端配置各自独立：

- [HDFS HA 配置与部署](K8sJobFlow%20HDFS.md)
- [腾讯云 COS HA 配置与部署](K8sJobFlow%20COS.md)
- [可选 HA：RocksDB + 共享 PV](K8sJobFlow%20HA%20PV.md)

提交入口和方案对比见 [Kubernetes Application 模式提交 Flink 任务](K8sJobFlow%20Submit.md)。
