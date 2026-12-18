# BMW (Bkmonitor-Worker) 

支持任务类型:
* 定时任务
* 异步任务
* 常驻任务

## 常驻任务接入文档

适用于接入具有以下特征的任务：

1. 存在死循环，不会中断或退出
2. 无返回数据

组件：

`RunMaintainer` 常驻任务维护器：用于维护一个常驻任务正常运行，包括失败重试、指标上报等功能。

### 代码接入

比如现在需要接入一个 demo 常驻任务，每五秒打印一次当前时间，运行代码如下：

```go
ticker := time.NewTicker(5 * time.Second)
for {
  currentTime := <-ticker.C
  fmt.Println("当前时间: ", currentTime.Format("2006-01-02 15:04:05"))
}
```

接入第一步，需要实现`Operator`接口，这是常驻任务的标准接口，里面有两个方法。

1. `Start(runInstanceCtx context.Context, errorReceiveChan chan<- error, payload []byte)`
    1. 任务启动接口，也就是主逻辑需要写在这个方法下面
    2. 参数：
        1. `runInstanceCtx`  父 context，**常驻任务的死循环中必须要监听此 context 的 Done 信号来退出方法**，否则可能会存在任务已停止，但是代码仍在运行的情况。
        2. `errorReceiveChan` 接收错误的通道，**如果运行过程中发生了可以预知的错误，需要将 `err` 发送给此通道，然后退出执行**，当发生 `err` 后，常驻任务维护器将会在一定时间后重新尝试启动该任务。（简单来说，此通道就是一个让维护器知道这个常驻任务执行失败了的信号，维护器只有从这个通道接收了消息，才会认为常驻任务执行失败了）
        3. `payload`：任务的参数
2. `GetTaskDimension(payload []byte) string`
    1. 获取常驻任务的维度值，常驻任务维护器会为每一个正在运行的任务上报心跳指标 `daemon_running_task_count`，这个指标有一个维度 `task_dimension`，这个维度的值就是此方法返回的字符串。例如 APM 预计算里面每一个常驻任务都是不同的 DataId，那么此方法就是返回 DataId。
    2. 参数：
        1. `payload`：任务参数

demo 任务实现了两个方法后，代码变成这样：

```go
func (d Demo) Start(runInstanceCtx context.Context, errorReceiveChan chan<- error, payload []byte) {
	
	content := string(payload)
	fmt.Printf("start task instance, payload: %s \n", content)
	if content != "ok" {
		errorReceiveChan <- errors.New("receive abnormal payload")
		return
	}
	
	ticker := time.NewTicker(5 * time.Second)
	for {
		select {
		case currentTime := <-ticker.C:
			fmt.Println("当前时间: ", currentTime.Format("2006-01-02 15:04:05"))
		case <-runInstanceCtx.Done():
			fmt.Println("receive task instance done, return")
			return
		}
	}
}
```

接着只需将任务注册到 `taskDefine` 中，一个常驻任务就全部完成了。

```go
var taskDefine = map[string]OperatorDefine{
	"daemon:demo:demo": {initialFunc: func(ctx context.Context) (Operator, error) {
		return demo.Demo{RootCtx: ctx}, nil
	}},
}
```

> `initialFunc` 方法用于获取一个具体常驻任务的单例。不同任务实例（不同的 payload ）启动时，都调用此单例的 `Start` 方法进行启动。



### 相关API

**启动常驻任务**

接下来启动刚才写的常驻任务：

```bash
curl --location --request POST 'http://127.0.0.1:10211/bmw/task/' \
--header 'Content-Type: application/json' \
--data '{
    "kind": "daemon:demo:demo",
    "payload": {"content": "ok"},
    "options": {
        "queue": "default"
    }
}'
```

成功打印出日志：

```bash
start task instance, payload: map[content:ok] 
当前时间:  2024-03-22 21:58:21
当前时间:  2024-03-22 21:58:26
当前时间:  2024-03-22 21:58:31
当前时间:  2024-03-22 21:58:36
```

模拟发生异常：

```bash
2024-03-22 22:00:23.769 INFO    daemon/maintainer.go:152        Binding(daemon:demo:demo-7b22636f6e74656e74223a226e6f745f6f6b227d <------> macBook-Pro.local-47229-95439a0b3fb74b2384703b029b218366) is discovered, task is started, payload: {"content":"not_ok"}
start task instance, payload: map[content:not_ok] 
2024-03-22 22:00:26.056 WARN    daemon/maintainer.go:203        [RETRY] receive ERROR: receive abnormal payload. Task: daemon:demo:demo-7b22636f6e74656e74223a226e6f745f6f6b227d, retryCount: 1 reloadCount: 0 The retry time of the next attempt is: 2024-03-22 22:00:36.055982 +0800 CST m=+32.348077292, (10.00 seconds later)
```

从日志可以看到，由于 payload 为`not_ok`，导致代码里面发生了异常，发送给 `errorReceiveChan` ，维护器得知执行异常将会在 10 秒重试（如果重试次数较多超过阈值，下次重试时间将会以 2X 增长）

**获取正在运行的常驻任务**

```bash
curl --location --request GET 'http://127.0.0.1:10211/bmw/task/?task_type=daemon'
```

返回正在运行的常驻任务列表：

```json
{
    "code": 0,
    "data": [
        {
            "uni_id": "daemon:demo:demo-7b22636f6e74656e74223a226f6b227d",
            "kind": "daemon:demo:demo",
            "payload": {
                "content": "ok"
            },
            "options": {
                "Retry": 10,
                "Queue": "default",
                "TaskID": "8cafe4d2-0e2d-4117-a57e-f0214c0236d5",
                "Timeout": 0,
                "Deadline": "0001-01-01T00:00:00Z",
                "UniqueTTL": 0,
                "ProcessAt": "2024-03-22T22:04:10.156436+08:00",
                "Retention": 0
            },
            "binding": {
                "worker_id": "macBook-Pro.local-48405-49813d1a140b4aa3accefe0844a9fccd",
                "worker_is_normal": true
            }
        }
    ],
    "message": "ok",
    "result": true
}
```

**删除常驻任务**

```bash
curl --location --request DELETE 'http://127.0.0.1:10211/bmw/task/' \
--header 'Content-Type: application/json' \
--data '{
    "task_type": "daemon",
    "task_uni_id": "daemon:demo:demo-7b22636f6e74656e74223a226f6b227d"
}'
```

**重新启动常驻任务**

```bash
curl --location --request POST 'http://127.0.0.1:10211/bmw/task/daemon/reload' \
--header 'Content-Type: application/json' \
--data-raw '{
    "task_uni_id": "daemon:demo:demo-7b22636f6e74656e74223a226f6b227d"
}'
```


## 同步刷新查询路由

向 BMW `task` 服务发送 `POST` JSON 请求。模板默认监听 `127.0.0.1:10211`，以部署中的 `service.task` 配置为准。每次请求指定一个租户，服务执行对应的 BMW 刷新方法后返回。

| 路径 | 请求示例 |
| --- | --- |
| `/bmw/metadata/routes/result-table/refresh` | `{"bk_tenant_id":"system","table_ids":["system.cpu"],"is_publish":true}` |
| `/bmw/metadata/routes/data-label/refresh` | `{"bk_tenant_id":"system","data_labels":["system"]}` 或 `{"bk_tenant_id":"system","table_ids":["system.cpu"]}` |
| `/bmw/metadata/routes/space/refresh` | `{"bk_tenant_id":"system","space_type":"bkcc","space_id":"2"}` |

- RT 详情要求非空 `table_ids`。`is_publish` 默认 `true`，传 `false` 只写入。部分刷新仅处理指定 RT 和同名 RecordRule；也支持直接指定仅存在于 RecordRule 中的表。
- DataLabel 在 `table_ids` 和 `data_labels` 中选择一个非空列表，重建命中标签的完整映射。已移除的显式标签可以刷新为空列表。
- 空间支持 `bkcc`、`bkci`、`bksaas`，重建单个空间的完整路由。预取只加载目标空间专属预计算、短链及本租户可能影响该空间的全局路由，沿用周期任务的合并顺序。
- HTTP 200 表示 BMW 刷新方法返回成功，日志详情批次仍沿用 BMW 的写入容错。参数错误返回 400，目标空间不存在返回 404，刷新方法返回错误时返回 500。

部分刷新按实际存储关联、origin、历史分段和同名规则收集集群 ID，批量读取 ClusterInfo，并在请求内复用结果。周期全量刷新每租户预加载一次 ClusterInfo，共享 BCS 数据源集合和 BKCI 前缀表候选，详情仍按 500 表分批处理。DataLabel 重建命中标签的完整 RT 映射，其字符串/JSON 匹配的扫描量取决于数据库索引与候选数据规模。

## 告警源 HTTP 推送

BMW Web（`task`）兼容 Ingester 的 `POST /event/{receiverID}/` 和不带末尾斜杠的写法。
全局实例使用插件 ID，业务实例使用 `{插件ID}_{DataID}`。使用原 `X-Bk-Fta-Token` 请求头。
响应保留 `result`、`data`、`message`、`request_id`，并回传或生成 `X-Request-ID`。

Web 启动后每 30 秒从 MySQL 刷新已启用的 HTTP 推送实例，按数据源配置解析 JSON、YAML、XML 或文本，
应用 `events_path` 和 `multiple_events`，将每条事件单独写入对应的 Kafka topic。
非空 `debug` 参数仅返回解析结果。非空 `ignore_result` 参数在消息入队后返回，默认等待 Kafka 确认。
初次加载完成前返回 503。已配置由 Collector 接收的实例继续使用 Collector 协议。

## 告警源拉取

使用 `bk-monitor-worker worker --queues fta-pull --config ./bmw.yaml` 启动专用 worker。该 worker 自动登记常驻任务 `daemon:alarm:source-pull`，controller 将任务分配给监听 `fta-pull` 的一个 worker。清洗 worker 继续监听 `fta-clean`。

拉取任务每 30 秒从 MySQL 发现已启用的 HTTP 拉取实例，按实例安装的插件版本区分拉取和推送。默认覆盖全部符合条件的实例。分批切换时，在拉取 worker 的配置文件中设置 `alert_source_pull.instance_ids: [12, 34]`，并先停止这些实例的旧拉取任务。同一队列的 worker 应使用相同的实例范围。

每轮拉取前重新读取实例的接入配置和参数，支持 `{{field}}` 实例变量、时间窗口、分页和事件路径。事件按 DataID 投递到 Kafka 原始事件 topic。任务在投递成功后更新内存中的拉取时间，重启或重新分配后从当前周期及配置的重叠时间开始拉取。
