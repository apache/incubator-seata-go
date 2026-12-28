/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package parser

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
)

func TestProtobufUndoPreservesTimeAndBinaryColumns(t *testing.T) {
	local := time.FixedZone("UTC+8", 8*60*60)
	wantTime := time.Date(2026, 12, 28, 10, 20, 0, 0, local)
	wantBytes := []byte{0, 1, 255}
	log := &undo.BranchUndoLog{Logs: []undo.SQLUndoLog{{
		SQLType: types.SQLTypeDelete,
		BeforeImage: &types.RecordImage{Rows: []types.RowImage{{Columns: []types.ColumnImage{
			{ColumnName: "created_at", ColumnType: types.JDBCTypeTimestamp, Value: wantTime},
			{ColumnName: "payload", ColumnType: types.JDBCTypeVarBinary, Value: wantBytes},
		}}}},
	}}}
	data, err := (&ProtobufParser{}).Encode(log)
	require.NoError(t, err)
	decoded, err := (&ProtobufParser{}).Decode(data)
	require.NoError(t, err)
	columns := decoded.Logs[0].BeforeImage.Rows[0].Columns
	gotTime, ok := columns[0].Value.(time.Time)
	require.True(t, ok, "timestamp decoded as %T", columns[0].Value)
	require.True(t, gotTime.Equal(wantTime), "got %v, want %v", gotTime, wantTime)
	require.Equal(t, wantBytes, columns[1].Value)
}

func TestProtobufUndoPreservesBinaryColumn(t *testing.T) {
	want := []byte{0, 1, 255}
	log := &undo.BranchUndoLog{Logs: []undo.SQLUndoLog{{
		SQLType: types.SQLTypeDelete,
		BeforeImage: &types.RecordImage{Rows: []types.RowImage{{Columns: []types.ColumnImage{
			{ColumnName: "payload", ColumnType: types.JDBCTypeVarBinary, Value: want},
		}}}},
	}}}
	data, err := (&ProtobufParser{}).Encode(log)
	require.NoError(t, err)
	decoded, err := (&ProtobufParser{}).Decode(data)
	require.NoError(t, err)
	require.Equal(t, want, decoded.Logs[0].BeforeImage.Rows[0].Columns[0].Value)
}

func TestProtobufUndoKeepsLegacyTextValues(t *testing.T) {
	for _, test := range []struct {
		name       string
		columnType types.JDBCType
		value      string
	}{
		{name: "timestamp", columnType: types.JDBCTypeTimestamp, value: "2026-12-28 10:20:00"},
		{name: "binary", columnType: types.JDBCTypeVarBinary, value: "not-base64"},
	} {
		t.Run(test.name, func(t *testing.T) {
			encoded, err := convertInterfaceToAny(test.value)
			require.NoError(t, err)
			decoded, err := convertAnyToColumnValue(encoded, test.columnType)
			require.NoError(t, err)
			require.Equal(t, test.value, decoded)
		})
	}
}

func TestProtobufUndoKeepsNumericBitColumn(t *testing.T) {
	encoded, err := convertInterfaceToAny(int64(1))
	require.NoError(t, err)
	decoded, err := convertAnyToColumnValue(encoded, types.JDBCTypeBit)
	require.NoError(t, err)
	require.EqualValues(t, 1, decoded)
}

func TestProtobufGetName(t *testing.T) {
	assert.Equal(t, "protobuf", (&ProtobufParser{}).GetName())
}

func TestProtobufDefaultContext(t *testing.T) {
	assert.Equal(t, []byte{}, (&ProtobufParser{}).GetDefaultContent())
}

func TestProtobufEncodeDecode(t *testing.T) {
	TestCases := []struct {
		CaseName  string
		UndoLog   *undo.BranchUndoLog
		ExpectErr bool
	}{
		{
			CaseName: "pass",
			UndoLog: &undo.BranchUndoLog{
				Xid:      "123456",
				BranchID: 123456,
				Logs:     []undo.SQLUndoLog{},
			},
			ExpectErr: false,
		},
	}

	for _, Case := range TestCases {
		t.Run(Case.CaseName, func(t *testing.T) {
			parser := &ProtobufParser{}

			encodedBytes, err := parser.Encode(Case.UndoLog)
			if Case.ExpectErr {
				assert.NotNil(t, err)
				return
			}
			assert.Nil(t, err)

			decodedUndoLog, err := parser.Decode(encodedBytes)
			if Case.ExpectErr {
				assert.NotNil(t, err)
				return
			}
			assert.Nil(t, err)

			assert.Equal(t, Case.UndoLog.Xid, decodedUndoLog.Xid)
			assert.Equal(t, Case.UndoLog.BranchID, decodedUndoLog.BranchID)
			assert.Equal(t, len(Case.UndoLog.Logs), len(decodedUndoLog.Logs))
		})
	}
}

func TestConvertInterfaceToAnyAndBack(t *testing.T) {
	originalValue := map[string]interface{}{
		"key1": "value1",
		"key2": float64(123), // Use float64 to match JSON default behavior
		"key3": true,
	}

	anyValue, err := convertInterfaceToAny(originalValue)
	assert.NoError(t, err, "convertInterfaceToAny should not return an error")

	convertedValue, err := convertAnyToInterface(anyValue)
	assert.NoError(t, err, "convertAnyToInterface should not return an error")

	assert.Equal(t, originalValue, convertedValue, "The converted value should match the original")
}

func TestProtobufIntegerRoundTrip(t *testing.T) {
	columns := []types.ColumnImage{
		{ColumnType: types.JDBCTypeTinyInt, Value: int64(255)},
		{ColumnType: types.JDBCTypeSmallInt, Value: int64(65535)},
		{ColumnType: types.JDBCTypeInteger, Value: int64(4294967295)},
		{ColumnType: types.JDBCTypeBigInt, Value: int64(1 << 53)},
		{ColumnType: types.JDBCTypeBigInt, Value: int64(1<<53 + 1)},
		{ColumnType: types.JDBCTypeBigInt, Value: int64(1<<63 - 1)},
		{ColumnType: types.JDBCTypeBigInt, Value: uint64(1<<64 - 1)},
		{ColumnType: types.JDBCTypeBigInt, Value: nil},
	}
	undoLog := &undo.BranchUndoLog{
		Logs: []undo.SQLUndoLog{{
			BeforeImage: &types.RecordImage{Rows: []types.RowImage{{Columns: columns}}},
		}},
	}

	data, err := (&ProtobufParser{}).Encode(undoLog)
	assert.NoError(t, err)
	decoded, err := (&ProtobufParser{}).Decode(data)
	assert.NoError(t, err)

	actualColumns := decoded.Logs[0].BeforeImage.Rows[0].Columns
	for index, expected := range columns {
		assert.Equal(t, expected.Value, actualColumns[index].Value)
	}
}

func TestProtobufDecimalRoundTrip(t *testing.T) {
	values := []interface{}{
		"12345678901234567890.12345678901234567890",
		float64(13.37),
		nil,
	}
	columns := make([]types.ColumnImage, len(values))
	for index, value := range values {
		columns[index] = types.ColumnImage{ColumnType: types.JDBCTypeDecimal, Value: value}
	}
	undoLog := &undo.BranchUndoLog{Logs: []undo.SQLUndoLog{{
		BeforeImage: &types.RecordImage{Rows: []types.RowImage{{Columns: columns}}},
	}}}

	data, err := (&ProtobufParser{}).Encode(undoLog)
	assert.NoError(t, err)
	decoded, err := (&ProtobufParser{}).Decode(data)
	assert.NoError(t, err)

	actualColumns := decoded.Logs[0].BeforeImage.Rows[0].Columns
	for index, expected := range values {
		assert.Equal(t, expected, actualColumns[index].Value)
	}
}

func TestProtobufDecodeInvalidIntegerReturnsError(t *testing.T) {
	undoLog := &undo.BranchUndoLog{
		Logs: []undo.SQLUndoLog{{
			BeforeImage: &types.RecordImage{Rows: []types.RowImage{{Columns: []types.ColumnImage{{
				ColumnName: "id",
				ColumnType: types.JDBCTypeInteger,
				Value:      "invalid",
			}}}}},
		}},
	}

	data, err := (&ProtobufParser{}).Encode(undoLog)
	assert.NoError(t, err)
	decoded, err := (&ProtobufParser{}).Decode(data)
	assert.Error(t, err)
	assert.Nil(t, decoded)

	protoLog, err := ConvertToProto(undoLog)
	require.NoError(t, err)
	converted, err := ConvertToIntree(protoLog)
	assert.Error(t, err)
	assert.Nil(t, converted)
}

func TestProtobufEncodeInvalidValueReturnsError(t *testing.T) {
	undoLog := &undo.BranchUndoLog{
		Logs: []undo.SQLUndoLog{{
			AfterImage: &types.RecordImage{Rows: []types.RowImage{{Columns: []types.ColumnImage{{
				ColumnName: "amount",
				ColumnType: types.JDBCTypeDouble,
				Value:      math.Inf(1),
			}}}}},
		}},
	}

	data, err := (&ProtobufParser{}).Encode(undoLog)
	assert.Error(t, err)
	assert.Nil(t, data)

	protoLog, err := ConvertToProto(undoLog)
	assert.Error(t, err)
	assert.Nil(t, protoLog)
}

func TestProtobufParser_Interface(t *testing.T) {
	var parser UndoLogParser = &ProtobufParser{}
	assert.NotNil(t, parser)
	assert.Equal(t, "protobuf", parser.GetName())
	assert.Equal(t, []byte{}, parser.GetDefaultContent())
}

func TestProtobufDecode_InvalidData(t *testing.T) {
	parser := &ProtobufParser{}
	undoLog, err := parser.Decode([]byte("invalid protobuf data"))
	assert.NotNil(t, err)
	assert.Nil(t, undoLog)
}

func TestProtobufDecode_EmptyData(t *testing.T) {
	parser := &ProtobufParser{}
	undoLog, err := parser.Decode([]byte{})
	// Empty data decodes to empty BranchUndoLog (protobuf behavior)
	assert.NoError(t, err)
	assert.NotNil(t, undoLog)
	assert.Empty(t, undoLog.Xid)
	assert.Equal(t, uint64(0), undoLog.BranchID)
	assert.Empty(t, undoLog.Logs)
}

func TestProtobufEncode_Nil(t *testing.T) {
	parser := &ProtobufParser{}
	bytes, err := parser.Encode(nil)
	assert.NotNil(t, err)
	assert.Nil(t, bytes)
}
