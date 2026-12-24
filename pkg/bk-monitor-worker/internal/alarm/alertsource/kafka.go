// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package alertsource

import (
	"context"

	"github.com/Shopify/sarama"

	"github.com/TencentBlueKing/bkmonitor-datalink/pkg/utils/logger"
)

// KafkaSender drains a dedicated producer, optionally returning after enqueue.
// Each attempt owns its replies. A late acknowledgement after cancellation can
// neither advance an input offset nor acknowledge a batch in the next session.
func KafkaSender(producer sarama.AsyncProducer) func(context.Context, []*sarama.ProducerMessage, bool) error {
	go func() {
		successes, failures := producer.Successes(), producer.Errors()
		for successes != nil || failures != nil {
			select {
			case msg, open := <-successes:
				if !open {
					successes = nil
					continue
				}
				if ch := msg.Metadata.(chan *sarama.ProducerError); ch != nil {
					ch <- nil
				}
			case failure, open := <-failures:
				if !open {
					failures = nil
					continue
				}
				if ch := failure.Msg.Metadata.(chan *sarama.ProducerError); ch != nil {
					ch <- failure
				} else {
					logger.Errorf("async alert event delivery to %s failed: %v", failure.Msg.Topic, failure.Err)
				}
			}
		}
	}()
	return func(ctx context.Context, messages []*sarama.ProducerMessage, ignoreResult bool) error {
		// One reply per enqueued message fits even if the claim has already exited.
		var replies chan *sarama.ProducerError
		if !ignoreResult {
			replies = make(chan *sarama.ProducerError, len(messages))
		}
		for _, msg := range messages {
			if err := ctx.Err(); err != nil {
				return err
			}
			msg.Metadata = replies
			select {
			case <-ctx.Done():
				return ctx.Err()
			case producer.Input() <- msg:
			}
		}
		if ignoreResult {
			return nil
		}
		var failed sarama.ProducerErrors
		for range messages {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case failure := <-replies:
				if failure != nil {
					failed = append(failed, failure)
				}
			}
		}
		if len(failed) > 0 {
			return failed
		}
		return nil
	}
}
