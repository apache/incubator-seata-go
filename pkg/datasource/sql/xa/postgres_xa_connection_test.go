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

package xa

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/mock"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

func TestPostgresXAErrorClassifier_IsAlreadyEnded(t *testing.T) {
	const missingMessage = `prepared transaction with identifier "xid" does not exist`
	const busyMessage = `prepared transaction with identifier "xid" is busy`
	missing := &pgconn.PgError{Code: "42704", Routine: "LockGXact"}
	wrapped := fmt.Errorf("commit prepared: %w", missing)
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"typed nil", (*pgconn.PgError)(nil), false},
		{"missing by routine", missing, true},
		{"wrapped", wrapped, true},
		{"nested wrappers", fmt.Errorf("phase two: %w", wrapped), true},
		{"missing by message", &pgconn.PgError{Code: "42704", Message: missingMessage}, true},
		{"different routine", &pgconn.PgError{Code: "42704", Routine: "other", Message: missingMessage}, false},
		{"code alone", &pgconn.PgError{Code: "42704"}, false},
		{"unrelated object", &pgconn.PgError{Code: "42704", Message: `role "foo" does not exist`}, false},
		{"prefix alone", &pgconn.PgError{Code: "42704", Message: busyMessage}, false},
		{"busy", &pgconn.PgError{Code: "55000", Routine: "LockGXact", Message: busyMessage}, false},
		{"disabled", &pgconn.PgError{Code: "55000", Message: "prepared transactions are disabled"}, false},
		{"duplicate", &pgconn.PgError{Code: "42710"}, false},
		{"permission denied", &pgconn.PgError{Code: "42501", Routine: "LockGXact"}, false},
		{"wrong database", &pgconn.PgError{Code: "0A000", Routine: "LockGXact"}, false},
		{"plain error", errors.New(missingMessage + " (SQLSTATE 42704)"), false},
	}

	classifier := &PostgresXAErrorClassifier{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, classifier.IsAlreadyEnded(tt.err))
		})
	}
}

func TestPostgresXAErrorClassifier_MissingDoesNotDetermineOutcome(t *testing.T) {
	classifier := CreateErrorClassifier(types.DBTypePostgreSQL)
	require.IsType(t, &PostgresXAErrorClassifier{}, classifier)
	commit, ok := classifier.(XACommitErrorClassifier)
	require.True(t, ok)
	rollback, ok := classifier.(XARollbackErrorClassifier)
	require.True(t, ok)

	err := &pgconn.PgError{Code: "42704", Routine: "LockGXact"}
	assert.True(t, classifier.IsAlreadyEnded(err))
	assert.False(t, commit.IsAlreadyCommitted(err))
	assert.False(t, rollback.IsAlreadyRollbacked(err))
}

type postgresMockRows struct {
	idx  int
	data [][]interface{}
}

func (m *postgresMockRows) Columns() []string { return []string{"gid"} }

func (m *postgresMockRows) Close() error { return nil }

func (m *postgresMockRows) Next(dest []driver.Value) error {
	if m.idx == len(m.data) {
		return io.EOF
	}

	for i := 0; i < len(dest) && i < len(m.data[m.idx]); i++ {
		dest[i] = m.data[m.idx][i]
	}
	m.idx++
	return nil
}

func TestPostgresXAConn_StartAndPrepare(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockConn := mock.NewMockTestDriverConn(ctrl)
	mockTx := mock.NewMockTestDriverTx(ctrl)
	mockConn.EXPECT().BeginTx(gomock.Any(), gomock.Any()).Return(mockTx, nil)
	mockConn.EXPECT().ExecContext(gomock.Any(), "PREPARE TRANSACTION 'xid'", gomock.Any()).Return(&driver.ResultNoRows, nil)

	conn := &PostgresXAConn{Conn: mockConn}
	assert.NoError(t, conn.Start(context.Background(), "xid", TMNoFlags))
	assert.NoError(t, conn.XAPrepare(context.Background(), "xid"))
	assert.Nil(t, conn.tx)
}

func TestPostgresXAConn_CommitPrepared(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockConn := mock.NewMockTestDriverConn(ctrl)
	mockConn.EXPECT().ExecContext(gomock.Any(), "COMMIT PREPARED 'xid'", gomock.Any()).Return(&driver.ResultNoRows, nil)

	conn := &PostgresXAConn{Conn: mockConn}
	assert.NoError(t, conn.Commit(context.Background(), "xid", false))
}

func TestPostgresXAConn_OnePhaseCommit(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockConn := mock.NewMockTestDriverConn(ctrl)
	mockTx := mock.NewMockTestDriverTx(ctrl)
	mockConn.EXPECT().BeginTx(gomock.Any(), gomock.Any()).Return(mockTx, nil)
	mockTx.EXPECT().Commit().Return(nil)

	conn := &PostgresXAConn{Conn: mockConn}
	assert.NoError(t, conn.Start(context.Background(), "xid", TMNoFlags))
	assert.NoError(t, conn.Commit(context.Background(), "xid", true))
	assert.Nil(t, conn.tx)
}

func TestPostgresXAConn_RollbackActiveTransaction(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockConn := mock.NewMockTestDriverConn(ctrl)
	mockTx := mock.NewMockTestDriverTx(ctrl)
	mockConn.EXPECT().BeginTx(gomock.Any(), gomock.Any()).Return(mockTx, nil)
	mockTx.EXPECT().Rollback().Return(nil)

	conn := &PostgresXAConn{Conn: mockConn}
	assert.NoError(t, conn.Start(context.Background(), "xid", TMNoFlags))
	assert.NoError(t, conn.Rollback(context.Background(), "xid"))
	assert.Nil(t, conn.tx)
}

func TestPostgresXAConn_RollbackPrepared(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockConn := mock.NewMockTestDriverConn(ctrl)
	mockConn.EXPECT().ExecContext(gomock.Any(), "ROLLBACK PREPARED 'xid'", gomock.Any()).Return(&driver.ResultNoRows, nil)

	conn := &PostgresXAConn{Conn: mockConn}
	assert.NoError(t, conn.Rollback(context.Background(), "xid"))
}

func TestPostgresXAConn_Recover(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockConn := mock.NewMockTestDriverConn(ctrl)
	mockConn.EXPECT().QueryContext(gomock.Any(), "SELECT gid FROM pg_prepared_xacts WHERE database = current_database()", gomock.Any()).
		Return(&postgresMockRows{data: [][]interface{}{{"xid"}, {"another-xid"}}}, nil)

	conn := &PostgresXAConn{Conn: mockConn}
	got, err := conn.Recover(context.Background(), TMStartRScan|TMEndRScan)
	assert.NoError(t, err)
	assert.Equal(t, []string{"xid", "another-xid"}, got)
}

// Expose only the mandatory driver.Conn methods of the underlying mock.
type postgresBasicConn struct{ driver.Conn }

func TestPostgresXAConn_MissingExecerContext(t *testing.T) {
	const wantErr = "postgres xa conn does not implement driver.ExecerContext"
	ctx := context.Background()
	ctrl := gomock.NewController(t)
	mockConn := mock.NewMockTestDriverConn(ctrl)
	conn := &PostgresXAConn{Conn: postgresBasicConn{mockConn}}

	assert.ErrorContains(t, conn.XAPrepare(ctx, "xid"), "requires active transaction")
	assert.NotPanics(t, func() {
		assert.EqualError(t, conn.Commit(ctx, "xid", false), wantErr)
	})
	assert.NotPanics(t, func() {
		assert.EqualError(t, conn.Rollback(ctx, "xid"), wantErr)
	})

	tx := mock.NewMockTestDriverTx(ctrl)
	mockConn.EXPECT().Begin().Return(tx, nil)
	require.NoError(t, conn.Start(ctx, "xid", TMNoFlags))
	assert.NotPanics(t, func() {
		assert.EqualError(t, conn.XAPrepare(ctx, "xid"), wantErr)
	})
	require.Same(t, tx, conn.tx)
	assert.ErrorContains(t, conn.Commit(ctx, "xid", false), "requires prepared transaction")
	tx.EXPECT().Rollback().Return(nil)
	assert.NoError(t, conn.Rollback(ctx, "xid"))
	assert.Nil(t, conn.tx)

	mockConn.EXPECT().Begin().Return(tx, nil)
	require.NoError(t, conn.Start(ctx, "xid", TMNoFlags))
	tx.EXPECT().Commit().Return(nil)
	assert.NoError(t, conn.Commit(ctx, "xid", true))
	assert.Nil(t, conn.tx)
}

func TestPostgresXAConn_MissingQueryerContext(t *testing.T) {
	ctx := context.Background()
	mockConn := mock.NewMockTestDriverConn(gomock.NewController(t))
	conn := &PostgresXAConn{Conn: postgresBasicConn{mockConn}}
	for _, flag := range []int{TMStartRScan, TMStartRScan | TMEndRScan} {
		assert.NotPanics(t, func() {
			xids, err := conn.Recover(ctx, flag)
			assert.Nil(t, xids)
			assert.EqualError(t, err, "postgres xa conn does not implement driver.QueryerContext")
		})
	}
	for _, flag := range []int{TMNoFlags, TMEndRScan} {
		xids, err := conn.Recover(ctx, flag)
		assert.Nil(t, xids)
		assert.NoError(t, err)
	}
	_, err := conn.Recover(ctx, TMFail)
	assert.EqualError(t, err, "invalid arguments")
}

func TestPostgresXAConn_PreparePreservesDriverError(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockConn := mock.NewMockTestDriverConn(ctrl)
	tx := mock.NewMockTestDriverTx(ctrl)
	conn := &PostgresXAConn{Conn: mockConn, tx: tx}
	cause := &pgconn.PgError{Code: "55000", Message: "prepared transactions are disabled"}
	wrapped := fmt.Errorf("prepare: %w", cause)
	mockConn.EXPECT().ExecContext(gomock.Any(), "PREPARE TRANSACTION 'xid'", gomock.Any()).Return(nil, wrapped)

	err := conn.XAPrepare(context.Background(), "xid")
	assert.Same(t, wrapped, err)
	assert.ErrorIs(t, err, cause)
	assert.Same(t, tx, conn.tx)
}
