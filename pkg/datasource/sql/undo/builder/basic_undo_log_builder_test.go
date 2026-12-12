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

package builder

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"testing"

	aparser "github.com/pingcap/tidb/pkg/parser"
	"github.com/pingcap/tidb/pkg/parser/ast"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/parser"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

func TestBuildWhereConditionByPKs(t *testing.T) {
	builder := BasicUndoLogBuilder{}
	tests := []struct {
		name       string
		pkNameList []string
		rowSize    int
		maxInSize  int
		expectSQL  string
	}{
		{"test1", []string{"id", "name"}, 1, 1, "(`id`,`name`) IN ((?,?))"},
		{"test1", []string{"id", "name"}, 3, 2, "(`id`,`name`) IN ((?,?),(?,?)) OR (`id`,`name`) IN ((?,?))"},
		{"test1", []string{"id", "name"}, 3, 1, "(`id`,`name`) IN ((?,?)) OR (`id`,`name`) IN ((?,?)) OR (`id`,`name`) IN ((?,?))"},
		{"test1", []string{"id", "name"}, 4, 2, "(`id`,`name`) IN ((?,?),(?,?)) OR (`id`,`name`) IN ((?,?),(?,?))"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// todo add dbType param
			sql := builder.buildWhereConditionByPKs(test.pkNameList, test.rowSize, "", test.maxInSize)
			assert.Equal(t, test.expectSQL, sql)
		})
	}
}

func TestBuildLockKey(t *testing.T) {
	var builder BasicUndoLogBuilder

	columnID := types.ColumnMeta{
		ColumnName: "id",
	}
	columnUserId := types.ColumnMeta{
		ColumnName: "userId",
	}
	columnName := types.ColumnMeta{
		ColumnName: "name",
	}
	columnAge := types.ColumnMeta{
		ColumnName: "age",
	}
	columnNonExistent := types.ColumnMeta{
		ColumnName: "non_existent",
	}

	columnsTwoPk := []types.ColumnMeta{columnID, columnUserId}
	columnsThreePk := []types.ColumnMeta{columnID, columnUserId, columnAge}
	columnsMixPk := []types.ColumnMeta{columnName, columnAge}

	getColumnImage := func(columnName string, value interface{}) types.ColumnImage {
		return types.ColumnImage{KeyType: types.IndexTypePrimaryKey, ColumnName: columnName, Value: value}
	}

	tests := []struct {
		name     string
		metaData types.TableMeta
		records  types.RecordImage
		expected string
	}{
		{
			"Two Primary Keys",
			types.TableMeta{
				TableName: "test_name",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: columnsTwoPk},
				},
			},
			types.RecordImage{
				TableName: "test_name",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("id", 1), getColumnImage("userId", "one")}},
					{Columns: []types.ColumnImage{getColumnImage("id", 2), getColumnImage("userId", "two")}},
				},
			},
			"TEST_NAME:1_one,2_two",
		},
		{
			"Three Primary Keys",
			types.TableMeta{
				TableName: "test2_name",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: columnsThreePk},
				},
			},
			types.RecordImage{
				TableName: "test2_name",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("id", 1), getColumnImage("userId", "one"), getColumnImage("age", "11")}},
					{Columns: []types.ColumnImage{getColumnImage("id", 2), getColumnImage("userId", "two"), getColumnImage("age", "22")}},
					{Columns: []types.ColumnImage{getColumnImage("id", 3), getColumnImage("userId", "three"), getColumnImage("age", "33")}},
				},
			},
			"TEST2_NAME:1_one_11,2_two_22,3_three_33",
		},
		{
			"Three Primary Keys",
			types.TableMeta{
				TableName: "test2_name",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: columnsThreePk},
				},
			},
			types.RecordImage{
				TableName: "test2_name",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("id", 1), getColumnImage("userId", "one"), getColumnImage("age", "11")}},
					{Columns: []types.ColumnImage{getColumnImage("id", 2), getColumnImage("userId", "two"), getColumnImage("age", "22")}},
					{Columns: []types.ColumnImage{getColumnImage("id", 3), getColumnImage("userId", "three"), getColumnImage("age", "33")}},
				},
			},
			"TEST2_NAME:1_one_11,2_two_22,3_three_33",
		},
		{
			name: "Single Primary Key",
			metaData: types.TableMeta{
				TableName: "single_key",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{columnID}},
				},
			},
			records: types.RecordImage{
				TableName: "single_key",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("id", 100)}},
				},
			},
			expected: "SINGLE_KEY:100",
		},
		{
			name: "Mixed Type Keys",
			metaData: types.TableMeta{
				TableName: "mixed_key",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: columnsMixPk},
				},
			},
			records: types.RecordImage{
				TableName: "mixed_key",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("name", "Alice"), getColumnImage("age", 25)}},
				},
			},
			expected: "MIXED_KEY:Alice_25",
		},
		{
			name: "Empty Records",
			metaData: types.TableMeta{
				TableName: "empty",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{columnID}},
				},
			},
			records:  types.RecordImage{TableName: "empty"},
			expected: "EMPTY:",
		},
		{
			name: "Special Characters",
			metaData: types.TableMeta{
				TableName: "special",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{columnID}},
				},
			},
			records: types.RecordImage{
				TableName: "special",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("id", "a,b_c")}},
				},
			},
			expected: "SPECIAL:a,b_c",
		},
		{
			name: "Non-existent Key Name",
			metaData: types.TableMeta{
				TableName: "error_key",
				Indexs: map[string]types.IndexMeta{
					"PRIMARY_KEY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{columnNonExistent}},
				},
			},
			records: types.RecordImage{
				TableName: "error_key",
				Rows: []types.RowImage{
					{Columns: []types.ColumnImage{getColumnImage("id", 1)}},
				},
			},
			expected: "ERROR_KEY:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lockKeys := builder.buildLockKey(&tt.records, tt.metaData)
			assert.Equal(t, tt.expected, lockKeys)
		})
	}
}

func TestBasicUndoLogBuilder_BuildSelectArgs_ComplexAST(t *testing.T) {
	builder := &BasicUndoLogBuilder{}

	tests := []struct {
		name     string
		sql      string
		args     []driver.Value
		expected []driver.Value
	}{
		{
			name:     "Binary and Between",
			sql:      "SELECT * FROM t WHERE a = ? AND b BETWEEN ? AND ?",
			args:     []driver.Value{1, 10, 20},
			expected: []driver.Value{1, 10, 20},
		},
		{
			name:     "In and Unary and IsNull",
			sql:      "SELECT * FROM t WHERE id IN (?, ?) AND NOT (status = ?) AND deleted_at IS NULL",
			args:     []driver.Value{100, 200, 1},
			expected: []driver.Value{100, 200, 1},
		},
		{
			name:     "FuncCall and Like",
			sql:      "SELECT * FROM t WHERE name LIKE ? AND age > concat(?, ?)",
			args:     []driver.Value{"tom%", "1", "8"},
			expected: []driver.Value{"tom%", "1", "8"},
		},
		{
			name:     "Case When Expression",
			sql:      "SELECT * FROM t WHERE val = CASE WHEN a = ? THEN ? ELSE ? END",
			args:     []driver.Value{1, 10, 20},
			expected: []driver.Value{1, 10, 20},
		},
		{
			name:     "Parentheses and Unary",
			sql:      "SELECT * FROM t WHERE NOT (a = ?) AND (b = ?)",
			args:     []driver.Value{1, 2},
			expected: []driver.Value{1, 2},
		},
		{
			name:     "Subquery in IN and Exists",
			sql:      "SELECT * FROM t WHERE id IN (SELECT target_id FROM rel WHERE score > ?) AND EXISTS (SELECT 1 FROM t3 WHERE y = ?)",
			args:     []driver.Value{90, 1},
			expected: []driver.Value{90, 1},
		},
		{
			name:     "From Derived Table Subquery",
			sql:      "SELECT * FROM (SELECT id, status FROM t1 WHERE status = ?) AS tmp WHERE tmp.id = ?",
			args:     []driver.Value{1, 100},
			expected: []driver.Value{1, 100},
		},
		{
			name:     "Pattern In with Left Parameter",
			sql:      "SELECT * FROM t WHERE ? IN (1, 2) AND name = ?",
			args:     []driver.Value{10, "alice"},
			expected: []driver.Value{10, "alice"},
		},
		{
			name:     "GroupBy, OrderBy and Limit",
			sql:      "SELECT status, COUNT(*) FROM t WHERE a = ? GROUP BY IF(dept = ?, status, 0) ORDER BY b + ? LIMIT ?, ?",
			args:     []driver.Value{10, "eng", 1, 0, 5},
			expected: []driver.Value{10, "eng", 1, 0, 5},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parseCtx, err := parser.DoParser(tt.sql)
			assert.NoError(t, err)
			assert.NotNil(t, parseCtx.SelectStmt)

			actual, err := builder.buildSelectArgs(parseCtx.SelectStmt, tt.args)
			assert.NoError(t, err)
			assert.Equal(t, tt.expected, actual)
		})
	}
}

type orderlessUndoParamMarker struct {
	ast.ValueExpr
}

func (m *orderlessUndoParamMarker) SetOrder(int) {}

func (m *orderlessUndoParamMarker) Accept(v ast.Visitor) (ast.Node, bool) {
	newNode, skipChildren := v.Enter(m)
	if skipChildren {
		return newNode, true
	}
	return v.Leave(newNode)
}

func TestBasicUndoLogBuilder_BuildSelectArgs_UpdateSubsetAndErrors(t *testing.T) {
	builder := &BasicUndoLogBuilder{}

	t.Run("UPDATE subset extraction skips SET arguments", func(t *testing.T) {
		ctx, err := parser.DoParser("UPDATE t SET a = ?, b = ? WHERE id = ? AND status IN (?, ?) ORDER BY score + ? LIMIT ?")
		require.NoError(t, err)
		require.NotNil(t, ctx.UpdateStmt)

		selStmt := &ast.SelectStmt{
			From:    ctx.UpdateStmt.TableRefs,
			Where:   ctx.UpdateStmt.Where,
			OrderBy: ctx.UpdateStmt.Order,
			Limit:   ctx.UpdateStmt.Limit,
		}
		allArgs := []driver.Value{"val_a", "val_b", int64(1001), 1, 2, 10, 5}
		got, err := builder.buildSelectArgs(selStmt, allArgs)
		require.NoError(t, err)
		assert.Equal(t, []driver.Value{int64(1001), 1, 2, 10, 5}, got)
	})

	t.Run("out of range parameter index fails closed", func(t *testing.T) {
		ctx, err := parser.DoParser("SELECT * FROM t WHERE a = ? AND b = ?")
		require.NoError(t, err)
		_, err = builder.buildSelectArgs(ctx.SelectStmt, []driver.Value{1})
		assert.ErrorContains(t, err, "out of range")
	})

	t.Run("uninitialized duplicate marker order fails closed", func(t *testing.T) {
		stmt, err := aparser.New().ParseOneStmt("SELECT * FROM t WHERE a = ? AND b = ?", "", "")
		require.NoError(t, err)
		selStmt, ok := stmt.(*ast.SelectStmt)
		require.True(t, ok)
		_, err = builder.buildSelectArgs(selStmt, []driver.Value{1, 2})
		assert.ErrorContains(t, err, "duplicate parameter index 0")
	})

	t.Run("missing marker order propagates error from each clause", func(t *testing.T) {
		bad := &orderlessUndoParamMarker{ValueExpr: ast.NewValueExpr(1, "", "")}
		cases := []struct {
			name string
			stmt *ast.SelectStmt
		}{
			{name: "from", stmt: &ast.SelectStmt{From: &ast.TableRefsClause{TableRefs: &ast.Join{Left: &ast.TableSource{Source: &ast.TableName{}}, On: &ast.OnCondition{Expr: bad}}}}},
			{name: "where", stmt: &ast.SelectStmt{Where: bad}},
			{name: "group by", stmt: &ast.SelectStmt{GroupBy: &ast.GroupByClause{Items: []*ast.ByItem{{Expr: bad}}}}},
			{name: "order by", stmt: &ast.SelectStmt{OrderBy: &ast.OrderByClause{Items: []*ast.ByItem{{Expr: bad}}}}},
			{name: "limit offset", stmt: &ast.SelectStmt{Limit: &ast.Limit{Offset: bad}}},
			{name: "limit count", stmt: &ast.SelectStmt{Limit: &ast.Limit{Count: bad}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				_, err := builder.buildSelectArgs(tc.stmt, []driver.Value{1})
				assert.ErrorContains(t, err, "param marker order missing")
			})
		}
	})
}

// Only database I/O is replaced. Parsing, image building, lock generation
// and after-image SQL all use production code.
type legacyBuilderTestConn struct {
	prepared bool
	query    string
	args     []driver.Value
}

func (c *legacyBuilderTestConn) Prepare(query string) (driver.Stmt, error) {
	c.prepared, c.query = true, query
	return &legacyBuilderTestStmt{conn: c}, nil
}
func (*legacyBuilderTestConn) Close() error { return nil }
func (*legacyBuilderTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("unexpected Begin")
}

type legacyBuilderTestStmt struct{ conn *legacyBuilderTestConn }

func (*legacyBuilderTestStmt) Close() error  { return nil }
func (*legacyBuilderTestStmt) NumInput() int { return -1 }
func (*legacyBuilderTestStmt) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("unexpected Exec")
}
func (s *legacyBuilderTestStmt) Query(args []driver.Value) (driver.Rows, error) {
	s.conn.args = append([]driver.Value(nil), args...)
	return &legacyBuilderTestRows{}, nil
}

type legacyBuilderTestRows struct{ next int64 }

func (*legacyBuilderTestRows) Columns() []string { return []string{"id"} }
func (*legacyBuilderTestRows) Close() error      { return nil }
func (r *legacyBuilderTestRows) Next(dest []driver.Value) error {
	if r.next == 2 {
		return io.EOF
	}
	if len(dest) != 1 {
		return fmt.Errorf("unexpected destination length: %d", len(dest))
	}
	r.next++
	dest[0] = r.next
	return nil
}

func legacyBuilderTestMeta() types.TableMeta {
	id := types.ColumnMeta{ColumnName: "id", DatabaseTypeString: "BIGINT"}
	return types.TableMeta{
		TableName: "t_user", ColumnNames: []string{"id"},
		Columns: map[string]types.ColumnMeta{"id": id},
		Indexs: map[string]types.IndexMeta{
			"PRIMARY": {IType: types.IndexTypePrimaryKey, Columns: []types.ColumnMeta{id}},
		},
	}
}

func legacyBuilderTestContext(t *testing.T, query string, conn driver.Conn) *types.ExecContext {
	t.Helper()
	parsed, err := parser.DoParser(query)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	return &types.ExecContext{
		Query: query, ParseContext: parsed, Conn: conn, DBType: types.DBTypeMySQL,
		TxCtx: &types.TransactionContext{LockKeys: map[string]struct{}{}},
		TableMetaReader: testTableMetaReader{metas: map[string]types.TableMeta{
			"t_user": legacyBuilderTestMeta(),
		}},
	}
}

func testBuilderBeforeImageParameters(t *testing.T, builder undo.UndoLogBuilder, query string, values []driver.Value) {
	t.Helper()
	log.Init()
	for _, named := range []bool{true, false} {
		mode := "Values"
		if named {
			mode = "NamedValues"
		}
		t.Run(mode, func(t *testing.T) {
			conn := &legacyBuilderTestConn{}
			execCtx := legacyBuilderTestContext(t, query, conn)
			parseContext := execCtx.ParseContext
			if len(execCtx.ParseContext.MultiStmt) > 0 {
				assert.Nil(t, execCtx.ParseContext.UpdateStmt)
				assert.Nil(t, execCtx.ParseContext.DeleteStmt)
			}
			if named {
				for i, value := range values {
					execCtx.NamedValues = append(execCtx.NamedValues,
						driver.NamedValue{Ordinal: i + 1, Value: value})
				}
			} else {
				execCtx.Values = values
			}
			images, err := builder.BeforeImage(context.Background(), execCtx)
			if !assert.NoError(t, err) {
				return
			}
			assert.Same(t, parseContext, execCtx.ParseContext)
			if len(parseContext.MultiStmt) > 0 {
				assert.Nil(t, parseContext.UpdateStmt)
				assert.Nil(t, parseContext.DeleteStmt)
				assert.Nil(t, execCtx.TableMetaKey)
			}
			if assert.Len(t, images, 1) {
				assert.Equal(t, "t_user", images[0].TableName)
				assert.Equal(t, &types.TableMetaKey{TableName: "t_user"}, images[0].TableMetaKey)
				assert.Len(t, images[0].Rows, 2)
			}
			assert.True(t, conn.prepared)
			assert.Equal(t, []driver.Value{int64(1), int64(2)}, conn.args)
		})
	}
}

func testBuilderLockPrimaryKeys(t *testing.T, builder undo.UndoLogBuilder, query string) {
	t.Helper()
	log.Init()
	conn := &legacyBuilderTestConn{}
	execCtx := legacyBuilderTestContext(t, query, conn)
	images, err := builder.BeforeImage(context.Background(), execCtx)
	if !assert.NoError(t, err) || !assert.Len(t, images, 1) {
		return
	}
	assert.Len(t, images[0].Rows, 2)
	for i, row := range images[0].Rows {
		if assert.Len(t, row.Columns, 1) {
			assert.Equal(t, int64(i+1), row.Columns[0].Value)
			assert.Equal(t, types.IndexTypePrimaryKey, row.Columns[0].KeyType)
		}
	}
	assert.Equal(t, map[string]struct{}{"T_USER:1,2": {}}, execCtx.TxCtx.LockKeys)
}
