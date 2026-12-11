/*
 * Tencent is pleased to support the open source community by making
 * 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
 * Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
 * Licensed under the MIT License (the "License");
 */

/*
 * Beat 通过 LD_PRELOAD 把本垫片注入自己发起的 perf record，绕开 perf 的 poll 空转：被采集的
 * 线程退出后，它的 ring buffer fd 一直报 POLLHUP，而 poll() 无论 events 是什么都会报告
 * POLLHUP/POLLERR，fd 留在数组里 poll() 就立即返回。sideband 线程自 v5.1、主循环自 v5.9
 * 起受影响，上游修复（perf-tools-next f94563fac269）是过滤时把 fd 置为 -1。这里在 poll()
 * 返回后把报了 POLLHUP/POLLERR 的条目置为 -1，revents 原样保留给 perf 自己过滤，之后的
 * poll() 不再检查它，与上游修复的效果相同；perf 已带修复时这里不起作用。
 *
 * Beat 的 perf record 命令里，poll 数组只有 perf event 的 fd 与唤醒用的 eventfd：前者挂断
 * 即失效，后者不会报这两个事件。录制命令加 --control 前要重新评估，perf 会核对控制 fd 的条目。
 *
 * 只引用 glibc 导出的 __poll（poll 是它的弱别名），不依赖头文件、其他库和符号版本。
 */

struct pollfd {
	int fd;
	short events;
	short revents;
};

#define POLLERR 0x008
#define POLLHUP 0x010

int __poll(struct pollfd *fds, unsigned long nfds, int timeout);

int poll(struct pollfd *fds, unsigned long nfds, int timeout)
{
	int ready = __poll(fds, nfds, timeout);

	for (unsigned long i = 0; ready > 0 && i < nfds; i++) {
		if (fds[i].revents & (POLLERR | POLLHUP))
			fds[i].fd = -1;
	}
	return ready;
}
