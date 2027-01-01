// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2022 THL A29 Limited, a Tencent company. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package influxdb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"unicode/utf8"

	"github.com/tinylib/msgp/msgp"
)

// LabelValue 保留标签的原始形态。Values 为 nil 表示单值，空数组与空字符串不同。
type LabelValue struct {
	Scalar string
	Values []string
}

func (v LabelValue) MarshalJSON() ([]byte, error) {
	if v.Values != nil {
		return json.Marshal(v.Values)
	}
	return json.Marshal(v.Scalar)
}

func (v *LabelValue) UnmarshalJSON(data []byte) error {
	*v = LabelValue{}
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '[' {
		var values []*string
		if err := json.Unmarshal(data, &values); err != nil {
			return err
		}
		v.Values = make([]string, len(values))
		for i, s := range values {
			if s == nil {
				return fmt.Errorf("null result table label at index %d", i)
			}
			v.Values[i] = *s
		}
		return nil
	}
	// encoding/json 已校验语法，普通字符串无需再启动一次解码器。
	if len(data) >= 2 && data[0] == '"' && data[len(data)-1] == '"' && bytes.IndexByte(data, '\\') < 0 && utf8.Valid(data) {
		v.Scalar = string(data[1 : len(data)-1])
		return nil
	}
	// 延续 map[string]string 对 null 的处理（保留键，值为空串），转义和无效 UTF-8 也交给标准库。
	return json.Unmarshal(data, &v.Scalar)
}

func (v LabelValue) Msgsize() int {
	if v.Values == nil {
		return msgp.StringPrefixSize + len(v.Scalar)
	}
	size := msgp.ArrayHeaderSize
	for _, s := range v.Values {
		size += msgp.StringPrefixSize + len(s)
	}
	return size
}

func (v LabelValue) MarshalMsg(b []byte) ([]byte, error) {
	if v.Values == nil {
		return msgp.AppendString(b, v.Scalar), nil
	}
	b = msgp.AppendArrayHeader(b, uint32(len(v.Values)))
	for _, s := range v.Values {
		b = msgp.AppendString(b, s)
	}
	return b, nil
}

func (v *LabelValue) UnmarshalMsg(b []byte) ([]byte, error) {
	*v = LabelValue{}
	var err error
	if msgp.NextType(b) != msgp.ArrayType {
		v.Scalar, b, err = msgp.ReadStringBytes(b)
		return b, err
	}
	n, b, err := msgp.ReadArrayHeaderBytes(b)
	if err != nil {
		return b, err
	}
	if uint64(n) > uint64(len(b)) {
		return b, msgp.ErrShortBytes
	}
	v.Values = make([]string, n)
	for i := range v.Values {
		v.Values[i], b, err = msgp.ReadStringBytes(b)
		if err != nil {
			return b, err
		}
	}
	return b, nil
}

func (v LabelValue) EncodeMsg(w *msgp.Writer) error {
	if v.Values == nil {
		return w.WriteString(v.Scalar)
	}
	if err := w.WriteArrayHeader(uint32(len(v.Values))); err != nil {
		return err
	}
	for _, s := range v.Values {
		if err := w.WriteString(s); err != nil {
			return err
		}
	}
	return nil
}

func (v *LabelValue) DecodeMsg(r *msgp.Reader) error {
	*v = LabelValue{}
	typ, err := r.NextType()
	if err != nil {
		return err
	}
	if typ != msgp.ArrayType {
		v.Scalar, err = r.ReadString()
		return err
	}
	n, err := r.ReadArrayHeader()
	if err != nil {
		return err
	}
	v.Values = []string{}
	for ; n > 0; n-- {
		s, err := r.ReadString()
		if err != nil {
			return err
		}
		v.Values = append(v.Values, s)
	}
	return nil
}
