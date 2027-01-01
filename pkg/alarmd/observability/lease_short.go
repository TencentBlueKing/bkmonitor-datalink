// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2025 Tencent. All rights reserved.
// Licensed under the MIT License.

package observability

// StageLeaseShort names a write held back because the Query Group's lease had
// too little left and a confirmation did not move it on far enough
// (execution.LeaseShortError, its cause and the content declared and recorded
// in the error): the first of a Query Group and cause in a minute, the rest of
// that minute counted (alarmd_lease_short_total).
const StageLeaseShort = "lease_short"
