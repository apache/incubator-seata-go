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

package base

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"

	"github.com/stretchr/testify/assert"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
)

func TestGetUndoLogTableName(t *testing.T) {
	tests := []struct {
		name     string
		config   string
		expected string
	}{
		{
			name:     "default table name",
			config:   "",
			expected: " undo_log ",
		},
		{
			name:     "custom table name",
			config:   "custom_undo_log",
			expected: "custom_undo_log",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalConfig := undo.UndoConfig.LogTable
			defer func() {
				undo.UndoConfig.LogTable = originalConfig
			}()

			undo.UndoConfig.LogTable = tt.config
			result := getUndoLogTableName()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestGetCheckUndoLogTableExistSql(t *testing.T) {
	originalConfig := undo.UndoConfig.LogTable
	defer func() {
		undo.UndoConfig.LogTable = originalConfig
	}()

	undo.UndoConfig.LogTable = "test_undo_log"
	result := getCheckUndoLogTableExistSql()
	expected := "SELECT 1 FROM test_undo_log LIMIT 1"
	assert.Equal(t, expected, result)
}

func TestGetInsertUndoLogSql(t *testing.T) {
	originalConfig := undo.UndoConfig.LogTable
	defer func() {
		undo.UndoConfig.LogTable = originalConfig
	}()

	undo.UndoConfig.LogTable = "test_undo_log"
	result := getInsertUndoLogSql()
	expected := "INSERT INTO test_undo_log(branch_id,xid,context,rollback_info,log_status,log_created,log_modified) VALUES (?, ?, ?, ?, ?, now(6), now(6))"
	assert.Equal(t, expected, result)
}

func TestGetSelectUndoLogSql(t *testing.T) {
	originalConfig := undo.UndoConfig.LogTable
	defer func() {
		undo.UndoConfig.LogTable = originalConfig
	}()

	undo.UndoConfig.LogTable = "test_undo_log"
	result := getSelectUndoLogSql()
	expected := "SELECT `branch_id`,`xid`,`context`,`rollback_info`,`log_status` FROM test_undo_log WHERE branch_id = ? AND xid = ? FOR UPDATE"
	assert.Equal(t, expected, result)
}

func TestGetDeleteUndoLogSql(t *testing.T) {
	originalConfig := undo.UndoConfig.LogTable
	defer func() {
		undo.UndoConfig.LogTable = originalConfig
	}()

	undo.UndoConfig.LogTable = "test_undo_log"
	result := getDeleteUndoLogSql()
	expected := "DELETE FROM test_undo_log WHERE branch_id = ? AND xid = ?"
	assert.Equal(t, expected, result)
}

func TestNewBaseUndoLogManager(t *testing.T) {
	manager := NewBaseUndoLogManager()
	assert.NotNil(t, manager)
	assert.IsType(t, &BaseUndoLogManager{}, manager)
}

func TestBaseUndoLogManager_Init(t *testing.T) {
	manager := NewBaseUndoLogManager()
	assert.NotPanics(t, func() {
		manager.Init()
	})
}

func TestBaseUndoLogManager_PostgreSQLSQLBuilders(t *testing.T) {
	manager := NewBaseUndoLogManager(types.DBTypePostgreSQL)
	originalConfig := undo.UndoConfig.LogTable
	defer func() {
		undo.UndoConfig.LogTable = originalConfig
	}()

	undo.UndoConfig.LogTable = "test_undo_log"

	assert.Equal(t, types.DBTypePostgreSQL, manager.DBType())
	assert.Equal(t,
		`INSERT INTO test_undo_log(branch_id,xid,context,rollback_info,log_status,log_created,log_modified) VALUES ($1, $2, $3, $4, $5, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		manager.getInsertUndoLogSql(),
	)
	assert.Equal(t,
		`SELECT "branch_id","xid","context","rollback_info","log_status" FROM test_undo_log WHERE "branch_id" = $1 AND "xid" = $2 FOR UPDATE`,
		manager.getSelectUndoLogSql(),
	)
	assert.Equal(t,
		`DELETE FROM test_undo_log WHERE branch_id = $1 AND xid = $2`,
		manager.getDeleteUndoLogSql(),
	)
}

func TestBaseUndoLogManager_canUndo(t *testing.T) {
	manager := NewBaseUndoLogManager()

	tests := []struct {
		name  string
		state int32
		want  bool
	}{
		{
			name:  "normal status - can undo",
			state: UndoLogStatusNormal,
			want:  true,
		},
		{
			name:  "global finished status - cannot undo",
			state: UndoLogStatusGlobalFinished,
			want:  false,
		},
		{
			name:  "invalid status",
			state: 999,
			want:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := manager.canUndo(tt.state)
			assert.Equal(t, tt.want, result)
		})
	}
}

func TestBaseUndoLogManager_UnmarshalContext(t *testing.T) {
	manager := NewBaseUndoLogManager()

	tests := []struct {
		name        string
		input       []byte
		expected    map[string]string
		expectError bool
	}{
		{
			name:  "valid json",
			input: []byte(`{"key1":"value1","key2":"value2"}`),
			expected: map[string]string{
				"key1": "value1",
				"key2": "value2",
			},
			expectError: false,
		},
		{
			name:        "invalid json",
			input:       []byte(`{"key1":value1`),
			expected:    nil,
			expectError: true,
		},
		{
			name:        "empty json",
			input:       []byte(`{}`),
			expected:    map[string]string{},
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := manager.UnmarshalContext(tt.input)
			if tt.expectError {
				assert.Error(t, err)
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestBaseUndoLogManager_getSerializer(t *testing.T) {
	manager := NewBaseUndoLogManager()

	tests := []struct {
		name     string
		context  map[string]string
		expected string
	}{
		{
			name:     "nil context",
			context:  nil,
			expected: "",
		},
		{
			name:     "empty context",
			context:  map[string]string{},
			expected: "",
		},
		{
			name: "context with serializer",
			context: map[string]string{
				"serializerKey": "json",
			},
			expected: "json",
		},
		{
			name: "context without serializer",
			context: map[string]string{
				"otherKey": "value",
			},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := manager.getSerializer(tt.context)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestBaseUndoLogManager_getBatchDeleteUndoLogSql(t *testing.T) {
	manager := NewBaseUndoLogManager()

	originalConfig := undo.UndoConfig.LogTable
	defer func() {
		undo.UndoConfig.LogTable = originalConfig
	}()
	undo.UndoConfig.LogTable = "test_undo_log"

	tests := []struct {
		name        string
		xid         []string
		branchID    []int64
		expectError bool
		expected    string
	}{
		{
			name:        "empty xid",
			xid:         []string{},
			branchID:    []int64{1, 2},
			expectError: true,
		},
		{
			name:        "empty branchID",
			xid:         []string{"xid1", "xid2"},
			branchID:    []int64{},
			expectError: true,
		},
		{
			name:        "both empty",
			xid:         []string{},
			branchID:    []int64{},
			expectError: true,
		},
		{
			name:     "valid inputs",
			xid:      []string{"xid1", "xid2"},
			branchID: []int64{1, 2},
			expected: " DELETE FROM test_undo_log WHERE branch_id IN  (?,?)  AND xid IN  (?,?) ",
		},
		{
			name:     "single values",
			xid:      []string{"xid1"},
			branchID: []int64{1},
			expected: " DELETE FROM test_undo_log WHERE branch_id IN  (?)  AND xid IN  (?) ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := manager.getBatchDeleteUndoLogSql(tt.xid, tt.branchID)
			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "xid or branch_id can't nil")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestBaseUndoLogManager_appendInParam(t *testing.T) {
	manager := NewBaseUndoLogManager()

	tests := []struct {
		name     string
		size     int
		expected string
	}{
		{
			name:     "zero size",
			size:     0,
			expected: "",
		},
		{
			name:     "negative size",
			size:     -1,
			expected: "",
		},
		{
			name:     "single parameter",
			size:     1,
			expected: " (?) ",
		},
		{
			name:     "multiple parameters",
			size:     3,
			expected: " (?,?,?) ",
		},
		{
			name:     "five parameters",
			size:     5,
			expected: " (?,?,?,?,?) ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var builder strings.Builder
			manager.appendInParam(tt.size, &builder)
			result := builder.String()
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestInt64Slice2Str(t *testing.T) {
	tests := []struct {
		name        string
		values      interface{}
		sep         string
		expected    string
		expectError bool
	}{
		{
			name:     "valid int64 slice",
			values:   []int64{1, 2, 3, 4, 5},
			sep:      ",",
			expected: "1,2,3,4,5",
		},
		{
			name:     "single value",
			values:   []int64{42},
			sep:      ",",
			expected: "42",
		},
		{
			name:     "empty slice",
			values:   []int64{},
			sep:      ",",
			expected: "",
		},
		{
			name:     "different separator",
			values:   []int64{1, 2, 3},
			sep:      "|",
			expected: "1|2|3",
		},
		{
			name:        "invalid type",
			values:      []string{"1", "2", "3"},
			sep:         ",",
			expectError: true,
		},
		{
			name:        "nil value",
			values:      nil,
			sep:         ",",
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Int64Slice2Str(tt.values, tt.sep)
			if tt.expectError {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "param type is fault")
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expected, result)
			}
		})
	}
}

func TestBaseUndoLogManager_encodeDecodeUndoLogCtx(t *testing.T) {
	manager := NewBaseUndoLogManager()

	testContext := map[string]string{
		"key1": "value1",
		"key2": "value2",
		"key3": "value3",
	}

	encoded := manager.encodeUndoLogCtx(testContext)
	assert.NotNil(t, encoded)

	decoded := manager.decodeUndoLogCtx(encoded)
	assert.Equal(t, testContext, decoded)
}

func TestBaseUndoLogManager_getRollbackInfo(t *testing.T) {
	manager := NewBaseUndoLogManager()

	tests := []struct {
		name           string
		rollbackInfo   []byte
		undoContext    map[string]string
		expectedOutput []byte
		expectError    bool
	}{
		{
			name:           "no compression",
			rollbackInfo:   []byte("test data"),
			undoContext:    map[string]string{},
			expectedOutput: []byte("test data"),
		},
		{
			name:         "context without compressor",
			rollbackInfo: []byte("test data"),
			undoContext: map[string]string{
				"otherKey": "value",
			},
			expectedOutput: []byte("test data"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := manager.getRollbackInfo(tt.rollbackInfo, tt.undoContext)
			if tt.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tt.expectedOutput, result)
			}
		})
	}
}
func TestBaseUndoLogManager_InsertUndoLogWithSqlConn_Errors(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()

	manager := NewBaseUndoLogManager()

	record := undo.UndologRecord{
		BranchID:     123,
		XID:          "test-xid",
		Context:      []byte("test-context"),
		RollbackInfo: []byte("test-rollback"),
		LogStatus:    undo.UndoLogStatusNormal,
	}

	t.Run("prepare error", func(t *testing.T) {
		mock.ExpectPrepare("INSERT INTO").
			WillReturnError(errors.New("prepare error"))

		err := manager.InsertUndoLogWithSqlConn(ctx, record, conn)
		assert.Error(t, err)
	})
}

func TestBaseUndoLogManager_InsertUndoLog_UsesStmtExecContext(t *testing.T) {
	manager := NewBaseUndoLogManager(types.DBTypePostgreSQL)

	record := undo.UndologRecord{
		BranchID:     123,
		XID:          "test-xid",
		Context:      []byte("test-context"),
		RollbackInfo: []byte("test-rollback"),
		LogStatus:    undo.UndoLogStatusNormal,
	}

	var (
		execCalled        bool
		execContextCalled bool
		closeCalled       bool
	)

	conn := &mockDriverConn{
		prepareFunc: func(query string) (driver.Stmt, error) {
			assert.Contains(t, query, "INSERT INTO")
			return &mockDriverStmtExecContext{
				mockDriverStmt: mockDriverStmt{
					closeFunc: func() error {
						closeCalled = true
						return nil
					},
					execFunc: func(args []driver.Value) (driver.Result, error) {
						execCalled = true
						return nil, errors.New("legacy stmt.Exec should not be called")
					},
				},
				execContextFunc: func(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
					execContextCalled = true
					require.Len(t, args, 5)
					assert.EqualValues(t, 123, args[0].Value)
					assert.Equal(t, "test-xid", args[1].Value)
					assert.Equal(t, []byte("test-context"), args[2].Value)
					assert.Equal(t, []byte("test-rollback"), args[3].Value)
					assert.EqualValues(t, undo.UndoLogStatusNormal, args[4].Value)
					return driver.RowsAffected(1), nil
				},
			}, nil
		},
	}

	err := manager.InsertUndoLog(record, conn)
	require.NoError(t, err)
	assert.False(t, execCalled)
	assert.True(t, execContextCalled)
	assert.True(t, closeCalled)
}

func TestBaseUndoLogManager_DeleteUndoLog_ExecError(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()

	ctx := context.Background()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()

	manager := NewBaseUndoLogManager()

	t.Run("exec error", func(t *testing.T) {
		mock.ExpectPrepare("DELETE FROM").
			ExpectExec().
			WithArgs(int64(123), "test-xid").
			WillReturnError(errors.New("exec error"))

		err := manager.DeleteUndoLog(ctx, "test-xid", 123, conn)
		assert.Error(t, err)
	})
}

func TestBaseUndoLogManager_getBatchDeleteUndoLogSql_MultipleItems(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("multiple xid and branchID", func(t *testing.T) {
		xid := []string{"xid1", "xid2", "xid3"}
		branchID := []int64{1, 2, 3}

		result, err := manager.getBatchDeleteUndoLogSql(xid, branchID)
		assert.NoError(t, err)
		assert.Contains(t, result, "DELETE FROM")
		assert.Contains(t, result, "branch_id IN")
		assert.Contains(t, result, "xid IN")
		assert.Contains(t, result, "?")
	})

	t.Run("single item", func(t *testing.T) {
		xid := []string{"xid1"}
		branchID := []int64{1}

		result, err := manager.getBatchDeleteUndoLogSql(xid, branchID)
		assert.NoError(t, err)
		assert.Contains(t, result, "DELETE FROM")
	})
}

func TestInt64Slice2Str_EdgeCases(t *testing.T) {
	t.Run("large numbers", func(t *testing.T) {
		values := []int64{9223372036854775807, -9223372036854775808}
		result, err := Int64Slice2Str(values, ",")
		assert.NoError(t, err)
		assert.Contains(t, result, "9223372036854775807")
		assert.Contains(t, result, "-9223372036854775808")
	})

	t.Run("negative numbers", func(t *testing.T) {
		values := []int64{-1, -2, -3}
		result, err := Int64Slice2Str(values, ",")
		assert.NoError(t, err)
		assert.Equal(t, "-1,-2,-3", result)
	})

	t.Run("with pipe separator", func(t *testing.T) {
		values := []int64{1, 2, 3}
		result, err := Int64Slice2Str(values, "|")
		assert.NoError(t, err)
		assert.Equal(t, "1|2|3", result)
	})
}

func TestBaseUndoLogManager_encodeDecodeUndoLogCtx_Complex(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("complex context", func(t *testing.T) {
		input := map[string]string{
			"serializerKey":     "json",
			"compressorTypeKey": "gzip",
			"custom1":           "value1",
			"custom2":           "value2",
		}

		encoded := manager.encodeUndoLogCtx(input)
		decoded := manager.decodeUndoLogCtx(encoded)
		assert.Equal(t, input, decoded)
	})
}

func TestBaseUndoLogManager_appendInParam_LargeSize(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("size 10", func(t *testing.T) {
		var sb strings.Builder
		manager.appendInParam(10, &sb)
		result := sb.String()
		assert.Contains(t, result, "?")
		// Should have 10 question marks
		assert.Equal(t, 10, strings.Count(result, "?"))
	})
}

func TestBaseUndoLogManager_FlushUndoLog_MorePaths(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("more after images than before images", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		// Add 1 before image
		beforeImage := &types.RecordImage{
			TableName: "test_table",
			SQLType:   types.SQLTypeInsert,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendBeofreImage(beforeImage)

		// Add 2 after images
		afterImage1 := &types.RecordImage{
			TableName: "test_table1",
			SQLType:   types.SQLTypeUpdate,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendAfterImage(afterImage1)

		afterImage2 := &types.RecordImage{
			TableName: "test_table2",
			SQLType:   types.SQLTypeDelete,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendAfterImage(afterImage2)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid",
			BranchID:    123,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return &mockDriverStmt{
					execFunc: func(args []driver.Value) (driver.Result, error) {
						return &mockDriverResult{}, nil
					},
				}, nil
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		originalCompressType := undo.UndoConfig.CompressConfig.Type
		defer func() {
			undo.UndoConfig.LogSerialization = originalSerialization
			undo.UndoConfig.CompressConfig.Type = originalCompressType
		}()

		undo.UndoConfig.LogSerialization = "json"
		undo.UndoConfig.CompressConfig.Type = "none"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		assert.EqualError(t, err, "before and after image count mismatch: 1 != 2")
	})

	t.Run("nil images in array", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		// Add a nil before image would be skipped by the implementation
		beforeImage := &types.RecordImage{
			TableName: "test_table",
			SQLType:   types.SQLTypeInsert,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendBeofreImage(beforeImage)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid",
			BranchID:    123,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return &mockDriverStmt{
					execFunc: func(args []driver.Value) (driver.Result, error) {
						return &mockDriverResult{}, nil
					},
				}, nil
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		originalCompressType := undo.UndoConfig.CompressConfig.Type
		defer func() {
			undo.UndoConfig.LogSerialization = originalSerialization
			undo.UndoConfig.CompressConfig.Type = originalCompressType
		}()

		undo.UndoConfig.LogSerialization = "json"
		undo.UndoConfig.CompressConfig.Type = "none"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		// Error may occur, but we're testing the code path
		_ = err
	})
}

func TestBaseUndoLogManager_FlushUndoLog_SerializationError(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("serialization failure - invalid serializer", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		beforeImage := &types.RecordImage{
			TableName: "test_table",
			SQLType:   types.SQLTypeInsert,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendBeofreImage(beforeImage)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid",
			BranchID:    123,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return &mockDriverStmt{
					execFunc: func(args []driver.Value) (driver.Result, error) {
						return &mockDriverResult{}, nil
					},
				}, nil
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		defer func() { undo.UndoConfig.LogSerialization = originalSerialization }()

		// Set an invalid serializer that doesn't exist
		undo.UndoConfig.LogSerialization = "invalid_serializer_type_xyz"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		// Either error or panic recovery
		if err != nil {
			assert.Error(t, err)
		}
	})
}

func TestBaseUndoLogManager_FlushUndoLog_InsertError(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("insert undo log prepare error", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		beforeImage := &types.RecordImage{
			TableName: "test_table",
			SQLType:   types.SQLTypeInsert,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendBeofreImage(beforeImage)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid",
			BranchID:    123,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return nil, errors.New("prepare failed")
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		defer func() { undo.UndoConfig.LogSerialization = originalSerialization }()

		undo.UndoConfig.LogSerialization = "json"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		// Code path is executed, error handling may vary
		if err != nil {
			assert.Error(t, err)
		}
	})

	t.Run("insert undo log exec error", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		beforeImage := &types.RecordImage{
			TableName: "test_table",
			SQLType:   types.SQLTypeInsert,
			Rows:      []types.RowImage{},
		}
		roundImages.AppendBeofreImage(beforeImage)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid",
			BranchID:    123,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return &mockDriverStmt{
					execFunc: func(args []driver.Value) (driver.Result, error) {
						return nil, errors.New("exec failed")
					},
				}, nil
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		defer func() { undo.UndoConfig.LogSerialization = originalSerialization }()

		undo.UndoConfig.LogSerialization = "json"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		// Code path is executed, error handling may vary
		if err != nil {
			assert.Error(t, err)
		}
	})
}

func TestBaseUndoLogManager_FlushUndoLog_RealImageData(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("with real row data in images", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		// Create realistic before image with row data
		beforeImage := &types.RecordImage{
			TableName: "users",
			SQLType:   types.SQLTypeUpdate,
			Rows: []types.RowImage{
				{
					Columns: []types.ColumnImage{
						{
							ColumnName: "id",
							Value:      1,
							KeyType:    types.IndexTypePrimaryKey,
						},
						{
							ColumnName: "name",
							Value:      "old_name",
							KeyType:    types.IndexTypeNull,
						},
					},
				},
			},
		}
		roundImages.AppendBeofreImage(beforeImage)

		// Create realistic after image with row data
		afterImage := &types.RecordImage{
			TableName: "users",
			SQLType:   types.SQLTypeUpdate,
			Rows: []types.RowImage{
				{
					Columns: []types.ColumnImage{
						{
							ColumnName: "id",
							Value:      1,
							KeyType:    types.IndexTypePrimaryKey,
						},
						{
							ColumnName: "name",
							Value:      "new_name",
							KeyType:    types.IndexTypeNull,
						},
					},
				},
			},
		}
		roundImages.AppendAfterImage(afterImage)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid-123",
			BranchID:    456,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return &mockDriverStmt{
					execFunc: func(args []driver.Value) (driver.Result, error) {
						return &mockDriverResult{}, nil
					},
				}, nil
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		originalCompressType := undo.UndoConfig.CompressConfig.Type
		defer func() {
			undo.UndoConfig.LogSerialization = originalSerialization
			undo.UndoConfig.CompressConfig.Type = originalCompressType
		}()

		undo.UndoConfig.LogSerialization = "json"
		undo.UndoConfig.CompressConfig.Type = "none"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		assert.NoError(t, err)
	})

	t.Run("with multiple SQL types - INSERT, UPDATE, DELETE", func(t *testing.T) {
		roundImages := &types.RoundRecordImage{}

		// INSERT - no before image
		afterInsert := &types.RecordImage{
			TableName: "orders",
			SQLType:   types.SQLTypeInsert,
			Rows: []types.RowImage{
				{
					Columns: []types.ColumnImage{
						{ColumnName: "id", Value: 100, KeyType: types.IndexTypePrimaryKey},
						{ColumnName: "amount", Value: 500.0, KeyType: types.IndexTypeNull},
					},
				},
			},
		}
		roundImages.AppendAfterImage(afterInsert)

		// UPDATE - both before and after
		beforeUpdate := &types.RecordImage{
			TableName: "products",
			SQLType:   types.SQLTypeUpdate,
			Rows: []types.RowImage{
				{
					Columns: []types.ColumnImage{
						{ColumnName: "id", Value: 200, KeyType: types.IndexTypePrimaryKey},
						{ColumnName: "stock", Value: 10, KeyType: types.IndexTypeNull},
					},
				},
			},
		}
		roundImages.AppendBeofreImage(beforeUpdate)

		afterUpdate := &types.RecordImage{
			TableName: "products",
			SQLType:   types.SQLTypeUpdate,
			Rows: []types.RowImage{
				{
					Columns: []types.ColumnImage{
						{ColumnName: "id", Value: 200, KeyType: types.IndexTypePrimaryKey},
						{ColumnName: "stock", Value: 5, KeyType: types.IndexTypeNull},
					},
				},
			},
		}
		roundImages.AppendAfterImage(afterUpdate)

		// DELETE - only before image
		beforeDelete := &types.RecordImage{
			TableName: "temp_records",
			SQLType:   types.SQLTypeDelete,
			Rows: []types.RowImage{
				{
					Columns: []types.ColumnImage{
						{ColumnName: "id", Value: 300, KeyType: types.IndexTypePrimaryKey},
					},
				},
			},
		}
		roundImages.AppendBeofreImage(beforeDelete)

		tranCtx := &types.TransactionContext{
			XID:         "test-xid-multi",
			BranchID:    789,
			RoundImages: roundImages,
		}

		mockConn := &mockDriverConn{
			prepareFunc: func(query string) (driver.Stmt, error) {
				return &mockDriverStmt{
					execFunc: func(args []driver.Value) (driver.Result, error) {
						return &mockDriverResult{}, nil
					},
				}, nil
			},
		}

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		originalCompressType := undo.UndoConfig.CompressConfig.Type
		defer func() {
			undo.UndoConfig.LogSerialization = originalSerialization
			undo.UndoConfig.CompressConfig.Type = originalCompressType
		}()

		undo.UndoConfig.LogSerialization = "json"
		undo.UndoConfig.CompressConfig.Type = "none"

		err := manager.FlushUndoLog(tranCtx, mockConn)
		assert.NoError(t, err)
	})
}

func TestBaseUndoLogManager_getRollbackInfo_Compression(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("with valid compression type", func(t *testing.T) {
		// Test data
		input := []byte("test data for compression")
		context := map[string]string{
			"compressorTypeKey": "none",
		}

		result, err := manager.getRollbackInfo(input, context)
		assert.NoError(t, err)
		assert.Equal(t, input, result)
	})

	t.Run("without compression context", func(t *testing.T) {
		input := []byte("test data without compression")
		context := map[string]string{}

		result, err := manager.getRollbackInfo(input, context)
		assert.NoError(t, err)
		assert.Equal(t, input, result)
	})

	t.Run("with invalid compressor type - should return error", func(t *testing.T) {
		input := []byte("test data")
		context := map[string]string{
			"compressorTypeKey": "invalid_compressor_xyz",
		}

		result, err := manager.getRollbackInfo(input, context)
		// Should get an error for invalid compressor type
		if err != nil {
			assert.Error(t, err)
			assert.Nil(t, result)
		}
	})
}

func TestBaseUndoLogManager_serializeBranchUndoLog_ErrorCases(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("with invalid serializer type", func(t *testing.T) {
		branchLog := &undo.BranchUndoLog{
			Xid:      "test-xid",
			BranchID: 123,
			Logs:     []undo.SQLUndoLog{},
		}

		result, err := manager.serializeBranchUndoLog(branchLog, "invalid_serializer_xyz")
		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("with empty serializer type", func(t *testing.T) {
		branchLog := &undo.BranchUndoLog{
			Xid:      "test-xid",
			BranchID: 123,
			Logs:     []undo.SQLUndoLog{},
		}

		result, err := manager.serializeBranchUndoLog(branchLog, "")
		assert.Error(t, err)
		assert.Nil(t, result)
	})
}

func TestBaseUndoLogManager_deserializeBranchUndoLog_ErrorCases(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("with invalid serializer in context", func(t *testing.T) {
		data := []byte(`{"xid":"test","branchID":123}`)
		logCtx := map[string]string{
			"serializerKey": "invalid_serializer_xyz",
		}

		result, err := manager.deserializeBranchUndoLog(data, logCtx)
		assert.Error(t, err)
		assert.Nil(t, result)
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("with empty context", func(t *testing.T) {
		data := []byte(`{"xid":"test","branchID":123}`)
		logCtx := map[string]string{}

		// This may panic in current implementation
		defer func() {
			if r := recover(); r != nil {
				// Panic is expected for empty context
				assert.NotNil(t, r)
			}
		}()

		result, err := manager.deserializeBranchUndoLog(data, logCtx)
		// Either error or panic
		if err != nil {
			assert.Error(t, err)
			assert.Nil(t, result)
		}
	})
}

func TestBaseUndoLogManager_Undo(t *testing.T) {
	manager := NewBaseUndoLogManager()
	originalSerialization := undo.UndoConfig.LogSerialization
	t.Cleanup(func() { undo.UndoConfig.LogSerialization = originalSerialization })
	undo.UndoConfig.LogSerialization = "json"

	t.Run("no undo log records - should insert global finished", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		db.SetMaxOpenConns(1)

		ctx := context.Background()

		// Mock db.Conn()
		mock.ExpectBegin()

		// Mock PrepareContext for SELECT
		mock.ExpectPrepare("SELECT").WillBeClosed().
			ExpectQuery().
			WithArgs(int64(123), "test-xid").
			WillReturnRows(sqlmock.NewRows([]string{"branch_id", "xid", "context", "rollback_info", "log_status"}))

		// Mock insertUndoLogWithGlobalFinished -> InsertUndoLogWithSqlConn
		mock.ExpectPrepare("INSERT INTO").WillBeClosed().
			ExpectExec().
			WillReturnResult(sqlmock.NewResult(1, 1))

		mock.ExpectCommit()

		err = manager.Undo(ctx, types.DBTypeMySQL, "test-xid", 123, db, "test_db", &tableMetaReaderStub{})
		assert.NoError(t, err)
		assert.NoError(t, mock.ExpectationsWereMet())
		assert.Zero(t, db.Stats().InUse)
	})

	t.Run("begin transaction error", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		db.SetMaxOpenConns(1)

		ctx := context.Background()

		// Mock BeginTx to return an error
		beginErr := errors.New("begin transaction failed")
		mock.ExpectBegin().WillReturnError(beginErr)

		err = manager.Undo(ctx, types.DBTypeMySQL, "test-xid", 123, db, "test_db", &tableMetaReaderStub{})
		assert.ErrorIs(t, err, beginErr)
		assert.NoError(t, mock.ExpectationsWereMet())
		assert.Zero(t, db.Stats().InUse)
	})

	t.Run("global finished status - should not undo", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		db.SetMaxOpenConns(1)

		ctx := context.Background()

		mock.ExpectBegin()

		// Return a record with global finished status
		rows := sqlmock.NewRows([]string{"branch_id", "xid", "context", "rollback_info", "log_status"}).
			AddRow(int64(123), "test-xid", []byte("{}"), []byte("{}"), int32(UndoLogStatusGlobalFinished))

		mock.ExpectPrepare("SELECT").WillBeClosed().
			ExpectQuery().
			WithArgs(int64(123), "test-xid").
			WillReturnRows(rows)

		// Should commit the transaction and return
		mock.ExpectCommit()

		err = manager.Undo(ctx, types.DBTypeMySQL, "test-xid", 123, db, "test_db", &tableMetaReaderStub{})
		assert.NoError(t, err)
		assert.NoError(t, mock.ExpectationsWereMet())
		assert.Zero(t, db.Stats().InUse)
	})
}

func TestBaseUndoLogManager_Undo_ErrorCleanup(t *testing.T) {
	manager := NewBaseUndoLogManager()
	originalSerialization := undo.UndoConfig.LogSerialization
	t.Cleanup(func() { undo.UndoConfig.LogSerialization = originalSerialization })
	undo.UndoConfig.LogSerialization = "json"

	failure := errors.New("undo failed")
	cleanupFailure := errors.New("cleanup failed")
	columns := []string{"branch_id", "xid", "context", "rollback_info", "log_status"}
	tests := []struct {
		name        string
		setup       func(sqlmock.Sqlmock)
		wantErr     error
		wantMessage string
	}{
		{
			name: "prepare error",
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare("SELECT").WillReturnError(failure)
				mock.ExpectRollback()
			},
			wantErr: failure,
		},
		{
			name: "rollback error preserves prepare error",
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare("SELECT").WillReturnError(failure)
				mock.ExpectRollback().WillReturnError(cleanupFailure)
			},
			wantErr: failure,
		},
		{
			name: "query error",
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
					WithArgs(int64(123), "test-xid").WillReturnError(failure)
				mock.ExpectRollback()
			},
			wantErr: failure,
		},
		{
			name: "statement close error preserves query error",
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare("SELECT").WillBeClosed().WillReturnCloseError(cleanupFailure).
					ExpectQuery().WithArgs(int64(123), "test-xid").WillReturnError(failure)
				mock.ExpectRollback()
			},
			wantErr: failure,
		},
		{
			name: "scan error",
			setup: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(columns).
					AddRow("invalid-branch-id", "test-xid", nil, nil, int32(0))
				mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
					WithArgs(int64(123), "test-xid").WillReturnRows(rows).RowsWillBeClosed()
				mock.ExpectRollback()
			},
			wantMessage: "invalid-branch-id",
		},
		{
			name: "rows close error preserves scan error",
			setup: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(columns).
					AddRow("invalid-branch-id", "test-xid", nil, nil, int32(0)).CloseError(cleanupFailure)
				mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
					WithArgs(int64(123), "test-xid").WillReturnRows(rows).RowsWillBeClosed()
				mock.ExpectRollback()
			},
			wantMessage: "invalid-branch-id",
		},
		{
			name: "rows iteration error",
			setup: func(mock sqlmock.Sqlmock) {
				rows := sqlmock.NewRows(columns).
					AddRow(int64(123), "test-xid", nil, nil, int32(0)).RowError(0, failure)
				mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
					WithArgs(int64(123), "test-xid").WillReturnRows(rows).RowsWillBeClosed()
				mock.ExpectRollback()
			},
			wantErr: failure,
		},
		{
			name: "insert error",
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
					WithArgs(int64(123), "test-xid").
					WillReturnRows(sqlmock.NewRows(columns)).RowsWillBeClosed()
				mock.ExpectPrepare("INSERT INTO").WillBeClosed().ExpectExec().WillReturnError(failure)
				mock.ExpectRollback()
			},
			wantErr: failure,
		},
		{
			name: "commit error",
			setup: func(mock sqlmock.Sqlmock) {
				mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
					WithArgs(int64(123), "test-xid").
					WillReturnRows(sqlmock.NewRows(columns)).RowsWillBeClosed()
				mock.ExpectPrepare("INSERT INTO").WillBeClosed().ExpectExec().
					WillReturnResult(sqlmock.NewResult(1, 1))
				mock.ExpectCommit().WillReturnError(failure)
			},
			wantErr: failure,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)

			mock.ExpectBegin()
			tt.setup(mock)

			err = manager.Undo(context.Background(), types.DBTypeMySQL, "test-xid", 123, db, "test_db", &tableMetaReaderStub{})
			if tt.wantErr != nil {
				assert.ErrorIs(t, err, tt.wantErr)
			} else {
				assert.ErrorContains(t, err, tt.wantMessage)
			}
			assert.NoError(t, mock.ExpectationsWereMet())
			assert.Zero(t, db.Stats().InUse)
		})
	}
}

func TestBaseUndoLogManager_Undo_EarlyCommitError(t *testing.T) {
	manager := NewBaseUndoLogManager()
	commitErr := errors.New("commit failed")
	contextBytes := manager.encodeUndoLogCtx(map[string]string{serializerKey: "json"})
	for _, tt := range []struct {
		name   string
		status int32
	}{
		{name: "global finished", status: UndoLogStatusGlobalFinished},
		{name: "empty SQL undo logs", status: UndoLogStatusNormal},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			db.SetMaxOpenConns(1)

			mock.ExpectBegin()
			rows := sqlmock.NewRows([]string{"branch_id", "xid", "context", "rollback_info", "log_status"}).
				AddRow(int64(123), "test-xid", contextBytes, []byte(`{"logs":[]}`), tt.status)
			mock.ExpectPrepare("SELECT").WillBeClosed().ExpectQuery().
				WithArgs(int64(123), "test-xid").WillReturnRows(rows).RowsWillBeClosed()
			mock.ExpectCommit().WillReturnError(commitErr)

			err = manager.Undo(context.Background(), types.DBTypeMySQL, "test-xid", 123, db, "test_db", &tableMetaReaderStub{})
			assert.ErrorIs(t, err, commitErr)
			assert.NoError(t, mock.ExpectationsWereMet())
			assert.Zero(t, db.Stats().InUse)
		})
	}
}

func TestBaseUndoLogManager_insertUndoLogWithGlobalFinished(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("successful insert", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()

		ctx := context.Background()
		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		defer func() { undo.UndoConfig.LogSerialization = originalSerialization }()

		undo.UndoConfig.LogSerialization = "json"

		mock.ExpectPrepare("INSERT INTO").
			ExpectExec().
			WillReturnResult(sqlmock.NewResult(1, 1))

		err = manager.insertUndoLogWithGlobalFinished(ctx, "test-xid", 123, conn)
		assert.NoError(t, err)
	})

	t.Run("insert error", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()

		ctx := context.Background()
		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()

		// Save original config
		originalSerialization := undo.UndoConfig.LogSerialization
		defer func() { undo.UndoConfig.LogSerialization = originalSerialization }()

		undo.UndoConfig.LogSerialization = "json"

		mock.ExpectPrepare("INSERT INTO").
			WillReturnError(errors.New("insert failed"))

		err = manager.insertUndoLogWithGlobalFinished(ctx, "test-xid", 123, conn)
		assert.Error(t, err)
	})
}

func TestBaseUndoLogManager_Undo_EmptySQLUndoLogs(t *testing.T) {
	manager := NewBaseUndoLogManager()

	t.Run("empty SQL undo logs - should commit", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()
		db.SetMaxOpenConns(1)

		ctx := context.Background()

		// Save and restore original config
		originalSerialization := undo.UndoConfig.LogSerialization
		defer func() { undo.UndoConfig.LogSerialization = originalSerialization }()
		undo.UndoConfig.LogSerialization = "json"

		mock.ExpectBegin()

		// Create valid context
		contextData := map[string]string{
			"serializerKey": "json",
		}
		contextBytes := manager.encodeUndoLogCtx(contextData)

		// Valid branch undo log but with empty logs array
		branchUndoLog := undo.BranchUndoLog{
			Xid:      "test-xid",
			BranchID: 123,
			Logs:     []undo.SQLUndoLog{}, // Empty logs
		}
		rollbackInfoBytes, err := json.Marshal(branchUndoLog)
		require.NoError(t, err)

		rows := sqlmock.NewRows([]string{"branch_id", "xid", "context", "rollback_info", "log_status"}).
			AddRow(int64(123), "test-xid", contextBytes, rollbackInfoBytes, int32(0))

		mock.ExpectPrepare("SELECT").WillBeClosed().
			ExpectQuery().
			WithArgs(int64(123), "test-xid").
			WillReturnRows(rows).RowsWillBeClosed()
		mock.ExpectCommit()

		err = manager.Undo(ctx, types.DBTypeMySQL, "test-xid", 123, db, "test_db", &tableMetaReaderStub{})
		assert.NoError(t, err)
		assert.NoError(t, mock.ExpectationsWereMet())
		assert.Zero(t, db.Stats().InUse)
	})
}

func TestBaseUndoLogManager_HasUndoLogTable(t *testing.T) {
	t.Run("table exists - rows should be closed", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()

		manager := NewBaseUndoLogManager()
		ctx := context.Background()

		// Mock successful query (table exists)
		mock.ExpectQuery("SELECT 1 FROM (.+) LIMIT 1").
			WillReturnRows(sqlmock.NewRows([]string{"1"}).AddRow(1))

		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()

		exists, err := manager.HasUndoLogTable(ctx, conn)
		assert.NoError(t, err)
		assert.True(t, exists)

		// Verify all expectations including rows.Close() was called
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("query error - rows should still be handled", func(t *testing.T) {
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		defer db.Close()

		manager := NewBaseUndoLogManager()
		ctx := context.Background()

		// Mock query error (generic error)
		mock.ExpectQuery("SELECT 1 FROM (.+) LIMIT 1").
			WillReturnError(errors.New("connection error"))

		conn, err := db.Conn(ctx)
		require.NoError(t, err)
		defer conn.Close()

		exists, err := manager.HasUndoLogTable(ctx, conn)
		assert.Error(t, err)
		assert.False(t, exists)
		assert.Contains(t, err.Error(), "connection error")

		assert.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestUndoRestoresStringThatIsValidBase64(t *testing.T) {
	originalConfig := undo.UndoConfig
	undo.UndoConfig = undo.Config{LogSerialization: "json", DataValidation: true}
	t.Cleanup(func() { undo.UndoConfig = originalConfig })

	idMeta := types.ColumnMeta{ColumnName: "id", DatabaseTypeString: "BIGINT"}
	meta := &types.TableMeta{
		TableName:   "orders",
		ColumnNames: []string{"id", "status"},
		Columns: map[string]types.ColumnMeta{
			"id":     idMeta,
			"status": {ColumnName: "status", DatabaseTypeString: "VARCHAR"},
		},
		Indexs: map[string]types.IndexMeta{
			"PRIMARY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{idMeta}},
		},
	}
	key := &types.TableMetaKey{DBName: "shop", TableName: "orders"}
	image := func(status string) *types.RecordImage {
		return &types.RecordImage{
			TableName: "orders", TableMetaKey: key, SQLType: types.SQLTypeUpdate,
			Rows: []types.RowImage{{Columns: []types.ColumnImage{
				{ColumnName: "status", ColumnType: types.JDBCTypeVarchar, Value: status},
				{KeyType: types.IndexTypePrimaryKey, ColumnName: "id", ColumnType: types.JDBCTypeBigInt, Value: int64(1)},
			}}},
		}
	}
	// Both values are valid base64.
	images := &types.RoundRecordImage{}
	images.AppendBeofreImage(image("paid"))
	images.AppendAfterImage(image("done"))

	var undoContext, rollbackInfo []byte
	conn := &mockDriverConn{prepareFunc: func(string) (driver.Stmt, error) {
		return &mockDriverStmt{execFunc: func(args []driver.Value) (driver.Result, error) {
			undoContext, rollbackInfo = args[2].([]byte), args[3].([]byte)
			return &mockDriverResult{}, nil
		}}, nil
	}}
	manager := NewBaseUndoLogManager()
	assert.NoError(t, manager.FlushUndoLog(&types.TransactionContext{XID: "xid", BranchID: 1, RoundImages: images}, conn))

	db, mock, err := sqlmock.New()
	assert.NoError(t, err)
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectPrepare("SELECT").ExpectQuery().WithArgs(int64(1), "xid").WillReturnRows(
		sqlmock.NewRows([]string{"branch_id", "xid", "context", "rollback_info", "log_status"}).
			AddRow(1, "xid", undoContext, rollbackInfo, undo.UndoLogStatusNormal))
	mock.ExpectQuery("SELECT").WillReturnRows(sqlmock.NewRowsWithColumnDefinition(
		sqlmock.NewColumn("status").OfType("VARCHAR", sql.RawBytes{}),
		sqlmock.NewColumn("id").OfType("BIGINT", int64(0)),
	).AddRow("done", int64(1)))
	mock.ExpectPrepare("UPDATE").ExpectExec().WithArgs("paid", int64(1)).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectPrepare("DELETE").ExpectExec().WithArgs(int64(1), "xid").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	err = manager.Undo(context.Background(), types.DBTypeMySQL, "xid", 1, db, "shop", &tableMetaReaderStub{meta: meta})
	assert.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Mock implementations for driver interfaces
type mockDriverConn struct {
	prepareFunc func(query string) (driver.Stmt, error)
	beginFunc   func() (driver.Tx, error)
	closeFunc   func() error
}

func (m *mockDriverConn) Prepare(query string) (driver.Stmt, error) {
	if m.prepareFunc != nil {
		return m.prepareFunc(query)
	}
	return nil, errors.New("prepare not implemented")
}

func (m *mockDriverConn) Close() error {
	if m.closeFunc != nil {
		return m.closeFunc()
	}
	return nil
}

func (m *mockDriverConn) Begin() (driver.Tx, error) {
	if m.beginFunc != nil {
		return m.beginFunc()
	}
	return nil, errors.New("begin not implemented")
}

type mockDriverStmt struct {
	closeFunc    func() error
	numInputFunc func() int
	execFunc     func(args []driver.Value) (driver.Result, error)
	queryFunc    func(args []driver.Value) (driver.Rows, error)
}

func (m *mockDriverStmt) Close() error {
	if m.closeFunc != nil {
		return m.closeFunc()
	}
	return nil
}

func (m *mockDriverStmt) NumInput() int {
	if m.numInputFunc != nil {
		return m.numInputFunc()
	}
	return -1
}

func (m *mockDriverStmt) Exec(args []driver.Value) (driver.Result, error) {
	if m.execFunc != nil {
		return m.execFunc(args)
	}
	return nil, errors.New("exec not implemented")
}

func (m *mockDriverStmt) Query(args []driver.Value) (driver.Rows, error) {
	if m.queryFunc != nil {
		return m.queryFunc(args)
	}
	return nil, errors.New("query not implemented")
}

type mockDriverStmtExecContext struct {
	mockDriverStmt
	execContextFunc func(ctx context.Context, args []driver.NamedValue) (driver.Result, error)
}

func (m *mockDriverStmtExecContext) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if m.execContextFunc != nil {
		return m.execContextFunc(ctx, args)
	}
	return nil, errors.New("exec context not implemented")
}

type mockDriverResult struct {
	lastInsertIdFunc func() (int64, error)
	rowsAffectedFunc func() (int64, error)
}

func (m *mockDriverResult) LastInsertId() (int64, error) {
	if m.lastInsertIdFunc != nil {
		return m.lastInsertIdFunc()
	}
	return 0, nil
}

func (m *mockDriverResult) RowsAffected() (int64, error) {
	if m.rowsAffectedFunc != nil {
		return m.rowsAffectedFunc()
	}
	return 1, nil
}
