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
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/golang/protobuf/ptypes/any"
	"github.com/golang/protobuf/ptypes/wrappers"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
)

type ProtobufParser struct {
}

// GetName get the name of parser
func (p *ProtobufParser) GetName() string {
	return "protobuf"
}

// GetDefaultContent get default content of this parser
func (p *ProtobufParser) GetDefaultContent() []byte {
	return []byte{}
}

// Encode branch undo log to byte array
func (p *ProtobufParser) Encode(branchUndoLog *undo.BranchUndoLog) ([]byte, error) {
	if branchUndoLog == nil {
		return nil, fmt.Errorf("branchUndoLog cannot be nil")
	}
	protoLog, err := ConvertToProto(branchUndoLog)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(protoLog)
}

// Decode byte array to branch undo log
func (p *ProtobufParser) Decode(data []byte) (*undo.BranchUndoLog, error) {
	branchUndoLog := &BranchUndoLog{}
	err := proto.Unmarshal(data, branchUndoLog)
	if err != nil {
		return nil, err
	}

	return ConvertToIntree(branchUndoLog)
}

func ConvertToProto(intreeLog *undo.BranchUndoLog) (*BranchUndoLog, error) {
	if intreeLog == nil {
		return nil, nil
	}
	protoLog := &BranchUndoLog{
		Xid:      intreeLog.Xid,
		BranchID: intreeLog.BranchID,
		Logs:     []*SQLUndoLog{},
	}
	for _, undolog := range intreeLog.Logs {
		protolog := &SQLUndoLog{
			SQLType:   SQLType(undolog.SQLType),
			TableName: undolog.TableName,
		}
		if undolog.TableMetaKey != nil {
			protolog.TableMetaKey = toProtoTableMetaKey(undolog.TableMetaKey)
		}

		if undolog.BeforeImage != nil {
			protolog.BeforeImage = &RecordImage{
				TableName: undolog.BeforeImage.TableName,
				SQLType:   SQLType(undolog.BeforeImage.SQLType),
				Rows:      []*RowImage{},
			}
			protolog.BeforeImage.TableMetaKey = toProtoTableMetaKey(undolog.BeforeImage.TableMetaKey)

			for _, row := range undolog.BeforeImage.Rows {
				protoRow := &RowImage{
					Columns: []*ColumnImage{},
				}

				for _, col := range row.Columns {
					anyValue, err := convertInterfaceToAny(col.GetActualValue())
					if err != nil {
						return nil, fmt.Errorf("convert before image column %q: %w", col.ColumnName, err)
					}

					protoCol := &ColumnImage{
						KeyType:    IndexType(col.KeyType),
						ColumnName: col.ColumnName,
						ColumnType: JDBCType(col.ColumnType),
						Value:      anyValue,
					}

					protoRow.Columns = append(protoRow.Columns, protoCol)
				}

				protolog.BeforeImage.Rows = append(protolog.BeforeImage.Rows, protoRow)
			}
		}

		if undolog.AfterImage != nil {
			protolog.AfterImage = &RecordImage{
				TableName: undolog.AfterImage.TableName,
				SQLType:   SQLType(undolog.AfterImage.SQLType),
				Rows:      []*RowImage{},
			}
			protolog.AfterImage.TableMetaKey = toProtoTableMetaKey(undolog.AfterImage.TableMetaKey)

			for _, row := range undolog.AfterImage.Rows {
				protoRow := &RowImage{
					Columns: []*ColumnImage{},
				}

				for _, col := range row.Columns {
					anyValue, err := convertInterfaceToAny(col.Value)
					if err != nil {
						return nil, fmt.Errorf("convert after image column %q: %w", col.ColumnName, err)
					}

					protoCol := &ColumnImage{
						KeyType:    IndexType(col.KeyType),
						ColumnName: col.ColumnName,
						ColumnType: JDBCType(col.ColumnType),
						Value:      anyValue,
					}

					protoRow.Columns = append(protoRow.Columns, protoCol)
				}

				protolog.AfterImage.Rows = append(protolog.AfterImage.Rows, protoRow)
			}
		}

		protoLog.Logs = append(protoLog.Logs, protolog)
	}
	return protoLog, nil
}

func ConvertToIntree(protoLog *BranchUndoLog) (*undo.BranchUndoLog, error) {
	intreeLog := &undo.BranchUndoLog{
		Xid:      protoLog.Xid,
		BranchID: protoLog.BranchID,
		Logs:     []undo.SQLUndoLog{},
	}

	for _, pbSqlLog := range protoLog.Logs {
		undoSqlLog := undo.SQLUndoLog{
			SQLType:      types.SQLType(pbSqlLog.SQLType),
			TableName:    pbSqlLog.TableName,
			TableMetaKey: fromProtoTableMetaKey(pbSqlLog.TableMetaKey),
		}

		if pbSqlLog.BeforeImage != nil {
			undoSqlLog.BeforeImage = &types.RecordImage{
				TableName:    pbSqlLog.BeforeImage.TableName,
				SQLType:      types.SQLType(pbSqlLog.BeforeImage.SQLType),
				Rows:         []types.RowImage{},
				TableMetaKey: fromProtoTableMetaKey(pbSqlLog.BeforeImage.TableMetaKey),
			}

			for _, pbRow := range pbSqlLog.BeforeImage.Rows {
				undoRow := types.RowImage{
					Columns: []types.ColumnImage{},
				}

				for _, pbCol := range pbRow.Columns {
					anyValue, err := convertAnyToColumnValue(pbCol.Value, types.JDBCType(pbCol.ColumnType))
					if err != nil {
						return nil, fmt.Errorf("convert before image column %q: %w", pbCol.ColumnName, err)
					}

					undoCol := types.ColumnImage{
						KeyType:    types.IndexType(pbCol.KeyType),
						ColumnName: pbCol.ColumnName,
						ColumnType: types.JDBCType(pbCol.ColumnType),
						Value:      anyValue,
					}

					undoRow.Columns = append(undoRow.Columns, undoCol)
				}

				undoSqlLog.BeforeImage.Rows = append(undoSqlLog.BeforeImage.Rows, undoRow)
			}
		}

		if pbSqlLog.AfterImage != nil {
			undoSqlLog.AfterImage = &types.RecordImage{
				TableName:    pbSqlLog.AfterImage.TableName,
				SQLType:      types.SQLType(pbSqlLog.AfterImage.SQLType),
				Rows:         []types.RowImage{},
				TableMetaKey: fromProtoTableMetaKey(pbSqlLog.AfterImage.TableMetaKey),
			}

			for _, pbRow := range pbSqlLog.AfterImage.Rows {
				undoRow := types.RowImage{
					Columns: []types.ColumnImage{},
				}

				for _, pbCol := range pbRow.Columns {
					anyValue, err := convertAnyToColumnValue(pbCol.Value, types.JDBCType(pbCol.ColumnType))
					if err != nil {
						return nil, fmt.Errorf("convert after image column %q: %w", pbCol.ColumnName, err)
					}

					undoCol := types.ColumnImage{
						KeyType:    types.IndexType(pbCol.KeyType),
						ColumnName: pbCol.ColumnName,
						ColumnType: types.JDBCType(pbCol.ColumnType),
						Value:      anyValue,
					}

					undoRow.Columns = append(undoRow.Columns, undoCol)
				}

				undoSqlLog.AfterImage.Rows = append(undoSqlLog.AfterImage.Rows, undoRow)
			}
		}

		intreeLog.Logs = append(intreeLog.Logs, undoSqlLog)
	}

	return intreeLog, nil
}

func toProtoTableMetaKey(key *types.TableMetaKey) *TableMetaKey {
	if key == nil {
		return nil
	}
	return &TableMetaKey{DBName: key.DBName, Schema: key.Schema, TableName: key.TableName}
}

func fromProtoTableMetaKey(key *TableMetaKey) *types.TableMetaKey {
	if key == nil {
		return nil
	}
	return &types.TableMetaKey{DBName: key.DBName, Schema: key.Schema, TableName: key.TableName}
}

func convertAnyToInterface(anyValue *any.Any) (interface{}, error) {
	var value interface{}
	bytesValue := &wrappers.BytesValue{}
	err := anypb.UnmarshalTo(anyValue, bytesValue, proto.UnmarshalOptions{})
	if err != nil {
		return value, err
	}
	uErr := json.Unmarshal(bytesValue.Value, &value)
	if uErr != nil {
		return value, uErr
	}
	return value, nil
}

func convertAnyToColumnValue(anyValue *any.Any, columnType types.JDBCType) (interface{}, error) {
	if anyValue == nil {
		return nil, nil
	}
	bytesValue := &wrappers.BytesValue{}
	if err := anypb.UnmarshalTo(anyValue, bytesValue, proto.UnmarshalOptions{}); err != nil {
		return nil, err
	}
	if bytes.Equal(bytesValue.Value, []byte("null")) {
		return nil, nil
	}
	if columnType == types.JDBCTypeDecimal {
		decoder := json.NewDecoder(bytes.NewReader(bytesValue.Value))
		decoder.UseNumber()
		var value interface{}
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		if decimal, ok := value.(string); ok {
			return decimal, nil
		}
		number, ok := value.(json.Number)
		if !ok {
			return nil, fmt.Errorf("invalid decimal value %T", value)
		}
		return strconv.ParseFloat(number.String(), 64)
	}

	switch columnType {
	case types.JDBCTypeTimestamp, types.JDBCTypeDate, types.JDBCTypeTime:
		var value string
		if err := json.Unmarshal(bytesValue.Value, &value); err != nil {
			return nil, err
		}
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return value, nil
		}
		return parsed, nil
	case types.JDBCTypeBinary, types.JDBCTypeVarBinary, types.JDBCTypeLongVarBinary, types.JDBCTypeBit:
		var value []byte
		if err := json.Unmarshal(bytesValue.Value, &value); err != nil {
			var text string
			if textErr := json.Unmarshal(bytesValue.Value, &text); textErr != nil {
				return nil, textErr
			}
			return text, nil
		}
		return value, nil
	case types.JDBCTypeReal, types.JDBCTypeDouble,
		types.JDBCTypeTinyInt, types.JDBCTypeSmallInt, types.JDBCTypeInteger, types.JDBCTypeBigInt:
		decoder := json.NewDecoder(bytes.NewReader(bytesValue.Value))
		decoder.UseNumber()
		var value json.Number
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		switch columnType {
		case types.JDBCTypeReal:
			parsed, err := strconv.ParseFloat(value.String(), 32)
			return float32(parsed), err
		case types.JDBCTypeDouble:
			return strconv.ParseFloat(value.String(), 64)
		case types.JDBCTypeTinyInt, types.JDBCTypeSmallInt, types.JDBCTypeInteger, types.JDBCTypeBigInt:
			parsed, err := strconv.ParseInt(value.String(), 10, 64)
			if err == nil {
				return parsed, nil
			}
			return strconv.ParseUint(value.String(), 10, 64)
		}
	}

	var value interface{}
	if err := json.Unmarshal(bytesValue.Value, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func convertInterfaceToAny(v interface{}) (*any.Any, error) {
	anyValue := &any.Any{}
	bytes, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	bytesValue := &wrappers.BytesValue{
		Value: bytes,
	}
	err = anypb.MarshalFrom(anyValue, bytesValue, proto.MarshalOptions{})
	return anyValue, err
}
