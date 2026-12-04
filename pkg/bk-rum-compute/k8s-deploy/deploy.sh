#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DELIVERY_DIR="$SCRIPT_DIR/delivery"
CONFIG_DIR="$DELIVERY_DIR/config"
VALUES_FILE="$CONFIG_DIR/deploy.env"
TASK_CONFIG="$CONFIG_DIR/task.json"
MODE="${1:-ephemeral}"
SUBMIT_JOB=""

usage() {
  printf 'Usage: %s [ephemeral|ha-pv|hdfs|cos|local-pv]\n' "$0"
}

die() {
  printf '%s\n' "$*" >&2
  exit 1
}

if [[ "$MODE" == "--help" || "$MODE" == "-h" ]]; then
  usage
  exit 0
fi

case "$MODE" in
  ephemeral|ha-pv|hdfs|cos|local-pv) ;;
  *) usage; exit 2 ;;
esac

command -v kubectl >/dev/null 2>&1 || die "kubectl is required."
[[ -f "$VALUES_FILE" ]] || die "Copy delivery/config/deploy.env.example to delivery/config/deploy.env and edit it."
[[ -f "$TASK_CONFIG" ]] || die "Place the job's task.json at delivery/config/task.json."

set -a
. "$VALUES_FILE"
set +a

require_pattern() {
  local name="$1"
  local value="$2"
  local pattern="$3"
  [[ "$value" =~ $pattern ]] || die "Invalid $name in delivery/config/deploy.env."
}

require_pattern APP_IMAGE "${APP_IMAGE:-}" '^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$'
require_pattern FLINK_IMAGE "${FLINK_IMAGE:-}" '^[A-Za-z0-9][A-Za-z0-9._:/@+-]*$'
if [[ -n "${RESTORE_URI:-}" ]]; then
  require_pattern RESTORE_URI "$RESTORE_URI" '^(hdfs://[A-Za-z0-9._:-]+/[A-Za-z0-9._/-]+|cosn://[A-Za-z0-9.-]+/[A-Za-z0-9._/-]+|file:///[A-Za-z0-9._/-]+)$'
fi

render_template() {
  local input="$1"
  local output="$2"
  sed \
    -e "s|@@APP_IMAGE@@|$APP_IMAGE|g" \
    -e "s|@@FLINK_IMAGE@@|$FLINK_IMAGE|g" \
    -e "s|@@COS_REGION@@|${COS_REGION:-}|g" \
    -e "s|@@HA_STORAGE_DIR@@|${HA_STORAGE_DIR:-}|g" \
    -e "s|@@CHECKPOINT_DIR@@|${CHECKPOINT_DIR:-}|g" \
    -e "s|@@SAVEPOINT_DIR@@|${SAVEPOINT_DIR:-}|g" \
    -e "s|@@PV_NODE@@|${PV_NODE:-}|g" \
    -e "s|@@PV_PATH@@|${PV_PATH:-}|g" \
    -e "s|@@PV_SIZE@@|${PV_SIZE:-}|g" \
    -e "s|@@RESTORE_URI@@|${RESTORE_URI:-}|g" \
    -e "s|@@SUBMIT_JOB@@|$SUBMIT_JOB|g" \
    "$input" > "$output"
}

apply_configmap() {
  local name="$1"
  shift
  kubectl -n blueking create configmap "$name" "$@" --dry-run=client -o yaml | kubectl apply -f -
}

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

# 先校验所选模式的输入，再创建 Kubernetes 资源。
case "$MODE" in
  ephemeral)
    [[ -z "${RESTORE_URI:-}" ]] || die "Ephemeral mode cannot restore from a Savepoint."
    TEMPLATE_MODE=ephemeral
    POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ephemeral
    JOB_TEMPLATE="$DELIVERY_DIR/jobs/ephemeral.yaml.template"
    JOB_PREFIX=bk-monitor-datalink-ephemeral
    ;;
  ha-pv)
    HA_STORAGE_DIR=file:///opt/flink/state/ha/bk-monitor-datalink-rum-precompute-ha
    CHECKPOINT_DIR=file:///opt/flink/state/checkpoints/bk-monitor-datalink-rum-precompute-ha
    SAVEPOINT_DIR=file:///opt/flink/state/savepoints/bk-monitor-datalink-rum-precompute-ha
    if [[ -n "${RESTORE_URI:-}" && "$RESTORE_URI" != file:///* ]]; then die "HA PV mode requires RESTORE_URI to use file:///"; fi
    TEMPLATE_MODE=ha-pv
    POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ha
    JOB_TEMPLATE="$DELIVERY_DIR/jobs/ha.yaml.template"
    JOB_PREFIX=bk-monitor-datalink-ha
    ;;
  hdfs)
    require_pattern HDFS_URI "${HDFS_URI:-}" '^hdfs://[A-Za-z0-9][A-Za-z0-9._-]*(:[0-9]+)?$'
    require_pattern HDFS_PREFIX "${HDFS_PREFIX:-}" '^/[A-Za-z0-9._/-]+$'
    [[ -f "$CONFIG_DIR/hdfs/core-site.xml" && -f "$CONFIG_DIR/hdfs/hdfs-site.xml" ]] || die "HDFS client XML files are missing."
    HDFS_PREFIX="${HDFS_PREFIX%/}"
    HA_STORAGE_DIR="${HDFS_URI%/}${HDFS_PREFIX}/ha/bk-monitor-datalink-rum-precompute-ha"
    CHECKPOINT_DIR="${HDFS_URI%/}${HDFS_PREFIX}/checkpoints/bk-monitor-datalink-rum-precompute-ha"
    SAVEPOINT_DIR="${HDFS_URI%/}${HDFS_PREFIX}/savepoints/bk-monitor-datalink-rum-precompute-ha"
    if [[ -n "${RESTORE_URI:-}" && "$RESTORE_URI" != hdfs://* ]]; then die "HDFS mode requires RESTORE_URI to use hdfs://."; fi
    TEMPLATE_MODE=ha
    POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ha
    JOB_TEMPLATE="$DELIVERY_DIR/jobs/ha.yaml.template"
    JOB_PREFIX=bk-monitor-datalink-ha
    ;;
  cos)
    require_pattern COS_REGION "${COS_REGION:-}" '^[a-z0-9-]+$'
    require_pattern COS_BUCKET "${COS_BUCKET:-}" '^[A-Za-z0-9][A-Za-z0-9.-]*-[0-9]+$'
    [[ "$COS_BUCKET" != your-bucket-1250000000 ]] || die "Set COS_BUCKET in delivery/config/deploy.env."
    [[ -f "$CONFIG_DIR/cos.env" ]] || die "Copy delivery/config/cos.env.example to delivery/config/cos.env and set the COS credentials."
    if grep -q 'replace-with-' "$CONFIG_DIR/cos.env"; then die "Set the COS credentials in delivery/config/cos.env."; fi
    [[ -f "$CONFIG_DIR/cos/core-site.xml.template" ]] || die "COS core-site.xml template is missing."
    HA_STORAGE_DIR="cosn://$COS_BUCKET/flink/ha/bk-monitor-datalink-rum-precompute-ha"
    CHECKPOINT_DIR="cosn://$COS_BUCKET/flink/checkpoints/bk-monitor-datalink-rum-precompute-ha"
    SAVEPOINT_DIR="cosn://$COS_BUCKET/flink/savepoints/bk-monitor-datalink-rum-precompute-ha"
    if [[ -n "${RESTORE_URI:-}" && "$RESTORE_URI" != cosn://* ]]; then die "COS mode requires RESTORE_URI to use cosn://."; fi
    TEMPLATE_MODE=ha
    POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-ha
    JOB_TEMPLATE="$DELIVERY_DIR/jobs/ha.yaml.template"
    JOB_PREFIX=bk-monitor-datalink-ha
    ;;
  local-pv)
    require_pattern PV_NODE "${PV_NODE:-}" '^[A-Za-z0-9][A-Za-z0-9._-]*$'
    require_pattern PV_PATH "${PV_PATH:-}" '^/[A-Za-z0-9._/-]+$'
    require_pattern PV_SIZE "${PV_SIZE:-}" '^[0-9]+(Mi|Gi|Ti)$'
    [[ -f "$DELIVERY_DIR/manifests/local-pv.yaml.template" ]] || die "Local PV manifest template is missing."
    if [[ -n "${RESTORE_URI:-}" && "$RESTORE_URI" != file:///* ]]; then die "Local PV mode requires RESTORE_URI to use file:///."; fi
    TEMPLATE_MODE=local-pv
    POD_TEMPLATE_NAME=bk-monitor-datalink-rum-precompute-pod-template-local
    JOB_TEMPLATE="$DELIVERY_DIR/jobs/local-pv.yaml.template"
    JOB_PREFIX=bk-monitor-datalink-local
    ;;
esac

# 提交前确认旧 RUM 集群均已停止；切换前先完成 Savepoint。
for existing_service in bk-monitor-datalink-rum-precompute-rest bk-monitor-datalink-rum-precompute-ha-rest bk-monitor-datalink-rum-precompute-local-rest bk-monitor-datalink-rum-precompute-ephemeral-rest; do
  if kubectl -n blueking get service "$existing_service" >/dev/null 2>&1; then
    die "Flink service $existing_service is still present. Stop it and complete any Savepoint migration before submitting again."
  fi
done

for existing_service in rum-precompute-rest rum-precompute-ha-rest rum-precompute-local-rest; do
  if kubectl -n flink get service "$existing_service" >/dev/null 2>&1; then
    die "Legacy Flink service flink/$existing_service is still present. Stop it and complete any Savepoint migration before submitting to blueking."
  fi
done

kubectl apply -f "$DELIVERY_DIR/manifests/common.yaml"
apply_configmap bk-monitor-datalink-rum-precompute-config --from-file=task.json="$TASK_CONFIG"

case "$MODE" in
  ephemeral)
    ;;
  ha-pv)
    kubectl apply -f "$DELIVERY_DIR/manifests/ha-pv.yaml"
    kubectl -n blueking wait --for=jsonpath='{.status.phase}'=Bound pvc/bk-monitor-datalink-rum-precompute-ha-state --timeout=120s
    ;;
  hdfs)
    apply_configmap bk-monitor-datalink-rum-precompute-storage-client \
      --from-file=core-site.xml="$CONFIG_DIR/hdfs/core-site.xml" \
      --from-file=hdfs-site.xml="$CONFIG_DIR/hdfs/hdfs-site.xml"
    ;;
  cos)
    COS_CORE="$TMP_DIR/core-site.xml"
    render_template "$CONFIG_DIR/cos/core-site.xml.template" "$COS_CORE"
    apply_configmap bk-monitor-datalink-rum-precompute-storage-client --from-file=core-site.xml="$COS_CORE"
    apply_configmap bk-monitor-datalink-rum-precompute-cos-credentials --from-env-file="$CONFIG_DIR/cos.env"
    ;;
  local-pv)
    PV_MANIFEST="$TMP_DIR/local-pv.yaml"
    render_template "$DELIVERY_DIR/manifests/local-pv.yaml.template" "$PV_MANIFEST"
    kubectl apply -f "$PV_MANIFEST"
    # 本地卷绑定节点；PVC 绑定后再提交 Flink 集群。
    kubectl -n blueking wait --for=jsonpath='{.status.phase}'=Bound pvc/bk-monitor-datalink-rum-precompute-state --timeout=120s
    ;;
esac

POD_TEMPLATE_DIR="$DELIVERY_DIR/templates/$TEMPLATE_MODE"
JOBMANAGER_TEMPLATE="$TMP_DIR/jobmanager-pod-template.yaml"
TASKMANAGER_TEMPLATE="$TMP_DIR/taskmanager-pod-template.yaml"
render_template "$POD_TEMPLATE_DIR/jobmanager-pod-template.yaml.template" "$JOBMANAGER_TEMPLATE"
render_template "$POD_TEMPLATE_DIR/taskmanager-pod-template.yaml" "$TASKMANAGER_TEMPLATE"
apply_configmap "$POD_TEMPLATE_NAME" \
  --from-file=jobmanager-pod-template.yaml="$JOBMANAGER_TEMPLATE" \
  --from-file=taskmanager-pod-template.yaml="$TASKMANAGER_TEMPLATE"

SUBMIT_JOB="$JOB_PREFIX-$(date +%Y%m%d%H%M%S)-$$"
JOB_MANIFEST="$TMP_DIR/job.yaml"
render_template "$JOB_TEMPLATE" "$JOB_MANIFEST"
kubectl apply -f "$JOB_MANIFEST"
kubectl -n blueking logs -f "job/$SUBMIT_JOB" -c flink-start --pod-running-timeout=10m
