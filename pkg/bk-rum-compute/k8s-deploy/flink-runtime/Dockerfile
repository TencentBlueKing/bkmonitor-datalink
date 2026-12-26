# syntax=docker/dockerfile:1.7
ARG FLINK_VERSION=2.2.1
ARG HADOOP_VERSION=2.10.2
ARG COSN_VERSION=8.3.36

FROM maven:3.9.9-eclipse-temurin-17 AS dependencies
ARG FLINK_VERSION
ARG HADOOP_VERSION
ARG COSN_VERSION
WORKDIR /build
COPY pom.xml .
RUN --mount=type=cache,target=/root/.m2/repository \
    rm -rf /root/.m2/repository/org/ow2/asm/asm/9.7 \
    && mvn -B -U dependency:copy-dependencies \
      -DincludeScope=runtime \
      -DoutputDirectory=/hadoop-lib \
    && mvn -B -U dependency:copy \
      -Dartifact=org.apache.flink:flink-hadoop-fs:${FLINK_VERSION} \
      -DoutputDirectory=/flink-lib
RUN --mount=type=cache,target=/root/.m2/repository \
    apt-get update \
    && apt-get install -y --no-install-recommends git \
    && rm -rf /var/lib/apt/lists/* \
    && git clone --depth 1 --branch v${COSN_VERSION} https://github.com/tencentyun/hadoop-cos.git /tmp/hadoop-cos \
    && mvn -B -f /tmp/hadoop-cos/pom.xml \
      -Dmaven.test.skip=true \
      -Dhadoop.version=${HADOOP_VERSION} \
      package dependency:copy-dependencies \
      -DincludeScope=runtime \
      -DoutputDirectory=/cosn-lib \
    && find /tmp/hadoop-cos/target -maxdepth 1 -type f -name 'hadoop-cos-*.jar' ! -name '*-sources.jar' -exec cp {} /cosn-lib/ \; \
    && test -n "$(find /cosn-lib -maxdepth 1 -type f -name 'hadoop-cos-*.jar' -print -quit)"

FROM apache/flink:${FLINK_VERSION}-scala_2.12-java17
ARG FLINK_VERSION
USER root
COPY --from=dependencies /hadoop-lib/ /opt/hadoop/lib/
COPY --from=dependencies /flink-lib/flink-hadoop-fs-${FLINK_VERSION}.jar /opt/flink/lib/
COPY --from=dependencies /cosn-lib/ /opt/hadoop/lib/
ENV HADOOP_HOME=/opt/hadoop \
    HADOOP_CLASSPATH=/etc/hadoop/conf:/opt/hadoop/lib/*
USER flink
