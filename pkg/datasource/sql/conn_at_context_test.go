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

package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/require"

	atexec "seata.apache.org/seata-go/v2/pkg/datasource/sql/exec/at"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/mock"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	undoparser "seata.apache.org/seata-go/v2/pkg/datasource/sql/undo/parser"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/rm"
	"seata.apache.org/seata-go/v2/pkg/tm"
)

const atContextTestResourceID = "at-context-resource"

func atContextWithXID(xid string) context.Context {
	ctx := tm.InitSeataContext(context.Background())
	tm.SetXID(ctx, xid)
	return ctx
}

func newATContextTestDB(t *testing.T, ctrl *gomock.Controller, dbType types.DBType) (
	*sql.DB, *mock.MockTestDriverConn, *mock.MockDataSourceManager, *mock.MockTableMetaCache,
) {
	t.Helper()

	targetConn := mock.NewMockTestDriverConn(ctrl)
	targetConn.EXPECT().Close().Times(1).Return(nil)
	targetConn.EXPECT().ResetSession(gomock.Any()).AnyTimes().Return(nil)
	target := mock.NewMockTestDriverConnector(ctrl)
	target.EXPECT().Connect(gomock.Any()).Times(1).Return(targetConn, nil)

	manager := mock.NewMockDataSourceManager(ctrl)
	manager.SetBranchType(branch.BranchTypeAT)
	registerResourceManagerForTest(t, manager)

	meta := mock.NewMockTableMetaCache(ctrl)
	db := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
		target: target,
		res: &DBResource{
			dbType: dbType, resourceID: atContextTestResourceID, metaCache: meta,
		},
		dbType: dbType,
		dbName: "seata_client",
	}})
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db, targetConn, manager, meta
}

func TestATContextRejectsConflictingXIDBeforeSQL(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			for _, tc := range []struct {
				name     string
				beginCtx context.Context
			}{
				{"local", context.Background()},
				{"AT", atContextWithXID("bound-xid")},
			} {
				t.Run(tc.name, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					db, targetConn, _, _ := newATContextTestDB(t, ctrl, dbType)
					targetTx := mock.NewMockTestDriverTx(ctrl)
					targetStmt := mock.NewMockTestDriverStmt(ctrl)

					const query = "SELECT 1"
					targetConn.EXPECT().PrepareContext(gomock.Any(), query).Times(1).Return(targetStmt, nil)
					targetStmt.EXPECT().NumInput().AnyTimes().Return(0)
					targetStmt.EXPECT().Close().Times(1).Return(nil)

					// Prepare before BeginTx so Tx.StmtContext reuses a statement
					// that was created with a different transaction context.
					stmt, err := db.PrepareContext(context.Background(), query)
					require.NoError(t, err)
					defer stmt.Close()

					targetConn.EXPECT().BeginTx(tc.beginCtx, gomock.Any()).Times(1).Return(targetTx, nil)
					targetTx.EXPECT().Rollback().Times(1).Return(nil)
					tx, err := db.BeginTx(tc.beginCtx, nil)
					require.NoError(t, err)
					defer tx.Rollback()

					conflictCtx := atContextWithXID("different-xid")
					_, err = tx.ExecContext(conflictCtx, "UPDATE account SET balance = 10 WHERE id = 1")
					require.ErrorIs(t, err, ErrATTransactionContextConflict)
					_, err = tx.QueryContext(conflictCtx, query)
					require.ErrorIs(t, err, ErrATTransactionContextConflict)

					boundStmt := tx.StmtContext(tc.beginCtx, stmt)
					_, err = boundStmt.ExecContext(conflictCtx)
					require.ErrorIs(t, err, ErrATTransactionContextConflict)
					_, err = boundStmt.QueryContext(conflictCtx)
					require.ErrorIs(t, err, ErrATTransactionContextConflict)

					const txQuery = "SELECT 2"
					txStmt := mock.NewMockTestDriverStmt(ctrl)
					targetConn.EXPECT().PrepareContext(tc.beginCtx, txQuery).Times(1).Return(txStmt, nil)
					txStmt.EXPECT().NumInput().AnyTimes().Return(0)
					txStmt.EXPECT().Close().Times(1).Return(nil)
					preparedInTx, err := tx.PrepareContext(tc.beginCtx, txQuery)
					require.NoError(t, err)
					_, err = preparedInTx.ExecContext(conflictCtx)
					require.ErrorIs(t, err, ErrATTransactionContextConflict)

					targetStmt.EXPECT().ExecContext(tc.beginCtx, gomock.Any()).Times(1).Return(driver.ResultNoRows, nil)
					_, err = boundStmt.ExecContext(tc.beginCtx)
					require.NoError(t, err)
					require.NoError(t, tx.Rollback())
				})
			}
		})
	}
}

func expectATContextTable(t *testing.T, meta *mock.MockTableMetaCache, dbType types.DBType, targetConn driver.Conn) {
	t.Helper()
	expectATContextTableCalls(t, meta, dbType, targetConn, 1)
}

func expectATContextTableCalls(t *testing.T, meta *mock.MockTableMetaCache, dbType types.DBType, targetConn driver.Conn, calls int) {
	t.Helper()

	key := types.TableMetaKey{DBName: "seata_client", TableName: "account"}
	if dbType == types.DBTypePostgreSQL {
		key.Schema = "public"
	}
	table, err := (batchATTableCache{}).GetTableMeta(context.Background(), key)
	require.NoError(t, err)
	meta.EXPECT().ResolveTableMetaKey(gomock.Any(), targetConn, types.TableRef{TableName: "account"}).
		Times(calls).Return(key, nil)
	meta.EXPECT().GetTableMeta(gomock.Any(), key).MinTimes(calls).Return(table, nil)
}

func TestATContextSelectForUpdateUsesBoundXID(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			for _, scenario := range []string{"matched", "empty", "prepare fallback", "lock conflict"} {
				t.Run(scenario, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					db, targetConn, manager, meta := newATContextTestDB(t, ctrl, dbType)
					targetTx := mock.NewMockTestDriverTx(ctrl)

					const xid = "bound-xid"
					beginCtx := atContextWithXID(xid)
					queryCtx := context.Background()
					targetConn.EXPECT().BeginTx(beginCtx, gomock.Any()).Times(1).Return(targetTx, nil)
					targetTx.EXPECT().Rollback().Times(1).Return(nil)
					expectATContextTable(t, meta, dbType, targetConn)
					savepoint := targetConn.EXPECT().ExecContext(queryCtx, gomock.Any(), gomock.Any()).DoAndReturn(
						func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
							require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
							return driver.ResultNoRows, nil
						},
					)

					placeholder := "?"
					if dbType == types.DBTypePostgreSQL {
						placeholder = "$1"
					}
					businessSQL := "SELECT balance FROM account WHERE id = " + placeholder + " FOR UPDATE"
					args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
					var keyData, businessData [][]driver.Value
					var lockCall *gomock.Call
					if scenario != "empty" {
						keyData = [][]driver.Value{{int64(1)}}
						businessData = [][]driver.Value{{int64(100)}}
						lockCall = manager.EXPECT().LockQuery(queryCtx, rm.LockQueryParam{
							BranchType: branch.BranchTypeAT,
							ResourceId: atContextTestResourceID,
							Xid:        xid,
							LockKeys:   "account:1",
						}).Times(1).Return(scenario != "lock conflict", nil)
					}
					keyRows := &batchATRows{columns: []string{"id"}, data: keyData}
					keyQuery := targetConn.EXPECT().QueryContext(queryCtx, gomock.Not(businessSQL), args).After(savepoint)
					if scenario == "prepare fallback" {
						keyQuery.Return(nil, driver.ErrSkip)
						keyStmt := mock.NewMockTestDriverStmt(ctrl)
						prepare := targetConn.EXPECT().PrepareContext(queryCtx, gomock.Not(businessSQL)).After(keyQuery).DoAndReturn(
							func(_ context.Context, query string) (driver.Stmt, error) {
								require.Contains(t, query, "FOR UPDATE")
								require.Contains(t, query, placeholder)
								return keyStmt, nil
							},
						)
						query := keyStmt.EXPECT().QueryContext(queryCtx, args).After(prepare).Return(keyRows, nil)
						keyQuery = keyStmt.EXPECT().Close().After(query).Return(nil)
					} else {
						keyQuery.DoAndReturn(func(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
							require.Contains(t, query, "FOR UPDATE")
							require.Contains(t, query, placeholder)
							return keyRows, nil
						})
					}
					var businessRows driver.Rows = &batchATRows{columns: []string{"balance"}, data: businessData}
					var closeConflictRows *gomock.Call
					if scenario == "lock conflict" {
						conflictRows := mock.NewMockTestDriverRows(ctrl)
						closeConflictRows = conflictRows.EXPECT().Close().After(lockCall).Return(nil)
						businessRows = conflictRows
					}
					businessQuery := targetConn.EXPECT().QueryContext(queryCtx, businessSQL, args).After(keyQuery)
					if scenario == "prepare fallback" {
						businessQuery.Return(nil, driver.ErrSkip)
						stmt := mock.NewMockTestDriverStmt(ctrl)
						prepare := targetConn.EXPECT().PrepareContext(queryCtx, businessSQL).After(businessQuery).Return(stmt, nil)
						businessQuery = stmt.EXPECT().QueryContext(queryCtx, args).After(prepare).Return(businessRows, nil)
						stmt.EXPECT().Close().After(lockCall).Return(nil)
					} else {
						businessQuery.Return(businessRows, nil)
					}
					if lockCall != nil {
						lockCall.After(businessQuery)
					}
					if scenario == "lock conflict" {
						targetConn.EXPECT().ExecContext(queryCtx, gomock.Any(), gomock.Any()).After(closeConflictRows).DoAndReturn(
							func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
								require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
								return driver.ResultNoRows, nil
							},
						)
					}

					tx, err := db.BeginTx(beginCtx, nil)
					require.NoError(t, err)
					defer tx.Rollback()
					rows, err := tx.QueryContext(queryCtx, businessSQL, int64(1))
					if scenario == "lock conflict" {
						require.ErrorContains(t, err, "lock conflict")
						require.Nil(t, rows)
						require.NoError(t, tx.Rollback())
						return
					}
					require.NoError(t, err)
					defer rows.Close()

					if scenario != "empty" {
						require.True(t, rows.Next())
						var balance int64
						require.NoError(t, rows.Scan(&balance))
						require.EqualValues(t, 100, balance)
					}
					require.False(t, rows.Next())
					require.NoError(t, rows.Err())
					require.NoError(t, rows.Close())
					require.NoError(t, tx.Rollback())
				})
			}
		})
	}
}

func TestATContextIdlePreparedSelectForUpdate(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			for _, scenario := range []string{"matching XID", "different XID", "execution XID only", "prepare XID only", "lock table list", "no table", "lock conflict"} {
				t.Run(scenario, func(t *testing.T) {
					ctrl := gomock.NewController(t)
					db, targetConn, manager, meta := newATContextTestDB(t, ctrl, dbType)
					prepareCtx := atContextWithXID("prepare-xid")
					execCtx := atContextWithXID("exec-xid")
					xid := "exec-xid"
					switch scenario {
					case "matching XID":
						execCtx = prepareCtx
						xid = "prepare-xid"
					case "prepare XID only":
						execCtx = context.Background()
					case "execution XID only":
						prepareCtx = context.Background()
					}

					placeholder := "?"
					if dbType == types.DBTypePostgreSQL {
						placeholder = "$1"
					}
					query := "SELECT balance FROM account WHERE id = " + placeholder + " FOR UPDATE"
					if scenario == "lock table list" {
						query += " OF account"
					}
					if scenario == "no table" {
						query = "SELECT " + placeholder + " FOR UPDATE"
					}
					targetStmt := mock.NewMockTestDriverStmt(ctrl)
					targetConn.EXPECT().PrepareContext(prepareCtx, query).Return(targetStmt, nil)
					targetStmt.EXPECT().NumInput().Return(1)
					targetStmt.EXPECT().Close().Return(nil)
					stmt, err := db.PrepareContext(prepareCtx, query)
					require.NoError(t, err)
					defer stmt.Close()

					if scenario == "prepare XID only" || scenario == "lock table list" || scenario == "no table" {
						rows, err := stmt.QueryContext(execCtx, int64(1))
						require.ErrorContains(t, err, "transaction started with BeginTx")
						require.Nil(t, rows)
						return
					}

					expectATContextTable(t, meta, dbType, targetConn)
					targetTx := mock.NewMockTestDriverTx(ctrl)
					targetRows := mock.NewMockTestDriverRows(ctrl)
					args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
					lockable := scenario != "lock conflict"
					lockQuery := manager.EXPECT().LockQuery(execCtx, rm.LockQueryParam{
						Xid: xid, BranchType: branch.BranchTypeAT, ResourceId: atContextTestResourceID, LockKeys: "account:1",
					}).Return(lockable, nil)
					closeRows := targetRows.EXPECT().Close().Return(nil)
					gomock.InOrder(
						targetConn.EXPECT().BeginTx(execCtx, gomock.Any()).Return(targetTx, nil),
						targetConn.EXPECT().ExecContext(execCtx, gomock.Any(), nil).DoAndReturn(
							func(_ context.Context, sql string, _ []driver.NamedValue) (driver.Result, error) {
								require.True(t, strings.HasPrefix(sql, "SAVEPOINT "), sql)
								return driver.ResultNoRows, nil
							},
						),
						targetConn.EXPECT().QueryContext(execCtx, gomock.Not(query), args).
							Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
						targetStmt.EXPECT().QueryContext(execCtx, args).Return(&atContextLockingRows{targetRows}, nil),
						lockQuery,
						closeRows,
					)

					if !lockable {
						gomock.InOrder(
							targetConn.EXPECT().ExecContext(execCtx, gomock.Any(), nil).DoAndReturn(
								func(_ context.Context, sql string, _ []driver.NamedValue) (driver.Result, error) {
									require.True(t, strings.HasPrefix(sql, "ROLLBACK TO SAVEPOINT "), sql)
									return driver.ResultNoRows, nil
								},
							).After(closeRows),
							targetTx.EXPECT().Rollback().Return(nil),
						)
						rows, err := stmt.QueryContext(execCtx, int64(1))
						require.ErrorContains(t, err, "lock conflict")
						require.Nil(t, rows)
						return
					}

					targetRows.EXPECT().Columns().Return([]string{"balance"}).Times(2)
					targetRows.EXPECT().Next(gomock.Any()).DoAndReturn(func(dest []driver.Value) error {
						dest[0] = "100.00"
						return nil
					})
					rows, err := stmt.QueryContext(execCtx, int64(1))
					require.NoError(t, err)
					defer rows.Close()
					columnTypes, err := rows.ColumnTypes()
					require.NoError(t, err)
					require.Len(t, columnTypes, 1)
					column := columnTypes[0]
					require.Equal(t, "DECIMAL", column.DatabaseTypeName())
					require.Equal(t, reflect.TypeOf(""), column.ScanType())
					length, ok := column.Length()
					require.True(t, ok)
					require.EqualValues(t, 12, length)
					nullable, ok := column.Nullable()
					require.True(t, ok)
					require.True(t, nullable)
					precision, scale, ok := column.DecimalSize()
					require.True(t, ok)
					require.EqualValues(t, 10, precision)
					require.EqualValues(t, 2, scale)
					require.True(t, rows.Next())
					var balance string
					require.NoError(t, rows.Scan(&balance))
					require.Equal(t, "100.00", balance)

					targetTx.EXPECT().Commit().After(closeRows).Return(nil)
					if scenario == "matching XID" {
						targetRows.EXPECT().Next(gomock.Any()).Return(io.EOF)
						require.False(t, rows.Next())
						require.NoError(t, rows.Err())
					}
					require.NoError(t, rows.Close())
				})
			}
		})
	}
}

type atContextLockingRows struct{ driver.Rows }

func (*atContextLockingRows) ColumnTypeScanType(int) reflect.Type               { return reflect.TypeOf("") }
func (*atContextLockingRows) ColumnTypeDatabaseTypeName(int) string             { return "DECIMAL" }
func (*atContextLockingRows) ColumnTypeLength(int) (int64, bool)                { return 12, true }
func (*atContextLockingRows) ColumnTypeNullable(int) (bool, bool)               { return true, true }
func (*atContextLockingRows) ColumnTypePrecisionScale(int) (int64, int64, bool) { return 10, 2, true }

func TestATContextUpdateWithoutXIDRegistersAndFlushesBoundBranch(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			db, targetConn, manager, meta := newATContextTestDB(t, ctrl, dbType)
			targetTx := mock.NewMockTestDriverTx(ctrl)

			previousUndoConfig := undo.UndoConfig
			undo.UndoConfig = undo.Config{LogSerialization: "json", LogTable: "undo_log"}
			t.Cleanup(func() { undo.UndoConfig = previousUndoConfig })

			const xid = "bound-xid"
			const branchID = int64(123)
			beginCtx := atContextWithXID(xid)
			execCtx := context.Background()
			const businessSQL = "UPDATE account SET balance = 110 WHERE id = 1"
			targetConn.EXPECT().BeginTx(beginCtx, gomock.Any()).Times(1).Return(targetTx, nil)
			expectATContextTable(t, meta, dbType, targetConn)

			beforeImageCall := targetConn.EXPECT().QueryContext(execCtx, gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
				func(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
					require.Contains(t, query, "FOR UPDATE")
					return &batchATRows{columns: []string{"id", "balance"}, data: [][]driver.Value{{int64(1), int64(100)}}}, nil
				},
			)
			execCall := targetConn.EXPECT().ExecContext(execCtx, businessSQL, gomock.Any()).Times(1).Return(driver.RowsAffected(1), nil)
			afterImageCall := targetConn.EXPECT().QueryContext(execCtx, gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
				func(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
					require.NotContains(t, query, "FOR UPDATE")
					return &batchATRows{columns: []string{"id", "balance"}, data: [][]driver.Value{{int64(1), int64(110)}}}, nil
				},
			)
			registerCall := manager.EXPECT().BranchRegister(gomock.Any(), rm.BranchRegisterParam{
				BranchType: branch.BranchTypeAT,
				ResourceId: atContextTestResourceID,
				Xid:        xid,
				LockKeys:   "ACCOUNT:1;",
			}).Times(1).Return(branchID, nil)
			undoStmt := mock.NewMockTestDriverStmt(ctrl)
			prepareUndoCall := targetConn.EXPECT().PrepareContext(gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
				func(_ context.Context, query string) (driver.Stmt, error) {
					require.Contains(t, query, "INSERT INTO undo_log")
					return undoStmt, nil
				},
			)
			flushUndoCall := undoStmt.EXPECT().ExecContext(gomock.Any(), gomock.Any()).Times(1).DoAndReturn(
				func(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
					require.Len(t, args, 5)
					require.EqualValues(t, branchID, args[0].Value)
					require.Equal(t, xid, args[1].Value)
					log, err := (&undoparser.JsonParser{}).Decode(args[3].Value.([]byte))
					require.NoError(t, err)
					require.Equal(t, xid, log.Xid)
					require.EqualValues(t, branchID, log.BranchID)
					require.Len(t, log.Logs, 1)
					require.EqualValues(t, 100, log.Logs[0].BeforeImage.Rows[0].GetColumnMap()["balance"].Value)
					require.EqualValues(t, 110, log.Logs[0].AfterImage.Rows[0].GetColumnMap()["balance"].Value)
					return driver.ResultNoRows, nil
				},
			)
			closeUndoCall := undoStmt.EXPECT().Close().Times(1).Return(nil)
			commitCall := targetTx.EXPECT().Commit().Times(1).Return(nil)
			reportCall := manager.EXPECT().BranchReport(gomock.Any(), rm.BranchReportParam{
				BranchType: branch.BranchTypeAT,
				Xid:        xid,
				BranchId:   branchID,
				Status:     branch.BranchStatusPhaseoneDone,
			}).Times(1).Return(nil)
			gomock.InOrder(beforeImageCall, execCall, afterImageCall, registerCall, prepareUndoCall, flushUndoCall, closeUndoCall, commitCall, reportCall)

			tx, err := db.BeginTx(beginCtx, nil)
			require.NoError(t, err)
			defer tx.Rollback()
			_, err = tx.ExecContext(execCtx, businessSQL)
			require.NoError(t, err)
			require.NoError(t, tx.Commit())
		})
	}
}

func TestATContextReusesConnectionAfterTransactionEnds(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			db, targetConn, _, _ := newATContextTestDB(t, ctrl, dbType)

			plainCtx := context.Background()
			firstCtx := atContextWithXID("first-xid")
			secondCtx := atContextWithXID("second-xid")
			beginErr := errors.New("begin failed")
			firstTx := mock.NewMockTestDriverTx(ctrl)
			secondTx := mock.NewMockTestDriverTx(ctrl)
			localTx := mock.NewMockTestDriverTx(ctrl)
			const query = "SELECT 1"
			gomock.InOrder(
				targetConn.EXPECT().BeginTx(firstCtx, gomock.Any()).Return(nil, beginErr),
				targetConn.EXPECT().BeginTx(secondCtx, gomock.Any()).Return(firstTx, nil),
				targetConn.EXPECT().ExecContext(secondCtx, query, gomock.Any()).Return(driver.ResultNoRows, nil),
				firstTx.EXPECT().Commit().Return(nil),
				targetConn.EXPECT().BeginTx(firstCtx, gomock.Any()).Return(secondTx, nil),
				targetConn.EXPECT().ExecContext(firstCtx, query, gomock.Any()).Return(driver.ResultNoRows, nil),
				secondTx.EXPECT().Rollback().Return(nil),
				targetConn.EXPECT().BeginTx(plainCtx, gomock.Any()).Return(localTx, nil),
				targetConn.EXPECT().ExecContext(plainCtx, query, gomock.Any()).Return(driver.ResultNoRows, nil),
				localTx.EXPECT().Commit().Return(nil),
			)

			conn, err := db.Conn(plainCtx)
			require.NoError(t, err)
			defer conn.Close()
			_, err = conn.BeginTx(firstCtx, nil)
			require.ErrorIs(t, err, beginErr)

			tx, err := conn.BeginTx(secondCtx, nil)
			require.NoError(t, err)
			_, err = tx.ExecContext(secondCtx, query)
			require.NoError(t, err)
			require.NoError(t, tx.Commit())

			tx, err = conn.BeginTx(firstCtx, nil)
			require.NoError(t, err)
			_, err = tx.ExecContext(secondCtx, query)
			require.ErrorIs(t, err, ErrATTransactionContextConflict)
			_, err = tx.ExecContext(firstCtx, query)
			require.NoError(t, err)
			require.NoError(t, tx.Rollback())

			tx, err = conn.BeginTx(plainCtx, nil)
			require.NoError(t, err)
			_, err = tx.ExecContext(firstCtx, query)
			require.ErrorIs(t, err, ErrATTransactionContextConflict)
			_, err = tx.ExecContext(plainCtx, query)
			require.NoError(t, err)
			require.NoError(t, tx.Commit())
		})
	}
}

func TestATContextAutomaticTransactionsUseEachExecutionContext(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			CleanTxHooks()
			t.Cleanup(CleanTxHooks)
			ctrl := gomock.NewController(t)
			db, targetConn, _, _ := newATContextTestDB(t, ctrl, dbType)
			plainCtx := context.Background()
			prepareCtx := atContextWithXID("prepare-xid")
			firstCtx := atContextWithXID("first-xid")
			secondCtx := atContextWithXID("second-xid")

			var committedXIDs []string
			RegisterTxHook(&mockTxHook{beforeCommit: func(tx *Tx) error {
				require.Equal(t, types.ATMode, tx.tranCtx.TransactionMode)
				committedXIDs = append(committedXIDs, tx.tranCtx.XID)
				return nil
			}})

			const query = "SELECT 1"
			targetStmt := mock.NewMockTestDriverStmt(ctrl)
			// Expose only the legacy driver.Stmt methods to the proxy.
			legacyStmt := struct{ driver.Stmt }{targetStmt}
			targetStmt.EXPECT().NumInput().AnyTimes().Return(0)
			targetStmt.EXPECT().Close().Times(1).Return(nil)
			firstTx := mock.NewMockTestDriverTx(ctrl)
			secondTx := mock.NewMockTestDriverTx(ctrl)
			gomock.InOrder(
				targetConn.EXPECT().PrepareContext(prepareCtx, query).Return(legacyStmt, nil),
				targetConn.EXPECT().BeginTx(firstCtx, gomock.Any()).Return(firstTx, nil),
				targetConn.EXPECT().ExecContext(firstCtx, query, gomock.Any()).Return(driver.ResultNoRows, nil),
				firstTx.EXPECT().Commit().Return(nil),
				targetStmt.EXPECT().Query(gomock.Any()).Return(&atContextTypedRows{batchATRows{columns: []string{"id"}}}, nil),
				targetConn.EXPECT().BeginTx(secondCtx, gomock.Any()).Return(secondTx, nil),
				targetConn.EXPECT().ExecContext(secondCtx, query, gomock.Any()).Return(driver.ResultNoRows, nil),
				secondTx.EXPECT().Commit().Return(nil),
				targetStmt.EXPECT().Exec(gomock.Any()).Return(driver.ResultNoRows, nil),
			)

			conn, err := db.Conn(plainCtx)
			require.NoError(t, err)
			defer conn.Close()
			stmt, err := conn.PrepareContext(prepareCtx, query)
			require.NoError(t, err)
			defer stmt.Close()

			_, err = conn.ExecContext(firstCtx, query)
			require.NoError(t, err)
			require.Equal(t, []string{"first-xid"}, committedXIDs)

			rows, err := stmt.QueryContext(secondCtx)
			require.NoError(t, err)
			defer rows.Close()
			require.Equal(t, []string{"first-xid"}, committedXIDs)
			columnTypes, err := rows.ColumnTypes()
			require.NoError(t, err)
			require.Len(t, columnTypes, 1)
			require.Equal(t, "BIGINT", columnTypes[0].DatabaseTypeName())
			require.NoError(t, rows.Close())
			require.Equal(t, []string{"first-xid"}, committedXIDs)

			_, err = conn.ExecContext(secondCtx, query)
			require.NoError(t, err)
			_, err = stmt.Exec()
			require.NoError(t, err)
			require.Equal(t, []string{"first-xid", "second-xid"}, committedXIDs)
		})
	}
}

type atContextTypedRows struct{ batchATRows }

func (*atContextTypedRows) ColumnTypeDatabaseTypeName(int) string { return "BIGINT" }

func TestATContextIdlePreparedWriteDoesNotDropATIntent(t *testing.T) {
	for _, dbType := range []types.DBType{types.DBTypeMySQL, types.DBTypePostgreSQL} {
		t.Run(dbType.String(), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			db, targetConn, _, _ := newATContextTestDB(t, ctrl, dbType)
			xidCtx := atContextWithXID("bound-xid")
			prepareCtx := xidCtx
			execCtx := context.Background()
			if dbType == types.DBTypePostgreSQL {
				prepareCtx, execCtx = execCtx, prepareCtx
			}

			const query = "UPDATE account SET balance = 10 WHERE id = 1"
			targetStmt := mock.NewMockTestDriverStmt(ctrl)
			targetConn.EXPECT().PrepareContext(prepareCtx, query).Return(targetStmt, nil)
			targetStmt.EXPECT().NumInput().Return(0)
			targetStmt.EXPECT().Close().Return(nil)

			stmt, err := db.PrepareContext(prepareCtx, query)
			require.NoError(t, err)
			defer stmt.Close()
			_, err = stmt.ExecContext(execCtx)
			require.ErrorContains(t, err, "transaction started with BeginTx")
		})
	}
}

func TestATContextAutomaticExecRollsBackCommitPanic(t *testing.T) {
	CleanTxHooks()
	t.Cleanup(CleanTxHooks)
	ctrl := gomock.NewController(t)
	db, targetConn, _, _ := newATContextTestDB(t, ctrl, types.DBTypeMySQL)
	ctx := atContextWithXID("bound-xid")
	panicValue := errors.New("before commit panic")
	RegisterTxHook(&mockTxHook{beforeCommit: func(*Tx) error { panic(panicValue) }})

	targetTx := mock.NewMockTestDriverTx(ctrl)
	nextTx := mock.NewMockTestDriverTx(ctrl)
	gomock.InOrder(
		targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Return(targetTx, nil),
		targetConn.EXPECT().ExecContext(ctx, "SELECT 1", gomock.Any()).Return(driver.ResultNoRows, nil),
		targetTx.EXPECT().Rollback().Return(nil),
		targetConn.EXPECT().BeginTx(context.Background(), gomock.Any()).Return(nextTx, nil),
		nextTx.EXPECT().Rollback().Return(nil),
	)

	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	require.PanicsWithValue(t, panicValue, func() { _, _ = conn.ExecContext(ctx, "SELECT 1") })

	tx, err := conn.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
}

func TestATContextLegacyBeginReleasesConnection(t *testing.T) {
	for _, finish := range []string{"commit", "rollback", "begin error"} {
		t.Run(finish, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			db, targetConn, _, _ := newATContextTestDB(t, ctrl, types.DBTypePostgreSQL)
			ctx := atContextWithXID("bound-xid")
			legacyTx := mock.NewMockTestDriverTx(ctrl)
			nextTx := mock.NewMockTestDriverTx(ctrl)
			beginErr := errors.New("legacy begin failed")

			switch finish {
			case "commit":
				targetConn.EXPECT().Begin().Return(legacyTx, nil)
				commit := legacyTx.EXPECT().Commit().Return(nil)
				legacyTx.EXPECT().Rollback().After(commit).Return(sql.ErrTxDone)
			case "rollback":
				targetConn.EXPECT().Begin().Return(legacyTx, nil)
				legacyTx.EXPECT().Rollback().Return(nil)
			default:
				targetConn.EXPECT().Begin().Return(nil, beginErr)
			}
			targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Return(nextTx, nil)
			nextTx.EXPECT().Rollback().Return(nil)

			conn, err := db.Conn(context.Background())
			require.NoError(t, err)
			defer conn.Close()
			require.NoError(t, conn.Raw(func(raw any) error {
				tx, err := raw.(driver.Conn).Begin()
				if finish == "begin error" {
					require.ErrorIs(t, err, beginErr)
					return nil
				}
				require.NoError(t, err)
				if finish == "commit" {
					defer func() { require.ErrorIs(t, tx.Rollback(), sql.ErrTxDone) }()
					return tx.Commit()
				}
				return tx.Rollback()
			}))

			tx, err := conn.BeginTx(ctx, nil)
			require.NoError(t, err)
			require.NoError(t, tx.Rollback())
		})
	}
}

func TestATContextSelectForUpdateCleanupBadConnDoesNotReplay(t *testing.T) {
	prevLockConfig := atexec.LockConfig
	atexec.LockConfig = rm.LockConfig{
		RetryTimes:    1,
		RetryInterval: time.Millisecond,
	}
	t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

	tests := []struct {
		name             string
		rowsCloseErr     error
		savepointRollErr error
		outerRollbackErr error
	}{
		{
			name:             "savepoint rollback ErrBadConn and outer rollback ErrBadConn",
			savepointRollErr: driver.ErrBadConn,
			outerRollbackErr: driver.ErrBadConn,
		},
		{
			name:             "wrapped savepoint rollback ErrBadConn and outer rollback succeeds",
			savepointRollErr: fmt.Errorf("rollback failed: %w", driver.ErrBadConn),
		},
		{
			name:             "savepoint rollback ErrBadConn and outer rollback succeeds",
			savepointRollErr: driver.ErrBadConn,
		},
		{
			name:             "outer rollback ErrBadConn after savepoint rollback",
			outerRollbackErr: driver.ErrBadConn,
		},
		{
			name:         "rows close ErrBadConn after lock conflict",
			rowsCloseErr: driver.ErrBadConn,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			targetConn := mock.NewMockTestDriverConn(ctrl)
			var closeCount atomic.Int32
			targetConn.EXPECT().Close().Times(1).DoAndReturn(func() error {
				closeCount.Add(1)
				return nil
			})
			target := mock.NewMockTestDriverConnector(ctrl)
			target.EXPECT().Connect(gomock.Any()).Times(1).Return(targetConn, nil)

			manager := mock.NewMockDataSourceManager(ctrl)
			manager.SetBranchType(branch.BranchTypeAT)
			registerResourceManagerForTest(t, manager)

			meta := mock.NewMockTableMetaCache(ctrl)
			db := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
				target: target,
				res: &DBResource{
					dbType:     types.DBTypeMySQL,
					resourceID: atContextTestResourceID,
					metaCache:  meta,
				},
				dbType: types.DBTypeMySQL,
				dbName: "seata_client",
			}})
			defer func() { require.NoError(t, db.Close()) }()

			ctx := atContextWithXID("bound-xid")
			const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"
			args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
			targetTx := mock.NewMockTestDriverTx(ctrl)
			businessRows := mock.NewMockTestDriverRows(ctrl)

			expectATContextTable(t, meta, types.DBTypeMySQL, targetConn)
			var execCalls atomic.Int32
			gomock.InOrder(
				targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(targetTx, nil),
				targetConn.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).DoAndReturn(
					func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
						require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
						return driver.ResultNoRows, nil
					},
				),
				targetConn.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).
					Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
				targetConn.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).DoAndReturn(
					func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
						execCalls.Add(1)
						return businessRows, nil
					},
				),
				manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
					BranchType: branch.BranchTypeAT,
					ResourceId: atContextTestResourceID,
					Xid:        "bound-xid",
					LockKeys:   "account:1",
				}).Times(1).Return(false, nil),
				businessRows.EXPECT().Close().Times(1).Return(tc.rowsCloseErr),
				targetConn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).Times(1).DoAndReturn(
					func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
						require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
						return driver.ResultNoRows, tc.savepointRollErr
					},
				),
				targetTx.EXPECT().Rollback().Times(1).Return(tc.outerRollbackErr),
			)

			rows, err := db.QueryContext(ctx, businessSQL, int64(1))
			require.Nil(t, rows)
			require.Error(t, err)
			require.ErrorContains(t, err, "lock conflict error")
			require.ErrorContains(t, err, driver.ErrBadConn.Error())
			require.NotErrorIs(t, err, driver.ErrBadConn)
			require.Equal(t, int32(1), execCalls.Load())
			require.Equal(t, int32(1), closeCount.Load())
		})
	}
}

func TestATContextSelectForUpdateOrdinaryCloseErrorPreservesCallerTx(t *testing.T) {
	prevLockConfig := atexec.LockConfig
	atexec.LockConfig = rm.LockConfig{
		RetryTimes:    3,
		RetryInterval: time.Millisecond,
	}
	t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

	ctrl := gomock.NewController(t)
	targetConn := mock.NewMockTestDriverConn(ctrl)
	targetConn.EXPECT().Close().Times(1).Return(nil)
	target := mock.NewMockTestDriverConnector(ctrl)
	target.EXPECT().Connect(gomock.Any()).Times(1).Return(targetConn, nil)

	manager := mock.NewMockDataSourceManager(ctrl)
	manager.SetBranchType(branch.BranchTypeAT)
	registerResourceManagerForTest(t, manager)

	meta := mock.NewMockTableMetaCache(ctrl)
	db := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
		target: target,
		res: &DBResource{
			dbType:     types.DBTypeMySQL,
			resourceID: atContextTestResourceID,
			metaCache:  meta,
		},
		dbType: types.DBTypeMySQL,
		dbName: "seata_client",
	}})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	ctx := atContextWithXID("bound-xid")
	const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"
	const followUpSQL = "SELECT 1"
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
	ordinaryCloseErr := errors.New("rows close failed")

	targetTx := mock.NewMockTestDriverTx(ctrl)
	businessRows := mock.NewMockTestDriverRows(ctrl)
	followUpRows := &batchATRows{columns: []string{"val"}, data: [][]driver.Value{{int64(1)}}}

	expectATContextTable(t, meta, types.DBTypeMySQL, targetConn)
	var execCalls atomic.Int32
	gomock.InOrder(
		targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(targetTx, nil),
		targetConn.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).DoAndReturn(
			func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
				require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
				return driver.ResultNoRows, nil
			},
		),
		targetConn.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).
			Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
		targetConn.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).DoAndReturn(
			func(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
				execCalls.Add(1)
				return businessRows, nil
			},
		),
		manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
			BranchType: branch.BranchTypeAT,
			ResourceId: atContextTestResourceID,
			Xid:        "bound-xid",
			LockKeys:   "account:1",
		}).Times(1).Return(false, nil),
		businessRows.EXPECT().Close().Times(1).Return(ordinaryCloseErr),
		targetConn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).Times(1).DoAndReturn(
			func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
				require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
				return driver.ResultNoRows, nil
			},
		),
		targetConn.EXPECT().QueryContext(ctx, followUpSQL, []driver.NamedValue{}).Times(1).Return(followUpRows, nil),
		targetTx.EXPECT().Rollback().Times(1).Return(nil),
	)
	targetTx.EXPECT().Commit().Times(0)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)

	rows, err := tx.QueryContext(ctx, businessSQL, int64(1))
	require.Nil(t, rows)
	require.Error(t, err)
	require.ErrorIs(t, err, ordinaryCloseErr)
	require.ErrorContains(t, err, "lock conflict error")
	require.NotErrorIs(t, err, driver.ErrBadConn)
	require.Equal(t, int32(1), execCalls.Load())

	// The caller-managed transaction and underlying connection must remain usable.
	followUp, err := tx.QueryContext(ctx, followUpSQL)
	require.NoError(t, err)
	require.True(t, followUp.Next())
	var val int64
	require.NoError(t, followUp.Scan(&val))
	require.EqualValues(t, 1, val)
	require.NoError(t, followUp.Close())

	require.NoError(t, tx.Rollback())
}

func TestATContextSelectForUpdateOrdinarySavepointRollbackInvalidatesCallerTx(t *testing.T) {
	prevLockConfig := atexec.LockConfig
	atexec.LockConfig = rm.LockConfig{
		RetryTimes:    3,
		RetryInterval: time.Millisecond,
	}
	t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

	ctrl := gomock.NewController(t)
	targetConn := mock.NewMockTestDriverConn(ctrl)
	var closeCount atomic.Int32
	targetConn.EXPECT().Close().Times(1).DoAndReturn(func() error {
		closeCount.Add(1)
		return nil
	})
	target := mock.NewMockTestDriverConnector(ctrl)
	target.EXPECT().Connect(gomock.Any()).Times(1).Return(targetConn, nil)

	manager := mock.NewMockDataSourceManager(ctrl)
	manager.SetBranchType(branch.BranchTypeAT)
	registerResourceManagerForTest(t, manager)

	meta := mock.NewMockTableMetaCache(ctrl)
	db := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
		target: target,
		res: &DBResource{
			dbType:     types.DBTypeMySQL,
			resourceID: atContextTestResourceID,
			metaCache:  meta,
		},
		dbType: types.DBTypeMySQL,
		dbName: "seata_client",
	}})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	ctx := atContextWithXID("bound-xid")
	const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
	savepointRollErr := errors.New("savepoint does not exist")

	targetTx := mock.NewMockTestDriverTx(ctrl)
	businessRows := mock.NewMockTestDriverRows(ctrl)
	expectATContextTable(t, meta, types.DBTypeMySQL, targetConn)
	gomock.InOrder(
		targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(targetTx, nil),
		targetConn.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).DoAndReturn(
			func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
				require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
				return driver.ResultNoRows, nil
			},
		),
		targetConn.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).
			Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
		targetConn.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).Return(businessRows, nil),
		manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
			BranchType: branch.BranchTypeAT,
			ResourceId: atContextTestResourceID,
			Xid:        "bound-xid",
			LockKeys:   "account:1",
		}).Times(1).Return(false, nil),
		businessRows.EXPECT().Close().Times(1).Return(nil),
		targetConn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).Times(1).DoAndReturn(
			func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
				require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
				return driver.ResultNoRows, savepointRollErr
			},
		),
		targetTx.EXPECT().Rollback().Times(1).Return(nil),
	)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)

	rows, err := tx.QueryContext(ctx, businessSQL, int64(1))
	require.Nil(t, rows)
	require.ErrorIs(t, err, savepointRollErr)
	require.ErrorContains(t, err, "lock conflict error")
	require.NotErrorIs(t, err, driver.ErrBadConn)

	// Connection was invalidated by failed savepoint rollback, blocking further tx work.
	_, err = tx.QueryContext(ctx, "SELECT 1")
	require.ErrorIs(t, err, driver.ErrBadConn)

	require.NoError(t, tx.Rollback())
	require.Equal(t, int32(1), closeCount.Load())
}

func TestATContextSelectForUpdatePreExecutionBadConnRetries(t *testing.T) {
	prevLockConfig := atexec.LockConfig
	atexec.LockConfig = rm.LockConfig{
		RetryTimes:    1,
		RetryInterval: time.Millisecond,
	}
	t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

	ctrl := gomock.NewController(t)
	conn1 := mock.NewMockTestDriverConn(ctrl)
	conn2 := mock.NewMockTestDriverConn(ctrl)
	tx1 := mock.NewMockTestDriverTx(ctrl)
	tx2 := mock.NewMockTestDriverTx(ctrl)

	target := mock.NewMockTestDriverConnector(ctrl)
	gomock.InOrder(
		target.EXPECT().Connect(gomock.Any()).Times(1).Return(conn1, nil),
		target.EXPECT().Connect(gomock.Any()).Times(1).Return(conn2, nil),
	)

	manager := mock.NewMockDataSourceManager(ctrl)
	manager.SetBranchType(branch.BranchTypeAT)
	registerResourceManagerForTest(t, manager)

	meta := mock.NewMockTableMetaCache(ctrl)
	db := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
		target: target,
		res: &DBResource{
			dbType:     types.DBTypeMySQL,
			resourceID: atContextTestResourceID,
			metaCache:  meta,
		},
		dbType: types.DBTypeMySQL,
		dbName: "seata_client",
	}})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	ctx := atContextWithXID("bound-xid")
	const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}

	tableKey := types.TableMetaKey{DBName: "seata_client", TableName: "account"}
	table, err := (batchATTableCache{}).GetTableMeta(context.Background(), tableKey)
	require.NoError(t, err)
	meta.EXPECT().ResolveTableMetaKey(gomock.Any(), conn1, types.TableRef{TableName: "account"}).Times(1).Return(tableKey, nil)
	meta.EXPECT().ResolveTableMetaKey(gomock.Any(), conn2, types.TableRef{TableName: "account"}).Times(1).Return(tableKey, nil)
	meta.EXPECT().GetTableMeta(gomock.Any(), tableKey).Times(2).Return(table, nil)
	gomock.InOrder(
		conn1.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(tx1, nil),
		conn1.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).Return(nil, driver.ErrBadConn),
		tx1.EXPECT().Rollback().Times(1).Return(nil),
		conn1.EXPECT().Close().Times(1).Return(nil),
		conn2.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(tx2, nil),
		conn2.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).Return(driver.ResultNoRows, nil),
		conn2.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).
			Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
		conn2.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).
			Return(&batchATRows{columns: []string{"balance"}, data: [][]driver.Value{{int64(100)}}}, nil),
		manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
			BranchType: branch.BranchTypeAT,
			ResourceId: atContextTestResourceID,
			Xid:        "bound-xid",
			LockKeys:   "account:1",
		}).Times(1).Return(true, nil),
		tx2.EXPECT().Commit().Times(1).Return(nil),
		conn2.EXPECT().ResetSession(gomock.Any()).AnyTimes().Return(nil),
		conn2.EXPECT().Close().Times(1).Return(nil),
	)

	rows, err := db.QueryContext(ctx, businessSQL, int64(1))
	require.NoError(t, err)
	require.True(t, rows.Next())
	var balance int64
	require.NoError(t, rows.Scan(&balance))
	require.EqualValues(t, 100, balance)
	require.NoError(t, rows.Close())
}

type innoDBRowLock struct {
	sem chan struct{}
}

func newInnoDBRowLock() *innoDBRowLock {
	return &innoDBRowLock{sem: make(chan struct{}, 1)}
}

func (l *innoDBRowLock) acquire(ctx context.Context, held *atomic.Bool) error {
	if held != nil && held.Load() {
		return nil
	}
	select {
	case l.sem <- struct{}{}:
		if held != nil {
			held.Store(true)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *innoDBRowLock) release(held *atomic.Bool) {
	if held != nil && held.Swap(false) {
		<-l.sem
	}
}

func setupInnoDBAttemptExpectations(
	t *testing.T,
	ctrl *gomock.Controller,
	conn *mock.MockTestDriverConn,
	tx *mock.MockTestDriverTx,
	ctx context.Context,
	businessSQL string,
	rowLock *innoDBRowLock,
	held *atomic.Bool,
	conflict bool,
) *gomock.Call {
	t.Helper()
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
	savepoint := conn.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).DoAndReturn(
		func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
			require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
			return driver.ResultNoRows, nil
		},
	)
	pkQuery := conn.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).After(savepoint).DoAndReturn(
		func(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
			if err := rowLock.acquire(ctx, held); err != nil {
				return nil, err
			}
			return &batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil
		},
	)
	var bizRows driver.Rows = &batchATRows{columns: []string{"balance"}, data: [][]driver.Value{{int64(100)}}}
	if conflict {
		mockRows := mock.NewMockTestDriverRows(ctrl)
		mockRows.EXPECT().Close().Times(1).Return(nil)
		bizRows = mockRows
	}
	bizQuery := conn.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).After(pkQuery).DoAndReturn(
		func(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
			if err := rowLock.acquire(ctx, held); err != nil {
				return nil, err
			}
			return bizRows, nil
		},
	)
	if !conflict {
		return bizQuery
	}
	// InnoDB ROLLBACK TO SAVEPOINT retains row locks acquired in the transaction.
	return conn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).Times(1).After(bizQuery).DoAndReturn(
		func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
			require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
			return driver.ResultNoRows, nil
		},
	)
}

func startCompetingInnoDBUndo(
	ctx context.Context,
	competingDB *sql.DB,
	conflictSeen <-chan struct{},
	globalLockHeld *atomic.Bool,
) (undoAttempting <-chan struct{}, undoDone <-chan error) {
	attempting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		select {
		case <-conflictSeen:
		case <-ctx.Done():
			done <- ctx.Err()
			return
		}
		undoTx, err := competingDB.BeginTx(ctx, nil)
		if err != nil {
			done <- err
			return
		}
		close(attempting)
		if _, err = undoTx.ExecContext(ctx, "UPDATE account SET balance = 100 WHERE id = 1"); err != nil {
			_ = undoTx.Rollback()
			done <- err
			return
		}
		if err = undoTx.Commit(); err != nil {
			done <- err
			return
		}
		globalLockHeld.Store(false)
		done <- nil
	}()
	return attempting, done
}

func TestATContextSelectForUpdateTwoConnectionInnoDBLockRelease(t *testing.T) {
	const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"

	setup := func(t *testing.T, retryInterval time.Duration) (
		*gomock.Controller,
		*sql.DB,
		*sql.DB,
		*mock.MockTestDriverConn,
		*mock.MockDataSourceManager,
		*innoDBRowLock,
		*atomic.Bool,
	) {
		t.Helper()
		prevLockConfig := atexec.LockConfig
		atexec.LockConfig = rm.LockConfig{
			RetryTimes:    3,
			RetryInterval: retryInterval,
		}
		t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

		ctrl := gomock.NewController(t)
		rowLock := newInnoDBRowLock()

		atTargetConn := mock.NewMockTestDriverConn(ctrl)
		atTargetConn.EXPECT().ResetSession(gomock.Any()).AnyTimes().Return(nil)
		atTargetConn.EXPECT().Close().Times(1).Return(nil)
		atTarget := mock.NewMockTestDriverConnector(ctrl)
		atTarget.EXPECT().Connect(gomock.Any()).Times(1).Return(atTargetConn, nil)

		competingConn := mock.NewMockTestDriverConn(ctrl)
		competingTx := mock.NewMockTestDriverTx(ctrl)
		var competingHeld atomic.Bool
		competingConn.EXPECT().BeginTx(gomock.Any(), gomock.Any()).Times(1).Return(competingTx, nil)
		competingConn.EXPECT().ExecContext(gomock.Any(), "UPDATE account SET balance = 100 WHERE id = 1", gomock.Any()).
			Times(1).DoAndReturn(func(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
			if err := rowLock.acquire(ctx, &competingHeld); err != nil {
				return nil, err
			}
			return driver.ResultNoRows, nil
		})
		competingTx.EXPECT().Commit().Times(1).DoAndReturn(func() error {
			rowLock.release(&competingHeld)
			return nil
		})
		competingConn.EXPECT().ResetSession(gomock.Any()).AnyTimes().Return(nil)
		competingConn.EXPECT().Close().Times(1).Return(nil)
		competingTarget := mock.NewMockTestDriverConnector(ctrl)
		competingTarget.EXPECT().Connect(gomock.Any()).Times(1).Return(competingConn, nil)

		manager := mock.NewMockDataSourceManager(ctrl)
		manager.SetBranchType(branch.BranchTypeAT)
		registerResourceManagerForTest(t, manager)

		meta := mock.NewMockTableMetaCache(ctrl)
		expectATContextTableCalls(t, meta, types.DBTypeMySQL, atTargetConn, 2)

		atDB := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
			target: atTarget,
			res: &DBResource{
				dbType:     types.DBTypeMySQL,
				resourceID: atContextTestResourceID,
				metaCache:  meta,
			},
			dbType: types.DBTypeMySQL,
			dbName: "seata_client",
		}})
		t.Cleanup(func() { require.NoError(t, atDB.Close()) })

		competingDB := sql.OpenDB(competingTarget)
		t.Cleanup(func() { require.NoError(t, competingDB.Close()) })

		return ctrl, atDB, competingDB, atTargetConn, manager, rowLock, &competingHeld
	}

	t.Run("framework_created_tx_releases_row_lock_before_backoff", func(t *testing.T) {
		ctrl, atDB, competingDB, atConn, manager, rowLock, competingHeld := setup(t, 5*time.Millisecond)
		ctx, cancel := context.WithTimeout(atContextWithXID("bound-xid"), 3*time.Second)
		defer cancel()

		var (
			globalLockHeld atomic.Bool
			tx1Held        atomic.Bool
			tx2Held        atomic.Bool
			tx1RolledBack  atomic.Bool
			tx2Committed   atomic.Bool
		)
		globalLockHeld.Store(true)
		conflictSeen := make(chan struct{})
		_, undoDone := startCompetingInnoDBUndo(ctx, competingDB, conflictSeen, &globalLockHeld)

		tx1 := mock.NewMockTestDriverTx(ctrl)
		tx2 := mock.NewMockTestDriverTx(ctrl)
		tx1.EXPECT().Commit().Times(0)
		tx2.EXPECT().Rollback().Times(0)

		begin1 := atConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(tx1, nil)
		spRollback1 := setupInnoDBAttemptExpectations(t, ctrl, atConn, tx1, ctx, businessSQL, rowLock, &tx1Held, true)
		rollback1 := tx1.EXPECT().Rollback().Times(1).After(spRollback1).DoAndReturn(func() error {
			rowLock.release(&tx1Held)
			tx1RolledBack.Store(true)
			return nil
		})
		begin2 := atConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).After(rollback1).DoAndReturn(
			func(context.Context, driver.TxOptions) (driver.Tx, error) {
				require.True(t, tx1RolledBack.Load())
				select {
				case err := <-undoDone:
					require.NoError(t, err)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				require.False(t, globalLockHeld.Load())
				return tx2, nil
			},
		)
		biz2 := setupInnoDBAttemptExpectations(t, ctrl, atConn, tx2, ctx, businessSQL, rowLock, &tx2Held, false)
		biz2.After(begin2)
		tx2.EXPECT().Commit().Times(1).After(biz2).DoAndReturn(func() error {
			rowLock.release(&tx2Held)
			tx2Committed.Store(true)
			return nil
		})

		var lockQueries atomic.Int32
		gomock.InOrder(
			manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
				BranchType: branch.BranchTypeAT,
				ResourceId: atContextTestResourceID,
				Xid:        "bound-xid",
				LockKeys:   "account:1",
			}).Times(1).After(begin1).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				lockQueries.Add(1)
				close(conflictSeen)
				return false, nil
			}),
			manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
				BranchType: branch.BranchTypeAT,
				ResourceId: atContextTestResourceID,
				Xid:        "bound-xid",
				LockKeys:   "account:1",
			}).Times(1).After(biz2).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				lockQueries.Add(1)
				return !globalLockHeld.Load(), nil
			}),
		)

		rows, err := atDB.QueryContext(ctx, businessSQL, int64(1))
		require.NoError(t, err)
		require.False(t, tx2Committed.Load())
		require.True(t, rows.Next())
		var balance int64
		require.NoError(t, rows.Scan(&balance))
		require.EqualValues(t, 100, balance)
		require.NoError(t, rows.Close())
		require.True(t, tx2Committed.Load())
		require.True(t, tx1RolledBack.Load())
		require.False(t, competingHeld.Load())
		require.Equal(t, int32(2), lockQueries.Load())
	})

	t.Run("caller_managed_mysql_tx_propagates_conflict_without_backoff_deadlock", func(t *testing.T) {
		// RetryInterval exceeds the test context timeout so any backoff sleep would fail the test.
		ctrl, atDB, competingDB, atConn, manager, rowLock, competingHeld := setup(t, 30*time.Second)
		ctx, cancel := context.WithTimeout(atContextWithXID("bound-xid"), 3*time.Second)
		defer cancel()

		var (
			globalLockHeld atomic.Bool
			tx1Held        atomic.Bool
			tx2Held        atomic.Bool
			tx2Committed   atomic.Bool
		)
		globalLockHeld.Store(true)
		conflictSeen := make(chan struct{})
		undoAttempting, undoDone := startCompetingInnoDBUndo(ctx, competingDB, conflictSeen, &globalLockHeld)

		tx1 := mock.NewMockTestDriverTx(ctrl)
		tx2 := mock.NewMockTestDriverTx(ctrl)
		tx1.EXPECT().Commit().Times(0)
		tx2.EXPECT().Rollback().Times(0)

		begin1 := atConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(tx1, nil)
		spRollback1 := setupInnoDBAttemptExpectations(t, ctrl, atConn, tx1, ctx, businessSQL, rowLock, &tx1Held, true)
		rollback1 := tx1.EXPECT().Rollback().Times(1).After(spRollback1).DoAndReturn(func() error {
			rowLock.release(&tx1Held)
			return nil
		})
		begin2 := atConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).After(rollback1).Return(tx2, nil)
		biz2 := setupInnoDBAttemptExpectations(t, ctrl, atConn, tx2, ctx, businessSQL, rowLock, &tx2Held, false)
		biz2.After(begin2)
		tx2.EXPECT().Commit().Times(1).After(biz2).DoAndReturn(func() error {
			rowLock.release(&tx2Held)
			tx2Committed.Store(true)
			return nil
		})

		var lockQueries atomic.Int32
		gomock.InOrder(
			manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
				BranchType: branch.BranchTypeAT,
				ResourceId: atContextTestResourceID,
				Xid:        "bound-xid",
				LockKeys:   "account:1",
			}).Times(1).After(begin1).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				lockQueries.Add(1)
				close(conflictSeen)
				return false, nil
			}),
			manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
				BranchType: branch.BranchTypeAT,
				ResourceId: atContextTestResourceID,
				Xid:        "bound-xid",
				LockKeys:   "account:1",
			}).Times(1).After(biz2).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				lockQueries.Add(1)
				return !globalLockHeld.Load(), nil
			}),
		)

		callerTx1, err := atDB.BeginTx(ctx, nil)
		require.NoError(t, err)

		rows, err := callerTx1.QueryContext(ctx, businessSQL, int64(1))
		require.Nil(t, rows)
		require.ErrorContains(t, err, "lock conflict error")
		require.Equal(t, int32(1), lockQueries.Load())

		select {
		case <-undoAttempting:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		require.True(t, tx1Held.Load())
		require.False(t, competingHeld.Load())
		require.True(t, globalLockHeld.Load())

		require.NoError(t, callerTx1.Rollback())
		select {
		case undoErr := <-undoDone:
			require.NoError(t, undoErr)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		require.False(t, globalLockHeld.Load())

		callerTx2, err := atDB.BeginTx(ctx, nil)
		require.NoError(t, err)
		rows, err = callerTx2.QueryContext(ctx, businessSQL, int64(1))
		require.NoError(t, err)
		require.True(t, rows.Next())
		var balance int64
		require.NoError(t, rows.Scan(&balance))
		require.EqualValues(t, 100, balance)
		require.NoError(t, rows.Close())
		require.False(t, tx2Committed.Load())
		require.NoError(t, callerTx2.Commit())
		require.True(t, tx2Committed.Load())
		require.Equal(t, int32(2), lockQueries.Load())
	})
}

func TestATContextSelectForUpdateRetryExhaustionRollsBackEachTx(t *testing.T) {
	prevLockConfig := atexec.LockConfig
	atexec.LockConfig = rm.LockConfig{
		RetryTimes:    3,
		RetryInterval: time.Millisecond,
	}
	t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

	ctrl := gomock.NewController(t)
	db, targetConn, manager, meta := newATContextTestDB(t, ctrl, types.DBTypeMySQL)
	ctx := atContextWithXID("bound-xid")
	const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"
	args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}

	expectATContextTableCalls(t, meta, types.DBTypeMySQL, targetConn, 3)

	var beginCalls, rollbackCalls, lockQueries atomic.Int32
	for i := 0; i < 3; i++ {
		tx := mock.NewMockTestDriverTx(ctrl)
		bizRows := mock.NewMockTestDriverRows(ctrl)
		tx.EXPECT().Commit().Times(0)
		gomock.InOrder(
			targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).DoAndReturn(
				func(context.Context, driver.TxOptions) (driver.Tx, error) {
					beginCalls.Add(1)
					return tx, nil
				},
			),
			targetConn.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).DoAndReturn(
				func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
					require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
					return driver.ResultNoRows, nil
				},
			),
			targetConn.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).
				Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
			targetConn.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).Return(bizRows, nil),
			manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
				BranchType: branch.BranchTypeAT,
				ResourceId: atContextTestResourceID,
				Xid:        "bound-xid",
				LockKeys:   "account:1",
			}).Times(1).DoAndReturn(func(context.Context, rm.LockQueryParam) (bool, error) {
				lockQueries.Add(1)
				return false, nil
			}),
			bizRows.EXPECT().Close().Times(1).Return(nil),
			targetConn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).Times(1).DoAndReturn(
				func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
					require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
					return driver.ResultNoRows, nil
				},
			),
			tx.EXPECT().Rollback().Times(1).DoAndReturn(func() error {
				rollbackCalls.Add(1)
				return nil
			}),
		)
	}

	rows, err := db.QueryContext(ctx, businessSQL, int64(1))
	require.Nil(t, rows)
	require.ErrorContains(t, err, "lock conflict error")
	require.NotErrorIs(t, err, driver.ErrBadConn)
	require.Equal(t, int32(3), beginCalls.Load())
	require.Equal(t, int32(3), lockQueries.Load())
	require.Equal(t, int32(3), rollbackCalls.Load())
}

func TestATContextSelectForUpdateFirstAttemptRollbackFailureStopsRetry(t *testing.T) {
	prevLockConfig := atexec.LockConfig
	atexec.LockConfig = rm.LockConfig{
		RetryTimes:    3,
		RetryInterval: time.Millisecond,
	}
	t.Cleanup(func() { atexec.LockConfig = prevLockConfig })

	for _, tc := range []struct {
		name        string
		rollbackErr error
		wantBadConn bool
	}{
		{
			name:        "ordinary physical rollback error",
			rollbackErr: errors.New("physical rollback failed"),
		},
		{
			name:        "physical rollback ErrBadConn",
			rollbackErr: driver.ErrBadConn,
			wantBadConn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			targetConn := mock.NewMockTestDriverConn(ctrl)
			var closeCount atomic.Int32
			targetConn.EXPECT().Close().Times(1).DoAndReturn(func() error {
				closeCount.Add(1)
				return nil
			})
			target := mock.NewMockTestDriverConnector(ctrl)
			target.EXPECT().Connect(gomock.Any()).Times(1).Return(targetConn, nil)

			manager := mock.NewMockDataSourceManager(ctrl)
			manager.SetBranchType(branch.BranchTypeAT)
			registerResourceManagerForTest(t, manager)

			meta := mock.NewMockTableMetaCache(ctrl)
			expectATContextTable(t, meta, types.DBTypeMySQL, targetConn)

			db := sql.OpenDB(&seataATConnector{seataConnector: &seataConnector{
				target: target,
				res: &DBResource{
					dbType:     types.DBTypeMySQL,
					resourceID: atContextTestResourceID,
					metaCache:  meta,
				},
				dbType: types.DBTypeMySQL,
				dbName: "seata_client",
			}})
			t.Cleanup(func() { require.NoError(t, db.Close()) })

			ctx := atContextWithXID("bound-xid")
			const businessSQL = "SELECT balance FROM account WHERE id = ? FOR UPDATE"
			args := []driver.NamedValue{{Ordinal: 1, Value: int64(1)}}
			tx := mock.NewMockTestDriverTx(ctrl)
			bizRows := mock.NewMockTestDriverRows(ctrl)
			tx.EXPECT().Commit().Times(0)

			gomock.InOrder(
				targetConn.EXPECT().BeginTx(ctx, gomock.Any()).Times(1).Return(tx, nil),
				targetConn.EXPECT().ExecContext(ctx, gomock.Any(), nil).Times(1).DoAndReturn(
					func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
						require.True(t, strings.HasPrefix(query, "SAVEPOINT "), query)
						return driver.ResultNoRows, nil
					},
				),
				targetConn.EXPECT().QueryContext(ctx, gomock.Not(businessSQL), args).Times(1).
					Return(&batchATRows{columns: []string{"id"}, data: [][]driver.Value{{int64(1)}}}, nil),
				targetConn.EXPECT().QueryContext(ctx, businessSQL, args).Times(1).Return(bizRows, nil),
				manager.EXPECT().LockQuery(ctx, rm.LockQueryParam{
					BranchType: branch.BranchTypeAT,
					ResourceId: atContextTestResourceID,
					Xid:        "bound-xid",
					LockKeys:   "account:1",
				}).Times(1).Return(false, nil),
				bizRows.EXPECT().Close().Times(1).Return(nil),
				targetConn.EXPECT().ExecContext(gomock.Any(), gomock.Any(), nil).Times(1).DoAndReturn(
					func(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
						require.True(t, strings.HasPrefix(query, "ROLLBACK TO SAVEPOINT "), query)
						return driver.ResultNoRows, nil
					},
				),
				tx.EXPECT().Rollback().Times(1).Return(tc.rollbackErr),
			)

			rows, err := db.QueryContext(ctx, businessSQL, int64(1))
			require.Nil(t, rows)
			require.ErrorContains(t, err, "lock conflict error")
			require.ErrorContains(t, err, tc.rollbackErr.Error())
			if !tc.wantBadConn {
				require.ErrorIs(t, err, tc.rollbackErr)
			}
			require.NotErrorIs(t, err, driver.ErrBadConn)
			require.Equal(t, int32(1), closeCount.Load())
		})
	}
}
