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
	"sync/atomic"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/exec"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/util"
)

// Conn is a connection to a database. It is not used concurrently
// by multiple goroutines.
//
// Conn is assumed to be stateful.
type Conn struct {
	res        *DBResource
	txCtx      *types.TransactionContext
	targetConn driver.Conn
	autoCommit bool
	dbName     string
	dbType     types.DBType
	invalid    atomic.Bool
	xaConn     *XAConn
}

func (c *Conn) invalidate() { c.invalid.Store(true) }

func (c *Conn) IsValid() bool {
	if c.invalid.Load() {
		return false
	}
	if validator, ok := c.targetConn.(driver.Validator); ok {
		return validator.IsValid()
	}
	return true
}

// ResetSession is called prior to executing a query on the connection
// if the connection has been used before. If the driver returns ErrBadConn
// the connection is discarded.
func (c *Conn) ResetSession(ctx context.Context) error {
	if c.xaConn != nil {
		return c.xaConn.ResetSession(ctx)
	}
	return c.resetSession(ctx)
}

func (c *Conn) resetSession(ctx context.Context) error {
	conn, ok := c.targetConn.(driver.SessionResetter)
	if !ok {
		return driver.ErrSkip
	}

	c.autoCommit = true
	c.txCtx = types.NewTxCtx()
	return conn.ResetSession(ctx)
}

// Prepare returns a prepared statement, bound to this connection.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	if err := c.beforeSQL(query); err != nil {
		return nil, err
	}
	s, err := c.targetConn.Prepare(query)
	if err != nil {
		return nil, err
	}

	return &Stmt{
		conn:  c,
		stmt:  s,
		query: query,
		res:   c.res,
		txCtx: c.txCtx,
	}, nil
}

// PrepareContext
func (c *Conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.beforeSQL(query); err != nil {
		return nil, err
	}
	conn, ok := c.targetConn.(driver.ConnPrepareContext)
	if !ok {
		stmt, err := c.targetConn.Prepare(query)
		if err != nil {
			return nil, err
		}

		return &Stmt{conn: c, stmt: stmt, query: query, res: c.res, txCtx: c.txCtx}, nil
	}

	s, err := conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}

	return &Stmt{
		conn:  c,
		stmt:  s,
		query: query,
		res:   c.res,
		txCtx: c.txCtx,
	}, nil
}

// Exec warning: if you want to use global transaction, please use ExecContext function
func (c *Conn) Exec(query string, args []driver.Value) (driver.Result, error) {
	if err := c.beforeSQL(query); err != nil {
		return nil, err
	}
	conn, ok := c.targetConn.(driver.Execer)
	if !ok {
		return nil, driver.ErrSkip
	}

	ret, err := conn.Exec(query, args)
	if err != nil {
		return nil, err
	}

	return normalizeDriverResult(ret), nil
}

// ExecContext
func (c *Conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.beforeSQL(query); err != nil {
		return nil, err
	}
	targetConn, ok := c.targetConn.(driver.ExecerContext)
	if !ok {
		return c.Exec(query, util.NamedValueToValue(args))
	}

	ret, err := targetConn.ExecContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	return normalizeDriverResult(ret), nil
}

func normalizeDriverResult(ret driver.Result) driver.Result {
	if ret == nil {
		return driver.ResultNoRows
	}
	return ret
}

// Query
func (c *Conn) Query(query string, args []driver.Value) (driver.Rows, error) {
	if err := c.beforeSQL(query); err != nil {
		return nil, err
	}
	conn, ok := c.targetConn.(driver.Queryer)
	if !ok {
		return nil, driver.ErrSkip
	}

	executor, err := exec.BuildExecutor(c.res.dbType, c.txCtx.TransactionMode, query)
	if err != nil {
		return nil, err
	}

	execCtx := c.newExecContext(c.txCtx, query, args, nil)

	ret, err := executor.ExecWithValue(context.Background(), execCtx,
		func(ctx context.Context, query string, args []driver.NamedValue) (types.ExecResult, error) {
			ret, err := conn.Query(query, util.NamedValueToValue(args))
			if err != nil {
				return nil, err
			}

			return types.NewResult(types.WithRows(ret)), nil
		})
	if err != nil {
		return nil, err
	}

	return ret.GetRows(), nil
}

// QueryContext
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.beforeSQL(query); err != nil {
		return nil, err
	}
	conn, ok := c.targetConn.(driver.QueryerContext)
	if !ok {
		return c.Query(query, util.NamedValueToValue(args))
	}

	ret, err := conn.QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}

	return types.NewResult(types.WithRows(ret)).GetRows(), nil
}

// Begin starts and returns a new transaction.
//
// Deprecated: Drivers should implement ConnBeginTx instead (or additionally).
func (c *Conn) Begin() (driver.Tx, error) {
	if c.xaConn != nil {
		if err := c.xaConn.checkBusinessUse(true); err != nil {
			return nil, err
		}
	}
	c.autoCommit = false

	tx, err := c.targetConn.Begin()
	if err != nil {
		return nil, err
	}

	if c.txCtx == nil {
		c.txCtx = types.NewTxCtx()
		c.txCtx.DBType = c.res.dbType
		c.txCtx.TxOpt = driver.TxOptions{}
	}

	return newTx(
		withDriverConn(c),
		withTxCtx(c.txCtx),
		withOriginTx(tx),
	)
}

// BeginTx Open a transaction and judge whether the current transaction needs to open a
//
//	global transaction according to tranCtx. If so, it needs to be included in the transaction management of seata
func (c *Conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.xaConn != nil {
		if err := c.xaConn.checkBusinessUse(true); err != nil {
			return nil, err
		}
	}
	return c.beginTx(ctx, opts)
}

func (c *Conn) beginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.txCtx == nil {
		c.txCtx = types.NewTxCtx()
		if c.res != nil {
			c.txCtx.DBType = c.res.dbType
		}
		c.txCtx.TxOpt = opts
	}

	if c.txCtx.TransactionMode == types.XAMode {
		previousAutoCommit := c.autoCommit
		c.autoCommit = false
		var tx driver.Tx
		var err error
		if c.dbType == types.DBTypeOracle {
			tx, err = c.beginTargetTx(ctx, opts)
			if err != nil {
				c.autoCommit = previousAutoCommit
				return nil, err
			}
		}
		return newTx(
			withDriverConn(c),
			withTxCtx(c.txCtx),
			withOriginTx(tx),
		)
	}

	tx, err := c.beginTargetTx(ctx, opts)
	if err != nil {
		return nil, err
	}

	return newTx(
		withDriverConn(c),
		withTxCtx(c.txCtx),
		withOriginTx(tx),
	)
}

func (c *Conn) beginTargetTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if conn, ok := c.targetConn.(driver.ConnBeginTx); ok {
		return conn.BeginTx(ctx, opts)
	}
	c.autoCommit = false
	tx, err := c.targetConn.Begin()
	if err != nil {
		return nil, err
	}
	if c.txCtx == nil {
		c.txCtx = types.NewTxCtx()
		if c.res != nil {
			c.txCtx.DBType = c.res.dbType
		}
		c.txCtx.TxOpt = opts
	}
	return tx, nil
}

func (c *Conn) GetAutoCommit() bool {
	return c.autoCommit
}

func (c *Conn) newExecContext(txCtx *types.TransactionContext, query string, values []driver.Value, namedValues []driver.NamedValue) *types.ExecContext {
	if c.xaConn != nil && exec.HasSQLHooks() {
		c.xaConn.keeperMu.Lock()
		c.xaConn.probeUntrusted = true
		c.xaConn.detachOnPrepareKnown = false
		c.xaConn.keeperMu.Unlock()
	}
	if txCtx == nil {
		txCtx = c.txCtx
	}
	var metaReader types.TableMetaReader
	if c.res != nil {
		metaReader = c.res.metaCache
	}

	return &types.ExecContext{
		TxCtx:                txCtx,
		Query:                query,
		Values:               values,
		NamedValues:          namedValues,
		Conn:                 c.targetConn,
		TableMetaReader:      metaReader,
		DBName:               c.dbName,
		DBType:               c.dbType,
		DbVersion:            c.GetDbVersion(),
		IsSupportsSavepoints: true,
		IsAutoCommit:         c.GetAutoCommit(),
	}
}

func (c *Conn) GetDbVersion() string {
	if c.res == nil {
		return ""
	}
	return c.res.GetDbVersion()
}

// Close invalidates and potentially stops any current
// prepared statements and transactions, marking this
// connection as no longer in use.
//
// Because the sql package maintains a free pool of
// connections and only calls Close when there's a surplus of
// idle connections, it shouldn't be necessary for drivers to
// do their own connection caching.
//
// Drivers must ensure all network calls made by Close
// do not block indefinitely (e.g. apply a timeout).
func (c *Conn) Close() error {
	if c.xaConn != nil {
		return c.xaConn.Close()
	}
	c.txCtx = types.NewTxCtx()
	return c.targetConn.Close()
}

func (c *Conn) beforeSQL(query string) error {
	if c == nil || c.xaConn == nil {
		return nil
	}
	return c.xaConn.beforeBusinessSQL(query)
}
