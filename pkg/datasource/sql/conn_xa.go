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
	gosql "database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/util"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/xa"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/tm"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

var xaConnTimeout time.Duration

var errXABranchLifecycleManaged = errors.New("xa branch lifecycle is managed by XATx or XAConn")

// XAConn Database connection proxy object under XA transaction model
// Conn is assumed to be stateful.
type XAConn struct {
	*Conn

	tx                 driver.Tx
	xaResource         xa.XAResource
	xaErrorClassifier  xa.XAErrorClassifier
	xaBranchXid        *XABranchXid
	xaActive           bool
	rollBacked         bool
	branchRegisterTime time.Time
	prepareTime        time.Time
	isConnKept         bool
}

// xaBranchTx is a sentinel driver.Tx used to satisfy database/sql wiring while
// the real XA branch lifecycle is driven by XATx/XAConn through XA START/END/PREPARE.
// Any direct Commit/Rollback on this placeholder indicates the caller bypassed the XA flow.
type xaBranchTx struct{}

func (xaBranchTx) Commit() error {
	return errXABranchLifecycleManaged
}

func (xaBranchTx) Rollback() error {
	return errXABranchLifecycleManaged
}

// ResetSession is called by database/sql before a pooled connection is reused.
func (c *XAConn) ResetSession(ctx context.Context) error {
	if c.shouldDetachFromPool() {
		return c.detachHeldConnection(ctx)
	}
	c.resetWrapperState()
	return c.Conn.ResetSession(ctx)
}

func (c *XAConn) detachHeldConnection(ctx context.Context) error {
	if c.Conn == nil || c.res == nil || c.res.connector == nil || c.xaBranchXid == nil {
		return driver.ErrBadConn
	}

	replacementConn, err := c.res.connector.Connect(ctx)
	if err != nil {
		return err
	}

	// The two-phase timeout checker may have reclaimed this branch while the
	// wrapper sat idle in the pool. Do not put the copy back in that case, or
	// the reclaimed prepared connection would be resurrected in the keeper.
	c.res.keeperMu.Lock()
	if _, held := c.res.Lookup(c.xaBranchXid.String()); held {
		c.storeHeldConnectionCopy()
	}
	c.res.keeperMu.Unlock()

	c.Conn.targetConn = replacementConn
	c.resetWrapperState()
	return nil
}

func (c *XAConn) resetWrapperState() {
	c.tx = nil
	c.xaResource = nil
	c.xaErrorClassifier = nil
	c.xaBranchXid = nil
	c.xaActive = false
	c.rollBacked = false
	c.branchRegisterTime = time.Time{}
	c.prepareTime = time.Time{}
	c.isConnKept = false
	c.autoCommit = true
	c.txCtx = types.NewTxCtx()
}

func (c *XAConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.createOnceTxContext(ctx) {
		defer func() {
			c.txCtx = types.NewTxCtx()
		}()
	}

	//ret, err := c.createNewTxOnExecIfNeed(ctx, func() (types, error) {
	//	ret, err := c.Conn.PrepareContext(ctx, query)
	//	if err != nil {
	//		return nil, err
	//	}
	//	return types.NewResult(types.WithRows(ret)), nil
	//})

	return c.Conn.PrepareContext(ctx, query)
}

// QueryContext exec xa sql
func (c *XAConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.createOnceTxContext(ctx) {
		defer func() {
			c.txCtx = types.NewTxCtx()
		}()
	}

	ret, err := c.createNewTxOnExecIfNeed(ctx, true, query, args, func() (types.ExecResult, error) {
		ret, err := c.Conn.QueryContext(ctx, query, args)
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

func (c *XAConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.createOnceTxContext(ctx) {
		defer func() {
			c.txCtx = types.NewTxCtx()
		}()
	}

	ret, err := c.createNewTxOnExecIfNeed(ctx, false, query, args, func() (types.ExecResult, error) {
		ret, err := c.Conn.ExecContext(ctx, query, args)
		if err != nil {
			return nil, err
		}
		return types.NewResult(types.WithResult(ret)), nil
	})

	if err != nil {
		return nil, err
	}

	return ret.GetResult(), nil
}

// BeginTx like common transaction. but it just exec XA START
func (c *XAConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if !tm.IsGlobalTx(ctx) {
		tx, err := c.Conn.BeginTx(ctx, opts)
		return tx, err
	}

	previousAutoCommit := c.autoCommit
	previousTxCtx := c.txCtx
	c.autoCommit = false

	c.txCtx = types.NewTxCtx()
	c.txCtx.DBType = c.res.dbType
	c.txCtx.TxOpt = opts
	c.txCtx.ResourceID = c.res.resourceID
	c.txCtx.XID = tm.GetXID(ctx)
	c.txCtx.TransactionMode = types.XAMode

	var tx driver.Tx
	var err error
	if c.xaDBType() == types.DBTypeOracle {
		tx, err = c.Conn.BeginTx(ctx, opts)
		if err != nil {
			c.restoreXABeginState(previousAutoCommit, previousTxCtx)
			return nil, err
		}
		c.tx = tx
	} else {
		// Keep a sentinel target in Tx so any accidental fallback to the generic
		// driver.Tx path fails fast instead of silently masking XA lifecycle bugs.
		branchTx := xaBranchTx{}
		c.tx = branchTx

		tx, err = newTx(
			withDriverConn(c.Conn),
			withTxCtx(c.txCtx),
			withOriginTx(branchTx),
			withXAConn(c),
		)
		if err != nil {
			c.restoreXABeginState(previousAutoCommit, previousTxCtx)
			return nil, err
		}
	}

	if c.xaActive {
		return nil, errors.New("should NEVER happen: setAutoCommit from true to false while xa branch is active")
	}

	baseTx, ok := tx.(*Tx)
	if !ok {
		err := fmt.Errorf("start xa %s transaction failure for the tx is a wrong type", c.txCtx.XID)
		return nil, c.cleanXABeginFailure(tx, err, previousAutoCommit, previousTxCtx)
	}

	baseTx.xaConn = c

	if c.xaDBType() == types.DBTypeOracle {
		if err := xa.ValidateOracleGlobalXID(c.txCtx.XID); err != nil {
			err = fmt.Errorf("invalid oracle xa xid %s, err:%w", c.txCtx.XID, err)
			return nil, c.cleanXABeginFailure(tx, err, previousAutoCommit, previousTxCtx)
		}
	}

	c.branchRegisterTime = time.Now()
	if err := baseTx.register(c.txCtx); err != nil {
		err = fmt.Errorf("failed to register xa branch %s, err:%w", c.txCtx.XID, err)
		return nil, c.cleanXABeginFailure(tx, err, previousAutoCommit, previousTxCtx)
	}

	c.xaBranchXid = XaIdBuild(c.txCtx.XID, c.txCtx.BranchID)
	c.keepIfNecessary()

	if err = c.start(ctx); err != nil {
		err = fmt.Errorf("failed to start xa branch xid:%s err:%w", c.txCtx.XID, err)
		return nil, c.cleanXABeginFailure(tx, err, previousAutoCommit, previousTxCtx)
	}
	c.xaActive = true
	c.rollBacked = false

	return &XATx{tx: tx.(*Tx)}, nil
}

func (c *XAConn) createOnceTxContext(ctx context.Context) bool {
	onceTx := tm.IsGlobalTx(ctx) && c.autoCommit

	if onceTx {
		c.txCtx = types.NewTxCtx()
		c.txCtx.DBType = c.res.dbType
		c.txCtx.ResourceID = c.res.resourceID
		c.txCtx.XID = tm.GetXID(ctx)
		c.txCtx.TransactionMode = types.XAMode
		c.txCtx.GlobalLockRequire = true
	}

	return onceTx
}

func (c *XAConn) createNewTxOnExecIfNeed(ctx context.Context, isQuery bool, query string, args []driver.NamedValue, f func() (types.ExecResult, error)) (types.ExecResult, error) {
	var (
		tx           driver.Tx
		err          error
		xaRollbacked bool // Track if XA rollback was already done to avoid duplicate rollback
	)

	defer func() {
		recoverErr := recover()
		// Check if error is ErrSkip - don't rollback for this special error
		isErrSkip := err != nil && errors.Is(err, driver.ErrSkip)

		if (err != nil && !isErrSkip) || recoverErr != nil {
			// Prefer XATx.Rollback so a registered branch reports phase-1 failure to
			// the TC; fall back to the raw connection rollback for non-autoCommit paths.
			if !xaRollbacked {
				if tx != nil {
					if rollbackErr := tx.Rollback(); rollbackErr != nil {
						log.Errorf("defer rollback xa branch error:%v", rollbackErr)
					}
					xaRollbacked = true
				} else if c.xaActive {
					if rollbackErr := c.Rollback(ctx); rollbackErr != nil {
						log.Errorf("defer rollback xa branch error:%v", rollbackErr)
					}
					xaRollbacked = true
				}
			}
		}
	}()

	currentAutoCommit := c.autoCommit

	// For global transactions in autoCommit mode, each statement is a complete XA branch
	if c.txCtx.TransactionMode != types.Local && tm.IsGlobalTx(ctx) && c.autoCommit {
		tx, err = c.BeginTx(ctx, driver.TxOptions{Isolation: driver.IsolationLevel(gosql.LevelDefault)})
		if err != nil {
			return nil, err
		}
	}

	// execute SQL
	ret, err := f()
	if err != nil && errors.Is(err, driver.ErrSkip) {
		// driver.ErrSkip is not a real failure: with the default go-sql-driver DSN
		// (interpolateParams=false) the direct Execer/Queryer answers ErrSkip for any
		// statement carrying bind parameters, asking database/sql to retry it through
		// the Prepare+Exec fallback path.
		if tx == nil {
			// No XA branch opened for this statement - safe to hand the retry back to
			// database/sql and let it run its own Prepare+Exec fallback.
			return nil, err
		}
		// We already opened an XA branch (XA START) for this statement. We cannot hand
		// the retry back to database/sql: it would run on a *different* pooled
		// connection (autoCommit is now false and txCtx has been reset), leaving this
		// branch registered-but-never-prepared (a leak) and letting the retried write
		// escape the global transaction. Instead run the Prepare+Exec fallback
		// OURSELVES on this same physical connection, which still holds XA START open,
		// so the retried statement stays inside the branch and the normal XA END +
		// XA PREPARE commit below applies unchanged. These helpers never return ErrSkip.
		if isQuery {
			ret, err = c.queryPreparedInBranch(ctx, query, args)
		} else {
			ret, err = c.execPreparedInBranch(ctx, query, args)
		}
	}
	if err != nil {
		// On real error, rollback the entire branch. Prefer XATx.Rollback so the
		// already-registered branch reports phase-1 failure to the TC; fall back to
		// the raw connection rollback for non-autoCommit paths.
		if tx != nil {
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				log.Errorf("failed to rollback xa branch of :%s, err:%v", c.txCtx.XID, rollbackErr)
			}
		} else if c.xaActive {
			if rollbackErr := c.Rollback(ctx); rollbackErr != nil {
				log.Errorf("failed to rollback xa branch of :%s, err:%v", c.txCtx.XID, rollbackErr)
			}
		}
		xaRollbacked = true // Mark that rollback was handled
		return nil, err
	}

	// For autoCommit mode with global transaction, commit the branch now:
	// XA END + XA PREPARE + report phase-1 success to TC.
	if tx != nil && currentAutoCommit {
		// A query statement returns an open result set that still occupies this
		// connection's read buffer. Running XA END + XA PREPARE here - before the
		// caller has drained/closed the rows - issues a new command on top of that
		// unread result set, which go-sql-driver rejects as a "busy buffer" /
		// "commands out of sync" error and database/sql surfaces as
		// "driver: bad connection", forcing the whole transaction to roll back
		// (issue #904, e.g. SELECT ... FOR UPDATE followed by UPDATE). Defer the
		// branch commit until the caller closes the rows, mirroring AT mode's
		// RowsCommitOnClose handling. xaDeferredCommitTx keeps the inline path's
		// rollback-on-commit-failure semantics so a failed deferred commit never
		// leaves a prepared branch holding locks. (GetRows must only be called on
		// a query result - it panics on a write result - hence the isQuery gate.)
		if isQuery {
			if dr := ret.GetRows(); dr != nil {
				return types.NewResult(types.WithRows(&RowsCommitOnClose{
					rows: dr,
					tx:   xaDeferredCommitTx{tx: tx},
				})), nil
			}
		}
		if err = tx.Commit(); err != nil {
			log.Errorf("xa transaction commit failure xid:%s, err:%v", c.txCtx.XID, err)
			// XA End & Rollback
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				log.Errorf("xa transaction rollback failure xid:%s, err:%v", c.txCtx.XID, rollbackErr)
			}
			xaRollbacked = true
			return nil, err
		}
	}

	return ret, nil
}

// execPreparedInBranch runs an ExecContext statement through the driver's
// Prepare+Exec path on the XAConn's own physical connection, which is still inside
// the open XA branch (XA START has been issued and not yet ended). It exists so a
// statement that answers driver.ErrSkip on the direct Execer path - the default
// go-sql-driver behavior for parameterized statements - can still be executed
// without handing the retry back to database/sql, which would run it on a different
// connection outside the branch. Unlike the direct path this never returns
// driver.ErrSkip: it either produces a concrete result or a concrete error.
func (c *XAConn) execPreparedInBranch(ctx context.Context, query string, args []driver.NamedValue) (types.ExecResult, error) {
	preparer, ok := c.Conn.targetConn.(driver.ConnPrepareContext)
	if !ok {
		return nil, fmt.Errorf("xa branch %s: driver connection does not support PrepareContext, cannot recover from ErrSkip", c.txCtx.XID)
	}
	stmt, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	execer, ok := stmt.(driver.StmtExecContext)
	if !ok {
		return nil, fmt.Errorf("xa branch %s: prepared statement does not support ExecContext, cannot recover from ErrSkip", c.txCtx.XID)
	}
	res, err := execer.ExecContext(ctx, args)
	if err != nil {
		return nil, err
	}
	return types.NewResult(types.WithResult(res)), nil
}

// queryPreparedInBranch is the QueryContext counterpart of execPreparedInBranch.
// The prepared statement must outlive the result set, so it is wrapped in
// rowsWithStmt, which closes the statement when the rows are closed (this composes
// with RowsCommitOnClose: draining the rows closes both the driver rows and the
// statement and then runs the deferred XA END + XA PREPARE).
func (c *XAConn) queryPreparedInBranch(ctx context.Context, query string, args []driver.NamedValue) (types.ExecResult, error) {
	preparer, ok := c.Conn.targetConn.(driver.ConnPrepareContext)
	if !ok {
		return nil, fmt.Errorf("xa branch %s: driver connection does not support PrepareContext, cannot recover from ErrSkip", c.txCtx.XID)
	}
	stmt, err := preparer.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	queryer, ok := stmt.(driver.StmtQueryContext)
	if !ok {
		_ = stmt.Close()
		return nil, fmt.Errorf("xa branch %s: prepared statement does not support QueryContext, cannot recover from ErrSkip", c.txCtx.XID)
	}
	rows, err := queryer.QueryContext(ctx, args)
	if err != nil {
		_ = stmt.Close()
		return nil, err
	}
	return types.NewResult(types.WithRows(util.NewRowsWithStmt(rows, stmt))), nil
}

// xaDeferredCommitTx wraps an XA branch tx whose commit is deferred until the
// query's rows are closed (see createNewTxOnExecIfNeed / RowsCommitOnClose).
// It mirrors the inline exec path: if the deferred XA END + XA PREPARE (or the
// phase-1 report to the TC) fails, the branch is rolled back so it does not stay
// prepared and hold locks.
type xaDeferredCommitTx struct {
	tx driver.Tx
}

func (t xaDeferredCommitTx) Commit() error {
	if err := t.tx.Commit(); err != nil {
		log.Errorf("deferred xa branch commit failed, rolling back branch: %v", err)
		if rollbackErr := t.tx.Rollback(); rollbackErr != nil {
			log.Errorf("deferred xa branch rollback failed: %v", rollbackErr)
		}
		return err
	}
	return nil
}

func (t xaDeferredCommitTx) Rollback() error {
	return t.tx.Rollback()
}

func (c *XAConn) keepIfNecessary() {
	if c.xaBranchXid == nil {
		return
	}
	if c.ShouldBeHeld() {
		if err := c.res.Hold(c.xaBranchXid.String(), c); err == nil {
			c.isConnKept = true
		}
	}
}

func (c *XAConn) releaseIfNecessary() {
	// cleanXABranchContext nils xaBranchXid once a branch is no longer kept, and
	// the two-phase timeout checker force-closes committed connections after the
	// hold time elapses. Guard against the nil branch xid so that sweep (which
	// calls CloseForce -> cleanXABranchContext -> releaseIfNecessary) does not
	// dereference a nil *XABranchXid via String().
	if c.xaBranchXid == nil {
		return
	}
	if c.ShouldBeHeld() && c.xaBranchXid.String() != "" {
		if c.isConnKept {
			c.res.Release(c.xaBranchXid.String())
			c.isConnKept = false
		}
	}
}

func (c *XAConn) start(ctx context.Context) error {
	xaResource, err := xa.CreateXAResource(c.Conn.targetConn, c.dbType)
	if err != nil {
		return fmt.Errorf("create xa xid:%s resoruce err:%w", c.txCtx.XID, err)
	}
	c.xaResource = xaResource
	c.xaErrorClassifier = xa.CreateErrorClassifier(c.dbType)

	if err := c.xaResource.Start(ctx, c.xaBranchXid.String(), xa.TMNoFlags); err != nil {
		return fmt.Errorf("xa xid %s resource connection start err:%w", c.txCtx.XID, err)
	}

	if err := c.termination(c.xaBranchXid.String()); err != nil {
		c.xaResource.End(ctx, c.xaBranchXid.String(), c.rollbackEndFlag())
		c.XaRollback(ctx, c.xaBranchXid)
		return err
	}
	return nil
}

func (c *XAConn) end(ctx context.Context, flags int) error {
	err := c.xaResource.End(ctx, c.xaBranchXid.String(), flags)
	if err != nil {
		return err
	}
	err = c.termination(c.xaBranchXid.String())
	if err != nil {
		return err
	}
	return nil
}

func (c *XAConn) termination(xaBranchXid string) error {
	branchStatus, err := branchStatus(xaBranchXid)
	if err != nil {
		c.releaseIfNecessary()
		return fmt.Errorf("failed xa branch [%v] the global transaction has finish, branch status: [%v]", c.txCtx.XID, branchStatus)
	}
	return nil
}

func (c *XAConn) cleanXABranchContext() {
	h, _ := time.ParseDuration("-1000h")
	c.branchRegisterTime = time.Now().Add(h)
	c.prepareTime = time.Now().Add(h)
	c.xaActive = false
	if !c.isConnKept {
		c.xaBranchXid = nil
	}
}

func (c *XAConn) restoreXABeginState(autoCommit bool, txCtx *types.TransactionContext) {
	c.autoCommit = autoCommit
	c.txCtx = txCtx
	c.tx = nil
}

func (c *XAConn) cleanXABeginFailure(tx driver.Tx, cause error, autoCommit bool, txCtx *types.TransactionContext) error {
	defer c.restoreXABeginState(autoCommit, txCtx)

	c.releaseIfNecessary()
	c.cleanXABranchContext()

	baseTx, ok := tx.(*Tx)
	if !ok || baseTx.target == nil {
		return cause
	}
	if _, sentinel := baseTx.target.(xaBranchTx); sentinel {
		return cause
	}
	if err := tx.Rollback(); err != nil {
		return errors.Join(cause, fmt.Errorf("failed to rollback target transaction after XA begin failure: %w", err))
	}
	return cause
}

func (c *XAConn) Rollback(ctx context.Context) error {
	if c.autoCommit {
		return nil
	}

	if !c.xaActive || c.xaBranchXid == nil {
		return fmt.Errorf("should NOT rollback on an inactive session")
	}

	// Capture the branch ID before cleanup can clear the branch XID.
	branchID := c.xaBranchXid.GetBranchId()

	var rollbackErr error
	if !c.rollBacked {
		endFlag := c.rollbackEndFlag()
		if err := c.xaResource.End(ctx, c.xaBranchXid.String(), endFlag); err != nil {
			// Handle XAER_RMFAIL exception - check if it's already ended
			if c.xaErrorClassifier.IsAlreadyEnded(err) {
				log.Infof("XA branch already ended, continuing with rollback for xid: %s", c.txCtx.XID)
				// Already ended, continue with rollback
			} else {
				rollbackErr = err
			}
		}

		// Then perform XA rollback
		if err := c.XaRollback(ctx, c.xaBranchXid); err != nil {
			// The branch may still be open; do not return this connection to the pool.
			c.invalidate()
			// A failed phase-1 rollback must also drop the held connection so
			// database/sql closes the invalid physical connection. Phase-2
			// rollback keeps the keeper entry for a retry instead.
			c.releaseIfNecessary()
			if rollbackErr != nil {
				rollbackErr = errors.Join(rollbackErr, err)
			} else {
				rollbackErr = err
			}
		} else {
			c.rollBacked = true
		}
	}
	c.cleanXABranchContext()

	if rollbackErr != nil {
		return c.rollbackErrorHandle(branchID, rollbackErr)
	}

	return nil
}

func (c *XAConn) rollbackEndFlag() int {
	if c.xaDBType() == types.DBTypeOracle {
		return xa.TMSuccess
	}
	return xa.TMFail
}

func (c *XAConn) rollbackErrorHandle(branchID uint64, cause error) error {
	return fmt.Errorf("failed to rollback xa branch on [%v] - [%v]: %w", c.txCtx.XID, branchID, cause)
}

func (c *XAConn) Commit(ctx context.Context) error {
	if c.autoCommit {
		return nil
	}

	if !c.xaActive || c.xaBranchXid == nil {
		return fmt.Errorf("should NOT commit on an inactive session")
	}

	now := time.Now()
	if err := c.end(ctx, xa.TMSuccess); err != nil {
		return c.commitErrorHandle(ctx, err)
	}

	if err := c.checkTimeout(ctx, now); err != nil {
		return c.commitErrorHandle(ctx, err)
	}

	if err := c.xaResource.XAPrepare(ctx, c.xaBranchXid.String()); err != nil {
		if errors.Is(err, xa.ErrXAReadOnly) {
			c.finishCompletedTargetTx(true)
			setBranchStatus(c.xaBranchXid.String(), branch.BranchStatusPhasetwoCommitted)
			c.cleanXABranchContext()
			return nil
		}
		return c.commitErrorHandle(ctx, err)
	}

	c.prepareTime = time.Now()
	if c.xaDBType() == types.DBTypeOracle && !c.ShouldBeHeld() {
		// Oracle DBMS_XA detaches the prepared branch from this session after
		// XA_END + XA_PREPARE. End go-ora's local transaction wrapper now so
		// the driver restores autoCommit=true and the physical connection can
		// safely return to database/sql's pool while phase 2 runs on a fresh
		// connection.
		if err := c.finishTargetTx(false); err != nil {
			log.Errorf("finish oracle target transaction after xa prepare failed, xid:%v, err:%v", c.xaBranchXid, err)
			c.invalidate()
		}
	}
	c.storeHeldConnectionCopy()

	// Phase-1 is done: this session no longer has an in-flight XA branch. Clear
	// the session-active flag (and branch XID when the connection is not held)
	// so a subsequent autoCommit statement on the same pooled connection can
	// open a fresh branch instead of tripping the "xa branch is active" guard
	// in BeginTx. When held, xaBranchXid and prepareTime remain intact so
	// phase-2 XaCommit/XaRollback can locate the prepared session.
	c.xaActive = false
	if !c.isConnKept {
		c.xaBranchXid = nil
	}

	return nil
}

func (c *XAConn) commitErrorHandle(ctx context.Context, cause error) error {
	if err := c.XaRollback(ctx, c.xaBranchXid); err != nil {
		c.invalidate()
		c.releaseIfNecessary()
		cause = errors.Join(cause,
			fmt.Errorf("failed to rollback XA branch after commit-failure xid:%s, err:%w", c.txCtx.XID, err))
	}
	c.cleanXABranchContext()
	return cause
}

func (c *XAConn) ShouldBeHeld() bool {
	if c.res == nil {
		return false
	}
	return c.res.IsShouldBeHeld() || c.res.GetDbType() == types.DBTypeUnknown
}

func (c *XAConn) shouldDetachFromPool() bool {
	return c.isConnKept && c.ShouldBeHeld() && c.xaBranchXid != nil && !c.prepareTime.IsZero()
}

func (c *XAConn) checkTimeout(ctx context.Context, now time.Time) error {
	if now.Sub(c.branchRegisterTime) > xaConnTimeout {
		c.XaRollback(ctx, c.xaBranchXid)
		return fmt.Errorf("XA branch timeout error xid:%s", c.txCtx.XID)
	}
	return nil
}

func (c *XAConn) Close() error {
	c.rollBacked = false
	if c.isConnKept && c.ShouldBeHeld() {
		return nil
	}
	c.cleanXABranchContext()
	// Check if Conn is nil before calling Close
	if c.Conn == nil {
		return nil
	}
	return c.Conn.Close()
}

func (c *XAConn) CloseForce() error {
	if err := c.Conn.Close(); err != nil {
		return err
	}
	c.rollBacked = false
	c.cleanXABranchContext()
	c.releaseIfNecessary()
	return nil
}

func (c *XAConn) XaCommit(ctx context.Context, xaXid XAXid) error {
	c.lockKeeper()
	defer c.unlockKeeper()

	err := c.xaResource.Commit(ctx, xaXid.String(), false)
	if c.isBranchCommitted(err) {
		c.finishCompletedTargetTx(true)
	} else if c.isBranchRollbacked(err) {
		c.finishCompletedTargetTx(false)
	}
	return err
}

func (c *XAConn) XaRollbackByBranchId(ctx context.Context, xaXid XAXid) error {
	return c.XaRollback(ctx, xaXid)
}

func (c *XAConn) XaRollback(ctx context.Context, xaXid XAXid) error {
	c.lockKeeper()
	defer c.unlockKeeper()

	err := c.xaResource.Rollback(ctx, xaXid.String())
	if c.isBranchRollbacked(err) {
		c.finishCompletedTargetTx(false)
	} else if c.isBranchCommitted(err) {
		c.finishCompletedTargetTx(true)
	}
	return err
}

// lockKeeper serializes phase-2 XA calls with the two-phase timeout checker so a
// prepared connection cannot be force-closed while it is in use.
func (c *XAConn) lockKeeper() {
	if c.res != nil {
		c.res.keeperMu.Lock()
	}
}

func (c *XAConn) unlockKeeper() {
	if c.res != nil {
		c.res.keeperMu.Unlock()
	}
}

func (c *XAConn) isBranchCommitted(err error) bool {
	if err == nil {
		return true
	}
	if classifier, ok := c.xaErrorClassifier.(xa.XACommitErrorClassifier); ok {
		return classifier.IsAlreadyCommitted(err)
	}
	return c.isBranchFinished(err)
}

func (c *XAConn) isBranchRollbacked(err error) bool {
	if err == nil {
		return true
	}
	if classifier, ok := c.xaErrorClassifier.(xa.XARollbackErrorClassifier); ok {
		return classifier.IsAlreadyRollbacked(err)
	}
	return c.isBranchFinished(err)
}

func (c *XAConn) isBranchFinished(err error) bool {
	return c.xaErrorClassifier != nil && c.xaErrorClassifier.IsAlreadyEnded(err)
}

func (c *XAConn) finishTargetTx(commit bool) error {
	if c.xaDBType() != types.DBTypeOracle || c.tx == nil {
		return nil
	}

	tx, ok := c.tx.(*Tx)
	if !ok || tx.target == nil {
		return nil
	}

	var err error
	if commit {
		err = tx.target.Commit()
	} else {
		err = tx.target.Rollback()
	}
	c.tx = nil
	c.autoCommit = true
	return err
}

func (c *XAConn) finishCompletedTargetTx(commit bool) {
	if err := c.finishTargetTx(commit); err != nil {
		log.Errorf("finish target transaction after xa branch completed failed, xid:%v, err:%v", c.xaBranchXid, err)
		c.invalidate()
	}
	c.releaseIfNecessary()
}

func (c *XAConn) storeHeldConnectionCopy() {
	if !c.isConnKept || c.Conn == nil || c.res == nil || c.xaBranchXid == nil {
		return
	}

	heldBaseConn := *c.Conn
	heldXAConn := *c
	heldXAConn.Conn = &heldBaseConn
	c.res.keeper.Store(c.xaBranchXid.String(), &heldXAConn)
}

func (c *XAConn) xaDBType() types.DBType {
	if c.Conn == nil {
		return types.DBTypeUnknown
	}
	if c.Conn.dbType != 0 && c.Conn.dbType != types.DBTypeUnknown {
		return c.Conn.dbType
	}
	if c.Conn.res != nil {
		return c.Conn.res.GetDbType()
	}
	return types.DBTypeUnknown
}
