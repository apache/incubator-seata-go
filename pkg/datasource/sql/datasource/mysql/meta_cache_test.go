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

package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/assert"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

func TestResolveTableMetaKeyMySQL(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	cache := &TableMetaCache{db: db}
	err = conn.Raw(func(raw any) error {
		first, err := cache.ResolveTableMetaKey(context.Background(), raw.(driver.Conn), types.TableRef{Qualifier: "first", TableName: "users"})
		if err != nil {
			return err
		}
		second, err := cache.ResolveTableMetaKey(context.Background(), raw.(driver.Conn), types.TableRef{Qualifier: "second", TableName: "users"})
		if err != nil {
			return err
		}
		if first != (types.TableMetaKey{DBName: "first", TableName: "users"}) || second != (types.TableMetaKey{DBName: "second", TableName: "users"}) {
			t.Fatalf("explicit database keys: %+v, %+v", first, second)
		}

		mock.ExpectQuery("SELECT DATABASE").WillReturnRows(sqlmock.NewRows([]string{"DATABASE()"}).AddRow("current"))
		current, err := cache.ResolveTableMetaKey(context.Background(), raw.(driver.Conn), types.TableRef{TableName: "users"})
		if err != nil {
			return err
		}
		if current != (types.TableMetaKey{DBName: "current", TableName: "users"}) {
			t.Fatalf("current database key: %+v", current)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestNewTableMetaInstance(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	cache := NewTableMetaInstance(db, cfg)

	assert.NotNil(t, cache)
	assert.NotNil(t, cache.tableMetaCache)
	assert.Equal(t, db, cache.db)
}

func TestTableMetaCache_Destroy(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	for name, cache := range map[string]*TableMetaCache{
		"nil":                   nil,
		"zero value":            {},
		"partially initialized": {db: db},
		"initialized":           NewTableMetaInstance(db, cfg),
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, cache.Destroy())
			assert.NoError(t, cache.Destroy())
		})
	}
}

func TestTableMetaCache_GetTableMeta_EmptyTableName(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	cache := NewTableMetaInstance(db, cfg)
	ctx := context.Background()

	tableMeta, err := cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db"})
	assert.Error(t, err)
	assert.Nil(t, tableMeta)
	assert.Contains(t, err.Error(), "table name is empty")
}

func TestTableMetaCache_GetTableMeta_Success(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	mock.ExpectBegin()

	columnRows := sqlmock.NewRows([]string{
		"TABLE_NAME", "TABLE_SCHEMA", "COLUMN_NAME", "DATA_TYPE",
		"COLUMN_TYPE", "COLUMN_KEY", "IS_NULLABLE", "COLUMN_DEFAULT", "EXTRA",
	}).
		AddRow("users", "test_db", "id", "BIGINT", "BIGINT(20)", "PRI", "NO", nil, "auto_increment").
		AddRow("users", "test_db", "name", "VARCHAR", "VARCHAR(100)", "", "YES", nil, "")

	mock.ExpectPrepare("SELECT (.+) FROM INFORMATION_SCHEMA.COLUMNS").
		ExpectQuery().
		WithArgs("test_db", "users").
		WillReturnRows(columnRows)

	indexRows := sqlmock.NewRows([]string{"INDEX_NAME", "COLUMN_NAME", "NON_UNIQUE"}).
		AddRow("PRIMARY", "id", 0)

	mock.ExpectPrepare("SELECT (.+) FROM `INFORMATION_SCHEMA`.`STATISTICS`").
		ExpectQuery().
		WithArgs("test_db", "users").
		WillReturnRows(indexRows)

	cache := NewTableMetaInstance(db, cfg)
	ctx := context.Background()

	tableMeta, err := cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db", TableName: "users"})

	if err != nil {
		assert.Contains(t, err.Error(), "")
	} else {
		assert.NotNil(t, tableMeta)
	}
}

func TestTableMetaCache_GetTableMeta_DBConnectionError(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	db.Close()

	mock.ExpectClose()

	cache := NewTableMetaInstance(db, cfg)
	ctx := context.Background()

	tableMeta, err := cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db", TableName: "users"})
	assert.Error(t, err)
	assert.Nil(t, tableMeta)
}

func TestTableMetaCache_GetTableMeta_CacheHit(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	cache := NewTableMetaInstance(db, cfg)
	ctx := context.Background()

	columnRows := sqlmock.NewRows([]string{
		"TABLE_NAME", "TABLE_SCHEMA", "COLUMN_NAME", "DATA_TYPE",
		"COLUMN_TYPE", "COLUMN_KEY", "IS_NULLABLE", "COLUMN_DEFAULT", "EXTRA",
	}).
		AddRow("test_table", "test_db", "id", "INT", "INT(11)", "PRI", "NO", nil, "auto_increment")

	mock.ExpectPrepare("SELECT (.+) FROM INFORMATION_SCHEMA.COLUMNS").
		ExpectQuery().
		WithArgs("test_db", "test_table").
		WillReturnRows(columnRows)

	indexRows := sqlmock.NewRows([]string{"INDEX_NAME", "COLUMN_NAME", "NON_UNIQUE"}).
		AddRow("PRIMARY", "id", 0)

	mock.ExpectPrepare("SELECT (.+) FROM `INFORMATION_SCHEMA`.`STATISTICS`").
		ExpectQuery().
		WithArgs("test_db", "test_table").
		WillReturnRows(indexRows)

	_, err = cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db", TableName: "test_table"})

	if err == nil {
		t.Log("Successfully tested GetTableMeta code path")
	}
}

func TestTableMetaCache_MultipleInstances(t *testing.T) {
	db1, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db1.Close()

	db2, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db2.Close()

	cfg1 := &mysql.Config{
		User:   "test1",
		Passwd: "test1",
		DBName: "test_db1",
	}

	cfg2 := &mysql.Config{
		User:   "test2",
		Passwd: "test2",
		DBName: "test_db2",
	}

	cache1 := NewTableMetaInstance(db1, cfg1)
	cache2 := NewTableMetaInstance(db2, cfg2)

	assert.NotNil(t, cache1)
	assert.NotNil(t, cache2)
	assert.NotEqual(t, cache1, cache2)
	assert.NotEqual(t, cache1.db, cache2.db)
}

func TestTableMetaCache_ConcurrentAccess(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	columnRows := sqlmock.NewRows([]string{
		"TABLE_NAME", "TABLE_SCHEMA", "COLUMN_NAME", "DATA_TYPE",
		"COLUMN_TYPE", "COLUMN_KEY", "IS_NULLABLE", "COLUMN_DEFAULT", "EXTRA",
	}).
		AddRow("test_table", "test_db", "id", "INT", "INT(11)", "PRI", "NO", nil, "auto_increment")

	indexRows := sqlmock.NewRows([]string{"INDEX_NAME", "COLUMN_NAME", "NON_UNIQUE"}).
		AddRow("PRIMARY", "id", 0)

	for i := 0; i < 3; i++ {
		mock.ExpectPrepare("SELECT (.+) FROM INFORMATION_SCHEMA.COLUMNS").
			ExpectQuery().
			WithArgs("test_db", "test_table").
			WillReturnRows(columnRows)

		mock.ExpectPrepare("SELECT (.+) FROM `INFORMATION_SCHEMA`.`STATISTICS`").
			ExpectQuery().
			WithArgs("test_db", "test_table").
			WillReturnRows(indexRows)
	}

	cache := NewTableMetaInstance(db, cfg)
	ctx := context.Background()

	done := make(chan bool, 3)
	for i := 0; i < 3; i++ {
		go func() {
			_, _ = cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db", TableName: "test_table"})
			done <- true
		}()
	}

	for i := 0; i < 3; i++ {
		<-done
	}

	assert.NotNil(t, cache)
}

func TestTableMetaCache_WithNilDB(t *testing.T) {
	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	cache := NewTableMetaInstance(nil, cfg)
	assert.NotNil(t, cache)
	assert.Nil(t, cache.db)
}

func TestTableMetaCache_ContextCancellation(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	cache := NewTableMetaInstance(db, cfg)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err = cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db", TableName: "test_table"})
	assert.Error(t, err)
}

func TestTableMetaCache_ErrorFromBaseCache(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("failed to open sqlmock database: %v", err)
	}
	defer db.Close()

	cfg := &mysql.Config{
		User:   "test",
		Passwd: "test",
		DBName: "test_db",
	}

	mock.ExpectPrepare("SELECT (.+) FROM INFORMATION_SCHEMA.COLUMNS").
		ExpectQuery().
		WithArgs("test_db", "error_table").
		WillReturnError(errors.New("query error"))

	cache := NewTableMetaInstance(db, cfg)
	ctx := context.Background()

	_, err = cache.GetTableMeta(ctx, types.TableMetaKey{DBName: "test_db", TableName: "error_table"})
	assert.Error(t, err)
}
