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

package parser_test

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo/executor"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo/parser"
)

func TestProtobufUndoRestoresMySQLDelete(t *testing.T) {
	dsn := os.Getenv("SEATA_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("SEATA_TEST_MYSQL_DSN is not set")
	}
	db, err := sql.Open("mysql", dsn)
	require.NoError(t, err)
	defer db.Close()
	ctx := context.Background()
	_, err = db.ExecContext(ctx, "CREATE TABLE protobuf_undo_regression (id BIGINT PRIMARY KEY, happened_at DATETIME(6), payload VARBINARY(4))")
	require.NoError(t, err)
	defer func() { _, _ = db.ExecContext(ctx, "DROP TABLE protobuf_undo_regression") }()
	wantTime := time.Date(2026, 12, 28, 10, 20, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	wantBytes := []byte{0, 1, 255}
	_, err = db.ExecContext(ctx, "INSERT INTO protobuf_undo_regression VALUES (?, ?, ?)", 1, wantTime, wantBytes)
	require.NoError(t, err)
	var savedTime time.Time
	var savedBytes []byte
	err = db.QueryRowContext(ctx, "SELECT happened_at, payload FROM protobuf_undo_regression WHERE id = 1").Scan(&savedTime, &savedBytes)
	require.NoError(t, err)

	meta := &types.TableMeta{TableName: "protobuf_undo_regression", Indexs: map[string]types.IndexMeta{
		"PRIMARY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{{ColumnName: "id"}}},
	}}
	before := &types.RecordImage{TableName: "protobuf_undo_regression", SQLType: types.SQLTypeDelete, TableMeta: meta,
		Rows: []types.RowImage{{Columns: []types.ColumnImage{
			{ColumnName: "id", ColumnType: types.JDBCTypeBigInt, KeyType: types.IndexTypePrimaryKey, Value: int64(1)},
			{ColumnName: "happened_at", ColumnType: types.JDBCTypeTimestamp, Value: savedTime},
			{ColumnName: "payload", ColumnType: types.JDBCTypeVarBinary, Value: savedBytes},
		}}}}
	log := &undo.BranchUndoLog{Logs: []undo.SQLUndoLog{{TableName: "protobuf_undo_regression", SQLType: types.SQLTypeDelete, BeforeImage: before}}}
	encoded, err := (&parser.ProtobufParser{}).Encode(log)
	require.NoError(t, err)
	decoded, err := (&parser.ProtobufParser{}).Decode(encoded)
	require.NoError(t, err)
	decoded.Logs[0].BeforeImage.TableMeta = meta
	_, err = db.ExecContext(ctx, "DELETE FROM protobuf_undo_regression WHERE id = 1")
	require.NoError(t, err)
	previous := undo.UndoConfig.DataValidation
	undo.UndoConfig.DataValidation = false
	t.Cleanup(func() { undo.UndoConfig.DataValidation = previous })
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	err = executor.NewMySQLUndoExecutorHolder().GetDeleteExecutor(decoded.Logs[0]).ExecuteOn(ctx, types.DBTypeMySQL, conn)
	require.NoError(t, err)
	var gotTime time.Time
	var gotBytes []byte
	err = db.QueryRowContext(ctx, "SELECT happened_at, payload FROM protobuf_undo_regression WHERE id = 1").Scan(&gotTime, &gotBytes)
	require.NoError(t, err)
	require.Equal(t, savedTime.Format("2006-01-02 15:04:05.000000"), gotTime.Format("2006-01-02 15:04:05.000000"))
	require.Equal(t, savedBytes, gotBytes)
}
