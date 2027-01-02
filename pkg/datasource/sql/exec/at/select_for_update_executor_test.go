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

package at

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/mock"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/parser"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/rm"
)

func TestBuildSelectPKSQL(t *testing.T) {
	e := selectForUpdateExecutor{}
	sql := "select name, order_id from t_user where age > ? for update"

	ctx, err := parser.DoParser(sql)

	metaData := types.TableMeta{
		TableName:   "t_user",
		ColumnNames: []string{"id", "order_id", "age"},
		Indexs: map[string]types.IndexMeta{
			"id": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "id",
				Columns: []types.ColumnMeta{
					{ColumnName: "id"},
				},
			},
			"order_id": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "order_id",
				Columns: []types.ColumnMeta{
					{ColumnName: "order_id"},
				},
			},
			"age": {
				IType:      types.IndexTypeNull,
				ColumnName: "age",
				Columns: []types.ColumnMeta{
					{ColumnName: "age"},
				},
			},
		},
	}

	assert.Nil(t, err)
	assert.NotNil(t, ctx)
	assert.NotNil(t, ctx.SelectStmt)

	selSQL, err := e.buildSelectPKSQL(ctx.SelectStmt, &metaData)
	assert.Nil(t, err)
	assert.Equal(t, "SELECT SQL_NO_CACHE id,order_id FROM t_user WHERE age>? FOR UPDATE" == selSQL, true)
}

func TestBuildSelectPKSQL_PostgreSQL(t *testing.T) {
	e := selectForUpdateExecutor{
		execContext: &types.ExecContext{
			DBType: types.DBTypePostgreSQL, TableMetaKey: &types.TableMetaKey{Schema: "public", TableName: "t_user"},
		},
	}
	sql := "select name, order_id from t_user where age > $1 for update"

	ctx, err := parser.DoParser(sql)
	assert.Nil(t, err)

	metaData := types.TableMeta{
		TableName: "t_user",
		Indexs: map[string]types.IndexMeta{
			"id": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "id",
				Columns: []types.ColumnMeta{
					{ColumnName: "id"},
				},
			},
			"order_id": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "order_id",
				Columns: []types.ColumnMeta{
					{ColumnName: "order_id"},
				},
			},
		},
	}

	selSQL, err := e.buildSelectPKSQL(ctx.SelectStmt, &metaData)
	assert.Nil(t, err)
	assert.Contains(t, []string{
		`SELECT "id","order_id" FROM "public"."t_user" WHERE "age">$1 FOR UPDATE`,
		`SELECT "order_id","id" FROM "public"."t_user" WHERE "age">$1 FOR UPDATE`,
	}, selSQL)
	assert.NotContains(t, selSQL, "SQL_NO_CACHE")
}

func TestShouldRetryLockConflict(t *testing.T) {
	assert.True(t, shouldRetryLockConflict(lockConflictError))
	assert.True(t, shouldRetryLockConflict(errors.Join(lockConflictError, errors.New("close rows failed"))))
	assert.False(t, shouldRetryLockConflict(nil))
	assert.False(t, shouldRetryLockConflict(errors.New("some other error")))
}

func TestBuildLockKey(t *testing.T) {
	e := selectForUpdateExecutor{}

	metaData := types.TableMeta{
		TableName: "t_user",
		Indexs: map[string]types.IndexMeta{
			"id": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "id",
				Columns: []types.ColumnMeta{
					{ColumnName: "id"},
				},
			},
			"order_id": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "order_id",
				Columns: []types.ColumnMeta{
					{ColumnName: "order_id"},
				},
			},
			"age": {
				IType:      types.IndexTypeNull,
				ColumnName: "age",
				Columns: []types.ColumnMeta{
					{ColumnName: "age"},
				},
			},
		},
		Columns: map[string]types.ColumnMeta{
			"id": {
				DatabaseTypeString: "INT",
				ColumnName:         "id",
			},
			"order_id": {
				DatabaseTypeString: "VARCHAR",
				ColumnName:         "order_id",
			},
			"age": {
				DatabaseTypeString: "INT",
				ColumnName:         "age",
			},
		},
		ColumnNames: []string{"id", "order_id", "age"},
	}
	rows := &mockRows{values: [][]driver.Value{{1, "oid11"}, {2, "oid22"}, {3, "oid33"}}}
	lockKey, err := e.buildLockKey(rows, &metaData)
	assert.NoError(t, err)
	assert.Equal(t, "t_user:1_oid11,2_oid22,3_oid33", lockKey)

	emptyKey, err := e.buildLockKey(lockKeyRows{nextErr: io.EOF}, &metaData)
	assert.NoError(t, err)
	assert.Empty(t, emptyKey)

	readErr := errors.New("primary key read failed")
	_, err = e.buildLockKey(lockKeyRows{nextErr: readErr}, &metaData)
	assert.ErrorIs(t, err, readErr)
}

type lockKeyRows struct {
	nextErr error
}

func (lockKeyRows) Columns() []string           { return []string{"id", "order_id"} }
func (lockKeyRows) Close() error                { return nil }
func (r lockKeyRows) Next([]driver.Value) error { return r.nextErr }

func TestPrepareFallbackRowsCloseStatement(t *testing.T) {
	ctx := context.Background()
	updateSQL := "UPDATE t_user SET name = ? WHERE id = ?"
	deleteSQL := "DELETE FROM t_user WHERE id = ?"
	updateParser, err := parser.DoParser(updateSQL)
	assert.NoError(t, err)
	deleteParser, err := parser.DoParser(deleteSQL)
	assert.NoError(t, err)

	meta := &types.TableMeta{
		TableName:   "t_user",
		ColumnNames: []string{"id", "name"},
		Columns: map[string]types.ColumnMeta{
			"id":   {ColumnName: "id", DatabaseTypeString: "BIGINT"},
			"name": {ColumnName: "name", DatabaseTypeString: "VARCHAR"},
		},
		Indexs: map[string]types.IndexMeta{
			"PRIMARY": {
				IType:      types.IndexTypePrimaryKey,
				ColumnName: "id",
				Columns:    []types.ColumnMeta{{ColumnName: "id"}},
			},
		},
	}
	reader := &stubTableMetaCache{meta: meta}
	updateArgs := []driver.NamedValue{{Ordinal: 1, Value: "updated"}, {Ordinal: 2, Value: int64(1)}}
	deleteArgs := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
	beforeImage := types.RecordImage{Rows: []types.RowImage{{Columns: []types.ColumnImage{{ColumnName: "id", Value: int64(1)}}}}}

	tests := []struct {
		name string
		run  func(*prepareFallbackConn) error
	}{
		{name: "insert query", run: func(conn *prepareFallbackConn) error {
			rows, err := (&insertExecutor{execContext: &types.ExecContext{TableMetaReader: reader, Conn: conn}}).queryRows(ctx, "SELECT 1", nil)
			if err != nil {
				return err
			}
			return rows.Close()
		}},
		{name: "update before image", run: func(conn *prepareFallbackConn) error {
			executor := &updateExecutor{parserCtx: updateParser, execContext: &types.ExecContext{TableMetaReader: reader,
				Conn: conn, Query: updateSQL, NamedValues: updateArgs, TxCtx: types.NewTxCtx(),
			}}
			_, err := executor.beforeImage(ctx)
			return err
		}},
		{name: "update after image", run: func(conn *prepareFallbackConn) error {
			executor := &updateExecutor{parserCtx: updateParser, execContext: &types.ExecContext{TableMetaReader: reader, Conn: conn}}
			_, err := executor.afterImage(ctx, beforeImage)
			return err
		}},
		{name: "delete before image", run: func(conn *prepareFallbackConn) error {
			executor := &deleteExecutor{parserCtx: deleteParser, execContext: &types.ExecContext{TableMetaReader: reader,
				Conn: conn, Query: deleteSQL, NamedValues: deleteArgs, TxCtx: types.NewTxCtx(),
			}}
			_, err := executor.beforeImage(ctx)
			return err
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := &prepareFallbackConn{}
			assert.NoError(t, tt.run(conn))
			assert.True(t, conn.rowsClosed)
			assert.True(t, conn.stmtClosed)
		})
	}
}

type prepareFallbackConn struct {
	rowsClosed bool
	stmtClosed bool
}

func (c *prepareFallbackConn) Prepare(string) (driver.Stmt, error) {
	return &prepareFallbackStmt{conn: c}, nil
}

func (*prepareFallbackConn) Close() error              { return nil }
func (*prepareFallbackConn) Begin() (driver.Tx, error) { return nil, nil }
func (*prepareFallbackConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, driver.ErrSkip
}

type prepareFallbackStmt struct{ conn *prepareFallbackConn }

func (s *prepareFallbackStmt) Close() error { s.conn.stmtClosed = true; return nil }
func (*prepareFallbackStmt) NumInput() int  { return -1 }
func (*prepareFallbackStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, driver.ErrSkip
}
func (s *prepareFallbackStmt) Query([]driver.Value) (driver.Rows, error) {
	return &prepareFallbackRows{conn: s.conn}, nil
}
func (s *prepareFallbackStmt) QueryContext(context.Context, []driver.NamedValue) (driver.Rows, error) {
	return &prepareFallbackRows{conn: s.conn}, nil
}

type prepareFallbackRows struct{ conn *prepareFallbackConn }

func (*prepareFallbackRows) Columns() []string         { return nil }
func (r *prepareFallbackRows) Close() error            { r.conn.rowsClosed = true; return nil }
func (*prepareFallbackRows) Next([]driver.Value) error { return io.EOF }

type mockRows struct {
	values [][]driver.Value
}

func (m mockRows) Columns() []string {
	return []string{"id", "order_id"}
}

func (m mockRows) Close() error {
	return nil
}

func (m *mockRows) Next(dest []driver.Value) error {
	if len(m.values) == 0 {
		return io.EOF
	}
	copy(dest, m.values[0])
	m.values = m.values[1:]
	return nil
}

type selectForUpdateTestFixture struct {
	executor *selectForUpdateExecutor
	execCtx  *types.ExecContext
	conn     *mock.MockTestDriverConn
	dsm      *mock.MockDataSourceManager
}

func newSelectForUpdateTestFixture(
	t *testing.T,
	dbType types.DBType,
	retryTimes int,
	autoCommit bool,
	supportsSavepoints bool,
) (*gomock.Controller, *selectForUpdateTestFixture) {
	t.Helper()

	ctrl := gomock.NewController(t)
	prevMgr, hasPrev := currentATResourceManagerForTest()
	dsm := mock.NewMockDataSourceManager(ctrl)
	dsm.SetBranchType(branch.BranchTypeAT)
	rm.GetRmCacheInstance().RegisterResourceManager(dsm)
	t.Cleanup(func() {
		if hasPrev {
			rm.GetRmCacheInstance().RegisterResourceManager(prevMgr)
			return
		}
		rm.GetRmCacheInstance().UnregisterResourceManager(branch.BranchTypeAT)
	})

	query := "SELECT * FROM t_user WHERE id = ? FOR UPDATE"
	if dbType == types.DBTypePostgreSQL {
		query = "SELECT * FROM t_user WHERE id = $1 FOR UPDATE"
	}
	parseCtx, err := parser.DoParserForDB(query, dbType)
	require.NoError(t, err)
	require.NoError(t, parser.BindTableRefs(parseCtx))

	meta := &types.TableMeta{
		TableName:   "t_user",
		ColumnNames: []string{"id", "name"},
		Columns: map[string]types.ColumnMeta{
			"id":   {ColumnName: "id", DatabaseTypeString: "BIGINT"},
			"name": {ColumnName: "name", DatabaseTypeString: "VARCHAR"},
		},
		Indexs: map[string]types.IndexMeta{
			"PRIMARY": {IType: types.IndexTypePrimaryKey, ColumnName: "id", Columns: []types.ColumnMeta{{ColumnName: "id"}}},
		},
	}

	txCtx := types.NewTxCtx()
	txCtx.TransactionMode = types.ATMode
	txCtx.XID = "127.0.0.1:8091:123456"
	txCtx.ResourceID = "jdbc:db://127.0.0.1/seata_go"
	txCtx.DBType = dbType

	conn := mock.NewMockTestDriverConn(ctrl)
	execCtx := &types.ExecContext{
		TxCtx:                txCtx,
		Query:                query,
		ParseContext:         parseCtx,
		NamedValues:          []driver.NamedValue{{Ordinal: 1, Value: int64(1)}},
		TableMetaReader:      &stubTableMetaCache{meta: meta},
		Conn:                 conn,
		DBType:               dbType,
		IsAutoCommit:         autoCommit,
		IsSupportsSavepoints: supportsSavepoints,
	}

	return ctrl, &selectForUpdateTestFixture{
		executor: &selectForUpdateExecutor{
			parserCtx:   parseCtx,
			execContext: execCtx,
			cfg:         &rm.LockConfig{RetryTimes: retryTimes, RetryInterval: time.Millisecond},
		},
		execCtx: execCtx,
		conn:    conn,
		dsm:     dsm,
	}
}

func currentATResourceManagerForTest() (manager rm.ResourceManager, ok bool) {
	defer func() {
		if recover() != nil {
			manager = nil
			ok = false
		}
	}()
	return rm.GetRmCacheInstance().GetResourceManager(branch.BranchTypeAT), true
}

func newPKDriverRows(ctrl *gomock.Controller) driver.Rows {
	rows := mock.NewMockTestDriverRows(ctrl)
	rows.EXPECT().Columns().AnyTimes().Return([]string{"id"})
	gomock.InOrder(
		rows.EXPECT().Next(gomock.Any()).DoAndReturn(func(dest []driver.Value) error {
			dest[0] = int64(1)
			return nil
		}),
		rows.EXPECT().Next(gomock.Any()).Return(io.EOF),
	)
	rows.EXPECT().Close().Return(nil)
	return rows
}

func expectSavepointCreate(t *testing.T, conn *mock.MockTestDriverConn, nameOut *string, err error) *gomock.Call {
	t.Helper()
	return conn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).DoAndReturn(
		func(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
			require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				return nil, err
			}
			if nameOut != nil {
				*nameOut = strings.TrimPrefix(query, "SAVEPOINT ")
			}
			return driver.ResultNoRows, nil
		},
	)
}

func expectSavepointRollback(t *testing.T, conn *mock.MockTestDriverConn, nameIn *string, err error) *gomock.Call {
	t.Helper()
	return conn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).DoAndReturn(
		func(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
			require.Equal(t, "ROLLBACK TO SAVEPOINT "+*nameIn, query)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err != nil {
				return nil, err
			}
			return driver.ResultNoRows, nil
		},
	)
}

func TestSelectForUpdateExecutor_LockLifecycle(t *testing.T) {
	tests := []struct {
		name               string
		dbType             types.DBType
		autoCommit         bool
		supportsSavepoints bool
		retryTimes         int
		lockResults        []bool
		wantErr            error
	}{
		{name: "immediate_success_autocommit", dbType: types.DBTypeMySQL, autoCommit: true, retryTimes: 3, lockResults: []bool{true}},
		{name: "immediate_success_caller_tx", dbType: types.DBTypeMySQL, autoCommit: false, supportsSavepoints: true, retryTimes: 3, lockResults: []bool{true}},
		{name: "conflict_then_success_autocommit", dbType: types.DBTypeMySQL, autoCommit: true, supportsSavepoints: false, retryTimes: 3, lockResults: []bool{false, true}},
		{name: "conflict_propagates_caller_tx_mysql", dbType: types.DBTypeMySQL, autoCommit: false, supportsSavepoints: true, retryTimes: 3, lockResults: []bool{false}, wantErr: lockConflictError},
		{name: "conflict_then_success_caller_tx_postgres", dbType: types.DBTypePostgreSQL, autoCommit: false, supportsSavepoints: true, retryTimes: 3, lockResults: []bool{false, true}},
		{name: "multiple_conflicts_then_success", dbType: types.DBTypeMySQL, autoCommit: true, retryTimes: 4, lockResults: []bool{false, false, true}},
		{name: "retry_exhaustion_autocommit", dbType: types.DBTypeMySQL, autoCommit: true, retryTimes: 3, lockResults: []bool{false, false, false}, wantErr: lockConflictError},
		{name: "retry_exhaustion_caller_tx_postgres", dbType: types.DBTypePostgreSQL, autoCommit: false, supportsSavepoints: true, retryTimes: 3, lockResults: []bool{false, false, false}, wantErr: lockConflictError},
		{name: "zero_retry_times_fails_fast", dbType: types.DBTypeMySQL, autoCommit: true, retryTimes: 0, lockResults: []bool{false}, wantErr: lockConflictError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctrl, f := newSelectForUpdateTestFixture(t, tt.dbType, tt.retryTimes, tt.autoCommit, tt.supportsSavepoints)

			var ordered []*gomock.Call
			var spName string
			for _, lockable := range tt.lockResults {
				var tx *mock.MockTestDriverTx
				if tt.autoCommit {
					tx = mock.NewMockTestDriverTx(ctrl)
					ordered = append(ordered, f.conn.EXPECT().Begin().Return(tx, nil))
				} else {
					ordered = append(ordered, expectSavepointCreate(t, f.conn, &spName, nil))
				}
				ordered = append(ordered,
					f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
					f.dsm.EXPECT().LockQuery(gomock.Any(), rm.LockQueryParam{
						Xid: f.execCtx.TxCtx.XID, BranchType: branch.BranchTypeAT, ResourceId: f.execCtx.TxCtx.ResourceID, LockKeys: "t_user:1",
					}).Return(lockable, nil),
				)
				if !lockable {
					if tt.autoCommit {
						ordered = append(ordered, tx.EXPECT().Rollback().Return(nil))
					} else {
						ordered = append(ordered, expectSavepointRollback(t, f.conn, &spName, nil))
					}
				} else if tt.autoCommit {
					ordered = append(ordered, tx.EXPECT().Commit().Return(nil))
				}
			}
			gomock.InOrder(ordered...)

			var attempt int
			res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
				attempt++
				assert.False(t, f.execCtx.IsAutoCommit)
				rows := mock.NewMockTestDriverRows(ctrl)
				if !tt.lockResults[attempt-1] {
					rows.EXPECT().Close().Return(nil)
				}
				return types.NewResult(types.WithRows(rows)), nil
			})

			assert.Equal(t, len(tt.lockResults), attempt)
			assert.Equal(t, tt.autoCommit, f.execCtx.IsAutoCommit)
			assert.Nil(t, f.executor.tx)
			if tt.wantErr != nil {
				require.Nil(t, res)
				require.ErrorIs(t, err, tt.wantErr)
				assert.Empty(t, f.executor.savepointName)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, res)
		})
	}
}

func TestSelectForUpdateExecutor_NonRetryableErrors(t *testing.T) {
	rpcErr := errors.New("tc rpc timeout")
	sqlErr := errors.New("sql execution failed")
	beginErr := errors.New("begin failed")
	savepointErr := errors.New("savepoint failed")

	for _, tc := range []struct {
		name               string
		autoCommit         bool
		supportsSavepoints bool
		setup              func(*gomock.Controller, *selectForUpdateTestFixture)
		callbackErr        error
		wantErr            error
		wantErrSubstr      string
	}{
		{
			name:       "rpc_error_autocommit",
			autoCommit: true,
			setup: func(ctrl *gomock.Controller, f *selectForUpdateTestFixture) {
				tx := mock.NewMockTestDriverTx(ctrl)
				gomock.InOrder(
					f.conn.EXPECT().Begin().Return(tx, nil),
					f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
					f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, rpcErr),
					tx.EXPECT().Rollback().Return(nil),
				)
			},
			wantErr: rpcErr,
		},
		{
			name:               "rpc_error_caller_tx",
			autoCommit:         false,
			supportsSavepoints: true,
			setup: func(ctrl *gomock.Controller, f *selectForUpdateTestFixture) {
				var spName string
				gomock.InOrder(
					expectSavepointCreate(t, f.conn, &spName, nil),
					f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
					f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, rpcErr),
					expectSavepointRollback(t, f.conn, &spName, nil),
				)
			},
			wantErr: rpcErr,
		},
		{
			name:       "sql_error_autocommit",
			autoCommit: true,
			setup: func(ctrl *gomock.Controller, f *selectForUpdateTestFixture) {
				tx := mock.NewMockTestDriverTx(ctrl)
				gomock.InOrder(
					f.conn.EXPECT().Begin().Return(tx, nil),
					f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
					tx.EXPECT().Rollback().Return(nil),
				)
			},
			callbackErr: sqlErr,
			wantErr:     sqlErr,
		},
		{
			name:               "sql_error_caller_tx",
			autoCommit:         false,
			supportsSavepoints: true,
			setup: func(ctrl *gomock.Controller, f *selectForUpdateTestFixture) {
				var spName string
				gomock.InOrder(
					expectSavepointCreate(t, f.conn, &spName, nil),
					f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
					expectSavepointRollback(t, f.conn, &spName, nil),
				)
			},
			callbackErr: sqlErr,
			wantErr:     sqlErr,
		},
		{
			name:       "begin_failure_restores_autocommit",
			autoCommit: true,
			setup: func(_ *gomock.Controller, f *selectForUpdateTestFixture) {
				f.conn.EXPECT().Begin().Return(nil, beginErr)
			},
			wantErr: beginErr,
		},
		{
			name:               "savepoint_creation_failure",
			autoCommit:         false,
			supportsSavepoints: true,
			setup: func(_ *gomock.Controller, f *selectForUpdateTestFixture) {
				expectSavepointCreate(t, f.conn, nil, savepointErr)
			},
			wantErr: savepointErr,
		},
		{
			name:               "savepoint_unsupported",
			autoCommit:         false,
			supportsSavepoints: false,
			setup:              func(*gomock.Controller, *selectForUpdateTestFixture) {},
			wantErrSubstr:      "not support savepoint",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, tc.autoCommit, tc.supportsSavepoints)
			tc.setup(ctrl, f)

			var callbackCalls int
			res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
				callbackCalls++
				if tc.callbackErr != nil {
					return nil, tc.callbackErr
				}
				rows := mock.NewMockTestDriverRows(ctrl)
				rows.EXPECT().Close().Return(nil)
				return types.NewResult(types.WithRows(rows)), nil
			})

			require.Nil(t, res)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.ErrorContains(t, err, tc.wantErrSubstr)
			}
			assert.LessOrEqual(t, callbackCalls, 1)
			assert.Equal(t, tc.autoCommit, f.execCtx.IsAutoCommit)
			assert.Nil(t, f.executor.tx)
			assert.Empty(t, f.executor.savepointName)
		})
	}
}

func TestSelectForUpdateExecutor_CleanupFailures(t *testing.T) {
	closeErr := errors.New("close rows failed")
	rollbackErr := errors.New("rollback failed")
	commitErr := errors.New("commit failed")

	t.Run("rows_close_failure_stops_retry_autocommit", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, true, true)
		tx := mock.NewMockTestDriverTx(ctrl)
		rows := mock.NewMockTestDriverRows(ctrl)
		gomock.InOrder(
			f.conn.EXPECT().Begin().Return(tx, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
			rows.EXPECT().Close().Return(closeErr),
			tx.EXPECT().Rollback().Return(nil),
		)

		var calls int
		res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			calls++
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, closeErr)
		assert.Equal(t, 1, calls)
		assert.True(t, f.execCtx.IsAutoCommit)
		assert.Nil(t, f.executor.tx)
	})

	t.Run("rows_close_failure_stops_retry_caller_tx", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, false, true)
		rows := mock.NewMockTestDriverRows(ctrl)
		var spName string
		gomock.InOrder(
			expectSavepointCreate(t, f.conn, &spName, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
			rows.EXPECT().Close().Return(closeErr),
			expectSavepointRollback(t, f.conn, &spName, nil),
		)

		var calls int
		res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			calls++
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, closeErr)
		assert.Equal(t, 1, calls)
		assert.False(t, f.execCtx.IsAutoCommit)
		assert.Empty(t, f.executor.savepointName)
	})

	t.Run("tx_rollback_failure_stops_retry", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, true, true)
		tx := mock.NewMockTestDriverTx(ctrl)
		rows := mock.NewMockTestDriverRows(ctrl)
		gomock.InOrder(
			f.conn.EXPECT().Begin().Return(tx, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
			rows.EXPECT().Close().Return(nil),
			tx.EXPECT().Rollback().Return(rollbackErr),
		)

		var calls int
		res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			calls++
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, rollbackErr)
		assert.Equal(t, 1, calls)
		assert.False(t, f.execCtx.IsAutoCommit)
	})

	t.Run("savepoint_rollback_failure_stops_retry", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, false, true)
		rows := mock.NewMockTestDriverRows(ctrl)
		var spName string
		gomock.InOrder(
			expectSavepointCreate(t, f.conn, &spName, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
			rows.EXPECT().Close().Return(nil),
			expectSavepointRollback(t, f.conn, &spName, rollbackErr),
		)

		var calls int
		res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			calls++
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, rollbackErr)
		assert.Equal(t, 1, calls)
	})

	t.Run("commit_failure_closes_result_rows", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, true, true)
		tx := mock.NewMockTestDriverTx(ctrl)
		rows := mock.NewMockTestDriverRows(ctrl)
		gomock.InOrder(
			f.conn.EXPECT().Begin().Return(tx, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(true, nil),
			tx.EXPECT().Commit().Return(commitErr),
			rows.EXPECT().Close().Return(closeErr),
		)

		res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, commitErr)
		require.ErrorIs(t, err, closeErr)
		assert.False(t, f.execCtx.IsAutoCommit)
	})

	t.Run("bad_conn_cleanup_errors_do_not_expose_driver_bad_conn", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			autoCommit bool
			setup      func(*testing.T, *gomock.Controller, *selectForUpdateTestFixture) driver.Rows
			wantErr    error
		}{
			{
				name:       "rows_close_bad_conn",
				autoCommit: false,
				setup: func(t *testing.T, ctrl *gomock.Controller, f *selectForUpdateTestFixture) driver.Rows {
					rows := mock.NewMockTestDriverRows(ctrl)
					var spName string
					gomock.InOrder(
						expectSavepointCreate(t, f.conn, &spName, nil),
						f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
						f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
						rows.EXPECT().Close().Return(driver.ErrBadConn),
						expectSavepointRollback(t, f.conn, &spName, nil),
					)
					return rows
				},
				wantErr: lockConflictError,
			},
			{
				name:       "savepoint_rollback_bad_conn",
				autoCommit: false,
				setup: func(t *testing.T, ctrl *gomock.Controller, f *selectForUpdateTestFixture) driver.Rows {
					rows := mock.NewMockTestDriverRows(ctrl)
					var spName string
					gomock.InOrder(
						expectSavepointCreate(t, f.conn, &spName, nil),
						f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
						f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
						rows.EXPECT().Close().Return(nil),
						expectSavepointRollback(t, f.conn, &spName, driver.ErrBadConn),
					)
					return rows
				},
				wantErr: lockConflictError,
			},
			{
				name:       "tx_rollback_bad_conn",
				autoCommit: true,
				setup: func(_ *testing.T, ctrl *gomock.Controller, f *selectForUpdateTestFixture) driver.Rows {
					tx := mock.NewMockTestDriverTx(ctrl)
					rows := mock.NewMockTestDriverRows(ctrl)
					gomock.InOrder(
						f.conn.EXPECT().Begin().Return(tx, nil),
						f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
						f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
						rows.EXPECT().Close().Return(nil),
						tx.EXPECT().Rollback().Return(driver.ErrBadConn),
					)
					return rows
				},
				wantErr: lockConflictError,
			},
			{
				name:       "tx_commit_bad_conn",
				autoCommit: true,
				setup: func(_ *testing.T, ctrl *gomock.Controller, f *selectForUpdateTestFixture) driver.Rows {
					tx := mock.NewMockTestDriverTx(ctrl)
					rows := mock.NewMockTestDriverRows(ctrl)
					gomock.InOrder(
						f.conn.EXPECT().Begin().Return(tx, nil),
						f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
						f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(true, nil),
						tx.EXPECT().Commit().Return(driver.ErrBadConn),
						rows.EXPECT().Close().Return(nil),
					)
					return rows
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 1, tc.autoCommit, true)
				rows := tc.setup(t, ctrl, f)
				res, err := f.executor.ExecContext(context.Background(), func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
					return types.NewResult(types.WithRows(rows)), nil
				})
				require.Nil(t, res)
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr)
				}
				require.ErrorContains(t, err, driver.ErrBadConn.Error())
				require.NotErrorIs(t, err, driver.ErrBadConn)
			})
		}
	})
}

func TestSelectForUpdateExecutor_ContextCancellation(t *testing.T) {
	t.Run("canceled_during_caller_tx_rolls_back_savepoint", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, false, true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		rows := mock.NewMockTestDriverRows(ctrl)
		var spName string
		gomock.InOrder(
			expectSavepointCreate(t, f.conn, &spName, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				cancel()
				return false, ctx.Err()
			}),
			rows.EXPECT().Close().Return(nil),
			expectSavepointRollback(t, f.conn, &spName, nil),
		)

		res, err := f.executor.ExecContext(ctx, func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, f.execCtx.IsAutoCommit)
		assert.Empty(t, f.executor.savepointName)
	})

	t.Run("canceled_inside_savepoint_rollback_still_completes", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, false, true)
		type ctxKey struct{}
		ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "trace-123"))
		defer cancel()

		rows := mock.NewMockTestDriverRows(ctrl)
		var spName string
		gomock.InOrder(
			expectSavepointCreate(t, f.conn, &spName, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).Return(false, nil),
			rows.EXPECT().Close().Return(nil),
			f.conn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).DoAndReturn(
				func(cleanupCtx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
					require.Equal(t, "ROLLBACK TO SAVEPOINT "+spName, query)
					require.Equal(t, "trace-123", cleanupCtx.Value(ctxKey{}))
					_, hasDeadline := cleanupCtx.Deadline()
					require.True(t, hasDeadline)

					// Simulate cancellation arriving after cleanupCtx was chosen.
					cancel()
					require.ErrorIs(t, ctx.Err(), context.Canceled)
					require.NoError(t, cleanupCtx.Err())
					return driver.ResultNoRows, nil
				},
			),
		)

		res, err := f.executor.ExecContext(ctx, func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, f.execCtx.IsAutoCommit)
		assert.Empty(t, f.executor.savepointName)
	})

	t.Run("canceled_during_lock_query_success_closes_rows_before_rollback", func(t *testing.T) {
		closeErr := errors.New("close rows failed")
		for _, tc := range []struct {
			name       string
			autoCommit bool
			closeErr   error
		}{
			{name: "autocommit", autoCommit: true},
			{name: "caller_tx", autoCommit: false},
			{name: "caller_tx_close_error", autoCommit: false, closeErr: closeErr},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, tc.autoCommit, true)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				rows := mock.NewMockTestDriverRows(ctrl)
				var spName string
				var ordered []*gomock.Call
				var tx *mock.MockTestDriverTx
				if tc.autoCommit {
					tx = mock.NewMockTestDriverTx(ctrl)
					ordered = append(ordered, f.conn.EXPECT().Begin().Return(tx, nil))
				} else {
					ordered = append(ordered, expectSavepointCreate(t, f.conn, &spName, nil))
				}
				ordered = append(ordered,
					f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
					f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
						cancel()
						return true, nil
					}),
					rows.EXPECT().Close().Return(tc.closeErr),
				)
				if tc.autoCommit {
					ordered = append(ordered, tx.EXPECT().Rollback().Return(nil))
				} else {
					ordered = append(ordered, expectSavepointRollback(t, f.conn, &spName, nil))
				}
				gomock.InOrder(ordered...)

				var calls int
				res, err := f.executor.ExecContext(ctx, func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
					calls++
					return types.NewResult(types.WithRows(rows)), nil
				})

				require.Nil(t, res)
				require.ErrorIs(t, err, context.Canceled)
				if tc.closeErr != nil {
					require.ErrorIs(t, err, tc.closeErr)
				}
				assert.Equal(t, 1, calls)
				assert.Equal(t, tc.autoCommit, f.execCtx.IsAutoCommit)
				assert.Empty(t, f.executor.savepointName)
			})
		}
	})

	t.Run("canceled_after_lock_conflict_preserves_lock_and_cancel_errors", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, true, true)
		f.executor.cfg.RetryInterval = time.Second
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		tx := mock.NewMockTestDriverTx(ctrl)
		rows := mock.NewMockTestDriverRows(ctrl)
		gomock.InOrder(
			f.conn.EXPECT().Begin().Return(tx, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				cancel()
				return false, nil
			}),
			rows.EXPECT().Close().Return(nil),
			tx.EXPECT().Rollback().Return(nil),
		)

		res, err := f.executor.ExecContext(ctx, func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, context.Canceled)
		assert.True(t, f.execCtx.IsAutoCommit)
		assert.Nil(t, f.executor.tx)
	})

	t.Run("canceled_with_early_rollback_failure_preserves_all_errors", func(t *testing.T) {
		ctrl, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, true, true)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		rollbackErr := errors.New("rollback failed")
		tx := mock.NewMockTestDriverTx(ctrl)
		rows := mock.NewMockTestDriverRows(ctrl)
		gomock.InOrder(
			f.conn.EXPECT().Begin().Return(tx, nil),
			f.conn.EXPECT().QueryContext(gomock.Any(), gomock.Any(), f.execCtx.NamedValues).Return(newPKDriverRows(ctrl), nil),
			f.dsm.EXPECT().LockQuery(gomock.Any(), gomock.Any()).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				cancel()
				return false, nil
			}),
			rows.EXPECT().Close().Return(nil),
			tx.EXPECT().Rollback().Return(rollbackErr),
		)

		res, err := f.executor.ExecContext(ctx, func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			return types.NewResult(types.WithRows(rows)), nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, lockConflictError)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, rollbackErr)
		assert.False(t, f.execCtx.IsAutoCommit)
	})

	t.Run("canceled_before_loop", func(t *testing.T) {
		_, f := newSelectForUpdateTestFixture(t, types.DBTypeMySQL, 3, true, true)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		var calls int
		res, err := f.executor.ExecContext(ctx, func(_ context.Context, _ string, _ []driver.NamedValue) (types.ExecResult, error) {
			calls++
			return nil, nil
		})

		require.Nil(t, res)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 0, calls)
		assert.True(t, f.execCtx.IsAutoCommit)
	})
}
