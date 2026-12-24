// Tencent is pleased to support the open source community by making
// 蓝鲸智云 - 监控平台 (BlueKing - Monitor) available.
// Copyright (C) 2017-2026 Tencent. All rights reserved.
// Licensed under the MIT License (the "License"); you may not use this file except in compliance with the License.
// You may obtain a copy of the License at http://opensource.org/licenses/MIT
// Unless required by applicable law or agreed to in writing, software distributed under the License is distributed on
// an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied. See the License for the
// specific language governing permissions and limitations under the License.

package realtimeinput

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"sort"
	"sync"

	"github.com/golang/snappy"
)

// DecodeBasereport decodes one message of a host basic table's channel (016 section 5.6) into rows. The message is
// BasereportToAvro's: an Avro container, its bytes carried as latin-1 text as an inner message's are, whose kafkamsg
// records carry wide rows in _value_ - one a host, a device or an interface of one table, under the table's strict
// schema. It is read by its own schema, compiled once (basereportPlanOf), not into a map of every field: a field nothing
// references is skipped where it stands.
//
// Each wide row is read into a row for each field referenced, in the schema's order: the field's name as the metric,
// its value, and the row's dtEventTimeStamp - the time VictoriaMetrics keeps the point at, BKBase writing both from the
// report's timestamp - each carrying the wide row's labels: its non-empty text fields by name, as VictoriaMetrics keeps
// the series, but the platform's display times and the fields VictoriaMetrics leaves out (basereportNotLabels). The
// rows of one wide row share one slice of labels, which they only read. A wide row with no field referenced gives none.
//
// A field that may be null is read where it is a label and skipped where it is not referenced; a referenced metric that
// may be null, or a schema without a dtEventTimeStamp of long, is schema_unsupported, a compression other than snappy
// or none is codec_unsupported, and the failures an inner message has are named as DecodeInner names them.
func DecodeBasereport(value []byte, referenced func(field string) bool) ([]Row, error) {
	return decodeBasereport(value, referenced, nil)
}

func decodeBasereport(value []byte, referenced func(field string) bool, seen func(*BasereportSchema)) ([]Row, error) {
	body, err := latin1Bytes(value)
	if err != nil {
		return nil, &DecodeFailure{Reason: DecodeNotLatin1Text, Err: err}
	}
	if reason, err := checkContainerHeader(body); err != nil {
		return nil, &DecodeFailure{Reason: reason, Err: err}
	}
	header, err := readContainerHeader(body)
	if err != nil {
		return nil, &DecodeFailure{Reason: DecodeNotAvroContainer, Err: err}
	}
	if header.codec != basereportCodecNull && header.codec != basereportCodecSnappy {
		return nil, &DecodeFailure{Reason: DecodeCodecUnsupported, Err: fmt.Errorf("compression %q", header.codec)}
	}
	plan, err := basereportPlanOf(header.schema)
	if err != nil {
		return nil, &DecodeFailure{Reason: DecodeSchemaUnsupported, Err: err}
	}
	if seen != nil {
		seen(plan.schema)
	}
	actions, err := plan.actions(referenced)
	if err != nil {
		return nil, &DecodeFailure{Reason: DecodeSchemaUnsupported, Err: err}
	}
	var rows []Row
	// One scratch a message, each wide row read into it in turn: a wide row nothing is read of allocates nothing.
	scratch := plan.newScratch()
	blocks := avroBytes{data: body, offset: header.blocksAt}
	for blocks.offset < len(blocks.data) {
		count, err := blocks.long()
		if err != nil {
			return nil, &DecodeFailure{Reason: DecodeBlockCorrupt, Err: err}
		}
		data, err := blocks.bytes()
		if err != nil {
			return nil, &DecodeFailure{Reason: DecodeBlockCorrupt, Err: err}
		}
		if len(blocks.data)-blocks.offset < syncSize || !bytes.Equal(blocks.data[blocks.offset:blocks.offset+syncSize], header.sync) {
			return nil, &DecodeFailure{Reason: DecodeBlockCorrupt, Err: errors.New("block not followed by the sync marker")}
		}
		blocks.offset += syncSize
		if header.codec == basereportCodecSnappy {
			if data, err = snappyBlock(data); err != nil {
				return nil, &DecodeFailure{Reason: DecodeBlockCorrupt, Err: err}
			}
		}
		records := avroBytes{data: data}
		for ; count > 0; count-- {
			if rows, err = plan.readRecord(&records, actions, scratch, rows); err != nil {
				return nil, &DecodeFailure{Reason: DecodeBlockCorrupt, Err: err}
			}
		}
		if records.offset != len(records.data) {
			return nil, &DecodeFailure{Reason: DecodeBlockCorrupt, Err: errors.New("block longer than its records")}
		}
	}
	return rows, nil
}

// BasereportSchema is what the schema of a host basic table's message says of its wide rows: MetricFields, the fields
// a row has a number in whatever it reports, sorted - those a strategy's metric may be read from.
type BasereportSchema struct {
	MetricFields []string
}

// DecodeBasereportSeen is DecodeBasereport telling seen, nil for none, what the message's schema says of its rows once
// it is read, whether the message then is or not: a schema of one text is told as one BasereportSchema while its
// compiled form is held. A message whose schema is not read tells nothing.
func DecodeBasereportSeen(value []byte, referenced func(field string) bool, seen func(*BasereportSchema)) ([]Row, error) {
	return decodeBasereport(value, referenced, seen)
}

const (
	basereportCodecNull   = "null"
	basereportCodecSnappy = "snappy"
)

// basereportTimeField is the field a row's points are timed by.
const basereportTimeField = "dtEventTimeStamp"

// basereportNotLabels are the text fields that are no label of the series: the platform's two display times, the time
// the basic fields carry as text, and the CMDB level the strict schema drops and VictoriaMetrics does not keep.
var basereportNotLabels = map[string]bool{"dtEventTime": true, "localTime": true, "time": true, "bk_cmdb_level": true}

// containerHeader is what a container's header says: its schema, its compression, its sync marker, and where its
// blocks begin.
type containerHeader struct {
	schema   []byte
	codec    string
	sync     []byte
	blocksAt int
}

// readContainerHeader reads the header checkContainerHeader has checked.
func readContainerHeader(body []byte) (containerHeader, error) {
	header := containerHeader{codec: basereportCodecNull}
	reader := avroBytes{data: body, offset: len(containerMagic)}
	for {
		count, err := reader.long()
		if err != nil {
			return containerHeader{}, err
		}
		if count == 0 {
			break
		}
		if count < 0 {
			count = -count
			if _, err := reader.long(); err != nil {
				return containerHeader{}, err
			}
		}
		for ; count > 0; count-- {
			key, err := reader.bytes()
			if err != nil {
				return containerHeader{}, err
			}
			value, err := reader.bytes()
			if err != nil {
				return containerHeader{}, err
			}
			switch string(key) {
			case "avro.schema":
				header.schema = value
			case "avro.codec":
				header.codec = string(value)
			}
		}
	}
	if len(body)-reader.offset < syncSize {
		return containerHeader{}, errors.New("no sync marker")
	}
	header.sync = body[reader.offset : reader.offset+syncSize]
	header.blocksAt = reader.offset + syncSize
	if header.schema == nil {
		return containerHeader{}, errors.New("no schema")
	}
	return header, nil
}

// snappyBlock is a snappy block's records: Avro's snappy blocks end in the big-endian CRC-32 of the decoded bytes.
func snappyBlock(block []byte) ([]byte, error) {
	if len(block) < 4 {
		return nil, errors.New("snappy block shorter than its checksum")
	}
	compressed, checksum := block[:len(block)-4], binary.BigEndian.Uint32(block[len(block)-4:])
	if size, ok := snappyDecodedLen(compressed); !ok || size > maxDecodedBlockBytes {
		return nil, fmt.Errorf("snappy block declares %d decoded bytes", size)
	}
	decoded, err := snappy.Decode(nil, compressed)
	if err != nil {
		return nil, err
	}
	if crc32.ChecksumIEEE(decoded) != checksum {
		return nil, errors.New("snappy block checksum does not hold")
	}
	return decoded, nil
}

// The primitive types a field is read as.
const (
	avroString = iota
	avroBytesType
	avroDouble
	avroFloat
	avroLong
	avroInt
	avroBoolean
	avroNull
)

var avroPrimitives = map[string]int{"string": avroString, "bytes": avroBytesType, "double": avroDouble, "float": avroFloat,
	"long": avroLong, "int": avroInt, "boolean": avroBoolean, "null": avroNull}

// basereportField is a field of a wide row: its name, its type, and, where it may be null, the branches of its union.
type basereportField struct {
	name     string
	kind     int
	branches []int
}

// basereportPlan is a compiled schema: the container record's fields before and after _value_, which are skipped, and
// the wide row's fields in order.
type basereportPlan struct {
	before, after []basereportField
	row           []basereportField
	timeIndex     int
	// saltIndex is the row's bk_salt of int or long, -1 where the schema has none: an unsalted table's.
	saltIndex int
	// labelOrder is the row's text fields that may be labels, by name.
	labelOrder []int
	// schema is what the schema says of its rows, one for the plan's life.
	schema *BasereportSchema
}

// The action a row field is read with.
const (
	actionSkip = iota
	actionLabel
	actionMetric
	actionTime
	actionSalt
)

// basereportPlans holds the compiled schemas by their text: a table's schema is fixed - two, salted and not - and the
// tables are few, so the bound is far above what a worker holds, and only stops a stream of schemas growing it.
var basereportPlans = struct {
	sync.Mutex
	plans map[string]*basereportPlan
}{plans: map[string]*basereportPlan{}}

const basereportPlansMax = 64

func basereportPlanOf(schema []byte) (*basereportPlan, error) {
	basereportPlans.Lock()
	plan, ok := basereportPlans.plans[string(schema)]
	basereportPlans.Unlock()
	if ok {
		return plan, nil
	}
	plan, err := compileBasereportPlan(schema)
	if err != nil {
		return nil, err
	}
	basereportPlans.Lock()
	if len(basereportPlans.plans) >= basereportPlansMax {
		basereportPlans.plans = map[string]*basereportPlan{}
	}
	basereportPlans.plans[string(schema)] = plan
	basereportPlans.Unlock()
	return plan, nil
}

type schemaField struct {
	Name string          `json:"name"`
	Type json.RawMessage `json:"type"`
}

func compileBasereportPlan(schema []byte) (*basereportPlan, error) {
	var top struct {
		Type   string        `json:"type"`
		Fields []schemaField `json:"fields"`
	}
	if err := json.Unmarshal(schema, &top); err != nil || top.Type != "record" {
		return nil, errors.New("the container's schema is not a record")
	}
	plan := &basereportPlan{timeIndex: -1, saltIndex: -1}
	seenValue := false
	for _, field := range top.Fields {
		if field.Name == batchField {
			var array struct {
				Type  string `json:"type"`
				Items struct {
					Type   string        `json:"type"`
					Fields []schemaField `json:"fields"`
				} `json:"items"`
			}
			if err := json.Unmarshal(field.Type, &array); err != nil || array.Type != "array" || array.Items.Type != "record" {
				return nil, fmt.Errorf("%s is not an array of records", batchField)
			}
			for _, rowField := range array.Items.Fields {
				compiled, err := compileField(rowField)
				if err != nil {
					return nil, err
				}
				if rowField.Name == basereportTimeField {
					if compiled.kind != avroLong || compiled.branches != nil {
						return nil, fmt.Errorf("%s is not a long", basereportTimeField)
					}
					plan.timeIndex = len(plan.row)
				}
				if rowField.Name == saltField && (compiled.kind == avroInt || compiled.kind == avroLong) {
					plan.saltIndex = len(plan.row)
				}
				plan.row = append(plan.row, compiled)
			}
			seenValue = true
			continue
		}
		compiled, err := compileField(field)
		if err != nil {
			return nil, err
		}
		if seenValue {
			plan.after = append(plan.after, compiled)
		} else {
			plan.before = append(plan.before, compiled)
		}
	}
	if !seenValue {
		return nil, fmt.Errorf("no %s", batchField)
	}
	if plan.timeIndex < 0 {
		return nil, fmt.Errorf("no %s", basereportTimeField)
	}
	for index, field := range plan.row {
		if field.kind == avroString && !basereportNotLabels[field.name] {
			plan.labelOrder = append(plan.labelOrder, index)
		}
	}
	sort.Slice(plan.labelOrder, func(left, right int) bool {
		return plan.row[plan.labelOrder[left]].name < plan.row[plan.labelOrder[right]].name
	})
	plan.schema = &BasereportSchema{MetricFields: []string{}}
	for _, field := range plan.row {
		if field.readsAsMetric() {
			plan.schema.MetricFields = append(plan.schema.MetricFields, field.name)
		}
	}
	sort.Strings(plan.schema.MetricFields)
	return plan, nil
}

// readsAsMetric is whether a row's field is a number every row has: what a referenced field is read as a metric from.
func (field basereportField) readsAsMetric() bool {
	return (field.kind == avroDouble || field.kind == avroFloat) && field.branches == nil
}

// compileField is a field of a primitive type, or of a union of one with null.
func compileField(field schemaField) (basereportField, error) {
	var name string
	if json.Unmarshal(field.Type, &name) == nil {
		kind, ok := avroPrimitives[name]
		if !ok || kind == avroNull {
			return basereportField{}, fmt.Errorf("field %s is of type %s", field.Name, name)
		}
		return basereportField{name: field.Name, kind: kind}, nil
	}
	var union []string
	if json.Unmarshal(field.Type, &union) != nil {
		return basereportField{}, fmt.Errorf("field %s is of a type this does not read", field.Name)
	}
	compiled := basereportField{name: field.Name, kind: -1}
	for _, branch := range union {
		kind, ok := avroPrimitives[branch]
		if !ok {
			return basereportField{}, fmt.Errorf("field %s has a branch of type %s", field.Name, branch)
		}
		if kind != avroNull {
			if compiled.kind >= 0 {
				return basereportField{}, fmt.Errorf("field %s is a union of two types", field.Name)
			}
			compiled.kind = kind
		}
		compiled.branches = append(compiled.branches, kind)
	}
	if compiled.kind < 0 {
		return basereportField{}, fmt.Errorf("field %s is null alone", field.Name)
	}
	return compiled, nil
}

// actions is how each row field is read for the fields referenced: a referenced double or float a metric, a text field
// a label where it may be one, dtEventTimeStamp the time, any other skipped. A referenced field that is no number, or
// may be null, cannot be read as a point.
func (plan *basereportPlan) actions(referenced func(string) bool) ([]int, error) {
	actions := make([]int, len(plan.row))
	for _, index := range plan.labelOrder {
		actions[index] = actionLabel
	}
	actions[plan.timeIndex] = actionTime
	if plan.saltIndex >= 0 {
		actions[plan.saltIndex] = actionSalt
	}
	for index, field := range plan.row {
		if index == plan.timeIndex || index == plan.saltIndex || referenced == nil || !referenced(field.name) {
			continue
		}
		if !field.readsAsMetric() {
			return nil, fmt.Errorf("referenced field %s is not a number every row has", field.name)
		}
		actions[index] = actionMetric
	}
	return actions, nil
}

// rowScratch is where a wide row's fields are read before its rows are made: its texts, which point into the message,
// its numbers, and which of them it has. One serves every wide row of a message, in turn.
type rowScratch struct {
	texts   [][]byte
	values  []float64
	present []bool
}

func (plan *basereportPlan) newScratch() *rowScratch {
	return &rowScratch{texts: make([][]byte, len(plan.row)), values: make([]float64, len(plan.row)), present: make([]bool, len(plan.row))}
}

// readRecord reads one kafkamsg record, its rows appended to rows.
func (plan *basereportPlan) readRecord(record *avroBytes, actions []int, scratch *rowScratch, rows []Row) ([]Row, error) {
	for _, field := range plan.before {
		if err := skipField(record, field); err != nil {
			return rows, err
		}
	}
	for {
		count, err := record.long()
		if err != nil {
			return rows, err
		}
		if count == 0 {
			break
		}
		if count < 0 {
			count = -count
			if _, err := record.long(); err != nil {
				return rows, err
			}
		}
		for ; count > 0; count-- {
			if rows, err = plan.readRow(record, actions, scratch, rows); err != nil {
				return rows, err
			}
		}
	}
	for _, field := range plan.after {
		if err := skipField(record, field); err != nil {
			return rows, err
		}
	}
	return rows, nil
}

// readRow reads one wide row into a row for each metric referenced.
func (plan *basereportPlan) readRow(record *avroBytes, actions []int, scratch *rowScratch, rows []Row) ([]Row, error) {
	texts, values, present := scratch.texts, scratch.values, scratch.present
	clear(present)
	var eventMs, saltValue int64
	salted := false
	metrics := 0
	for index, field := range plan.row {
		kind := field.kind
		if field.branches != nil {
			branch, err := record.long()
			if err != nil {
				return rows, err
			}
			if branch < 0 || int(branch) >= len(field.branches) {
				return rows, fmt.Errorf("field %s has no branch %d", field.name, branch)
			}
			if kind = field.branches[branch]; kind == avroNull {
				continue
			}
		}
		switch actions[index] {
		case actionLabel:
			text, err := record.bytes()
			if err != nil {
				return rows, err
			}
			texts[index], present[index] = text, len(text) > 0
		case actionMetric:
			value, err := readNumber(record, kind)
			if err != nil {
				return rows, err
			}
			values[index], present[index] = value, true
			metrics++
		case actionTime:
			value, err := record.long()
			if err != nil {
				return rows, err
			}
			eventMs, present[index] = value, true
		case actionSalt:
			value, err := record.long()
			if err != nil {
				return rows, err
			}
			saltValue, salted = value, true
		default:
			if err := skipKind(record, kind); err != nil {
				return rows, err
			}
		}
	}
	if metrics == 0 {
		return rows, nil
	}
	if !present[plan.timeIndex] {
		return rows, fmt.Errorf("a row without %s", basereportTimeField)
	}
	// Its rows' salt, one the wide row's rows share, made only for a wide row read into rows.
	var salt *int64
	if salted {
		kept := saltValue
		salt = &kept
	}
	labels := make([]Label, 0, len(plan.labelOrder))
	for _, index := range plan.labelOrder {
		if present[index] {
			labels = append(labels, Label{Name: plan.row[index].name, Value: string(texts[index])})
		}
	}
	for index := range plan.row {
		if actions[index] != actionMetric || !present[index] {
			continue
		}
		// The metric's name is the plan's own, which no reader of a row writes to.
		value, at := values[index], eventMs
		rows = append(rows, Row{Metric: &plan.row[index].name, Value: &value, EventTimeMs: &at, Labels: labels, Salt: salt})
	}
	return rows, nil
}

func readNumber(record *avroBytes, kind int) (float64, error) {
	switch kind {
	case avroDouble:
		if len(record.data)-record.offset < 8 {
			return 0, errors.New("double cut short")
		}
		value := math.Float64frombits(binary.LittleEndian.Uint64(record.data[record.offset:]))
		record.offset += 8
		return value, nil
	case avroFloat:
		if len(record.data)-record.offset < 4 {
			return 0, errors.New("float cut short")
		}
		value := math.Float32frombits(binary.LittleEndian.Uint32(record.data[record.offset:]))
		record.offset += 4
		return float64(value), nil
	}
	return 0, errors.New("not a number")
}

func skipField(record *avroBytes, field basereportField) error {
	kind := field.kind
	if field.branches != nil {
		branch, err := record.long()
		if err != nil {
			return err
		}
		if branch < 0 || int(branch) >= len(field.branches) {
			return fmt.Errorf("field %s has no branch %d", field.name, branch)
		}
		kind = field.branches[branch]
	}
	return skipKind(record, kind)
}

func skipKind(record *avroBytes, kind int) error {
	switch kind {
	case avroNull:
		return nil
	case avroString, avroBytesType:
		_, err := record.bytes()
		return err
	case avroLong, avroInt:
		_, err := record.long()
		return err
	case avroDouble:
		return record.skip(8)
	case avroFloat:
		return record.skip(4)
	case avroBoolean:
		return record.skip(1)
	}
	return fmt.Errorf("no type %d", kind)
}

func (b *avroBytes) skip(size int) error {
	if len(b.data)-b.offset < size {
		return errors.New("cut short")
	}
	b.offset += size
	return nil
}
