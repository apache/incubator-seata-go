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
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

type dmLocalQueryConn struct {
	query string
	args  []driver.Value
}

func (*dmLocalQueryConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*dmLocalQueryConn) Close() error                        { return nil }
func (*dmLocalQueryConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *dmLocalQueryConn) Query(query string, args []driver.Value) (driver.Rows, error) {
	c.query = query
	c.args = append([]driver.Value(nil), args...)
	return &dmLocalRows{}, nil
}

type dmLocalRows struct{}

func (*dmLocalRows) Columns() []string         { return []string{"value"} }
func (*dmLocalRows) Close() error              { return nil }
func (*dmLocalRows) Next([]driver.Value) error { return io.EOF }

type dmLocalPreparedStmt struct {
	query string
	args  []driver.NamedValue
}

func (*dmLocalPreparedStmt) Close() error  { return nil }
func (*dmLocalPreparedStmt) NumInput() int { return 1 }
func (*dmLocalPreparedStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("unused")
}
func (*dmLocalPreparedStmt) Query([]driver.Value) (driver.Rows, error) {
	return nil, errors.New("unused")
}
func (s *dmLocalPreparedStmt) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.args = append([]driver.NamedValue(nil), args...)
	return driver.RowsAffected(1), nil
}
func (s *dmLocalPreparedStmt) QueryContext(_ context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.args = append([]driver.NamedValue(nil), args...)
	return &dmLocalRows{}, nil
}

func TestDMLocalQueryFallbackPassesThrough(t *testing.T) {
	physicalConn := &dmLocalQueryConn{}
	resource := &DBResource{dbType: types.DBTypeDM}
	conn := &Conn{
		res:        resource,
		txCtx:      types.NewTxCtx(),
		targetConn: physicalConn,
		dbType:     types.DBTypeDM,
	}

	query := "BEGIN NULL; END;"
	rows, err := conn.Query(query, []driver.Value{"bound"})
	require.NoError(t, err)
	assert.Equal(t, query, physicalConn.query)
	assert.Equal(t, []driver.Value{"bound"}, physicalConn.args)
	require.NoError(t, rows.Close())
}

func TestDMLocalPreparedStatementPassesThrough(t *testing.T) {
	physicalConn := &dmLocalQueryConn{}
	resource := &DBResource{dbType: types.DBTypeDM}
	txCtx := types.NewTxCtx()
	stmt := &dmLocalPreparedStmt{}
	conn := &Conn{
		res:        resource,
		txCtx:      txCtx,
		targetConn: physicalConn,
		dbType:     types.DBTypeDM,
	}
	wrappedStmt := &Stmt{
		conn:  conn,
		res:   resource,
		txCtx: txCtx,
		query: "UPDATE sample SET value = :value",
		stmt:  stmt,
	}
	args := []driver.NamedValue{{Ordinal: 1, Name: "value", Value: "bound"}}

	result, err := wrappedStmt.ExecContext(context.Background(), args)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rowsAffected(t, result))
	assert.Equal(t, args, stmt.args)
}

func TestDMLocalPreparedStatementQueryPassesThrough(t *testing.T) {
	resource := &DBResource{dbType: types.DBTypeDM}
	txCtx := types.NewTxCtx()
	stmt := &dmLocalPreparedStmt{}
	conn := &Conn{
		res:    resource,
		txCtx:  txCtx,
		dbType: types.DBTypeDM,
	}
	wrappedStmt := &Stmt{
		conn:  conn,
		res:   resource,
		txCtx: txCtx,
		query: "SELECT value FROM sample",
		stmt:  stmt,
	}
	args := []driver.NamedValue{{Ordinal: 1, Name: "value", Value: "bound"}}

	rows, err := wrappedStmt.QueryContext(context.Background(), args)
	require.NoError(t, err)
	assert.Equal(t, args, stmt.args)
	require.NoError(t, rows.Close())
}

func rowsAffected(t *testing.T, result driver.Result) int64 {
	t.Helper()
	rows, err := result.RowsAffected()
	require.NoError(t, err)
	return rows
}

var _ driver.Queryer = (*dmLocalQueryConn)(nil)
var _ driver.Rows = (*dmLocalRows)(nil)
var _ driver.StmtExecContext = (*dmLocalPreparedStmt)(nil)
var _ driver.StmtQueryContext = (*dmLocalPreparedStmt)(nil)
