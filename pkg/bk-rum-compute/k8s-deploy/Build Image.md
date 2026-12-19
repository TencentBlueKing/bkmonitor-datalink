# 构建应用镜像

在项目根目录执行。将镜像地址替换为目标集群可拉取的仓库：

```bash
mvn clean package
cp target/rum-compute-1.0.jar k8s-deploy/docker/rum-compute-1.0.jar

APP_IMAGE=registry.example.com/team/bk-monitor-datalink:replace-me
docker buildx build \
  --platform linux/amd64 \
  --push \
  -t "$APP_IMAGE" \
  k8s-deploy/docker
```

[Dockerfile](docker/Dockerfile) 将 JAR 放在 `/opt/app/app.jar`。镜像基于 Alpine，不包含 Java 或 Flink 运行时。

`task.json` 是作业的启动参数文件，**不进镜像**；提交时通过 `--config` 指定其路径。挂载方式见 [任务提交](K8sJobFlow%20Submit.md)。

修改 Java 后，需要重新打包 JAR 并构建、推送镜像。JAR 在 Git 忽略之列，复制时旧文件会被覆盖。

## 构建带 HDFS 和腾讯云 COS 支持的 Flink 运行镜像

HDFS 模式使用 Hadoop FS bridge 和 Hadoop 2.10.2 客户端，并在部署时提供目标 HDFS 的 `core-site.xml`、`hdfs-site.xml`。腾讯云 COS 使用 Hadoop-COS（CosN）连接器；Dockerfile 固定使用 `hadoop-cos` v8.3.36，并针对 Hadoop 2.10.2 构建，将连接器和运行依赖放入 Hadoop classpath。COS 路径使用 `cosn://` scheme。镜像同时支持 HDFS 和 COS，部署时按所选存储配置路径和凭据。

构建机需要能访问 GitHub 和 Maven 仓库，以获取固定版本的 Hadoop-COS 源码及依赖。

```bash
FLINK_IMAGE=registry.example.com/team/flink-hadoop:replace-me
docker buildx build \
  --platform linux/amd64 \
  --push \
  -t "$FLINK_IMAGE" \
  k8s-deploy/flink-runtime
```

此镜像只作为 Flink 客户端、JobManager 和 TaskManager 的运行镜像；业务 JAR 仍由上面的应用镜像提供。
