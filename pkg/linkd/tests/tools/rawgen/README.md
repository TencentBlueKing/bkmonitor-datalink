# standard 测试数据生成器

`rawgen` 为 all-in-one E2E、压测和问题复现生成 `standard` payload JSONL，并输出可计算的 Event、EventProcessing、Alert、AlertLog和 Redis signal 预期结果；已移除的 Kafka V1 Hook 不再计入输出和 push 流水。

- 相同 seed 和配置产生完全相同的数据；
- 生命周期块之间随机排列，块内保持稳定顺序；
- 覆盖 `active`、`recovered`、`closed`、`severity_rotation`、`cross_tenant` 和 `multilevel`；
- `severity_rotation` 产生单项 evaluations 的 warning → critical → warning 消息序列，预期清单按默认 close_and_create 的升级与抑制生成；
- `multilevel` 每组固定三条。第一条同时触发 warning 和 critical，第二条携带 critical 触发及 `__ALL__` 关闭，第三条恢复 critical。预期旧告警关闭、新告警恢复，两个生命周期相互独立。可用 `-mix multilevel=64` 单独生成；
- 可指定重复 delivery、确定性坏消息、租户数和同等级 triggered 次数；
- 生成器只构造数据，不控制 Kafka 发送速率或采集吞吐指标。

按总量平均分配类型：

```bash
go run ./tests/tools/rawgen \
  -seed 20260831 \
  -count 10000 \
  -types active,recovered,closed,severity_rotation \
  -tenant-count 50 \
  -out /tmp/events.jsonl \
  -expected-out /tmp/expected.json
```

按类型精确分配：

```bash
go run ./tests/tools/rawgen \
  -mix active=5000,recovered=2000,closed=2000,severity_rotation=1000,cross_tenant=100 \
  -duplicates 500 \
  -invalid 100 \
  -min-updates 0 \
  -max-updates 5 \
  -out /tmp/events.jsonl
```

`-min-updates/-max-updates` 表示终态前额外同等级 `triggered` 的数量，不会生成已废弃的 `updated` action。也可使用 `-profile tests/e2e/allinone/testdata/profile.json`；`-profile` 与生成参数互斥，但可同时指定 `-out` 和 `-expected-out`。
