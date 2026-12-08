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
	"reflect"
	"strings"
	"sync"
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

	tx                   driver.Tx
	xaResource           xa.XAResource
	xaErrorClassifier    xa.XAErrorClassifier
	xaBranchXid          *XABranchXid
	xaActive             bool
	rollBacked           bool
	branchRegisterTime   time.Time
	prepareTime          time.Time
	keeperMu             sync.Mutex
	keepInKeeper         bool
	shouldBeHeld         bool
	detachOnPrepareKnown bool
	detachOnPrepare      bool
	isConnKept           bool
	preparedForPhaseTwo  bool
	poolDiscarded        bool
	physicalClosed       bool
	phaseTwoOnly         bool
	phaseOneStarting     bool
	prepareAttempted     bool
	probeUntrusted       bool
	releaseRecoverySlot  func()
	pendingStmtCloses    []driver.Stmt
	needsSessionCleanup  bool
	// phaseTwoDone is non-nil while a phase-two XA COMMIT/ROLLBACK is running
	// on the physical connection and is closed when that operation finishes.
	phaseTwoDone chan struct{}
	// closeAfterPhaseTwo records a close request that arrived while a
	// phase-two operation was in flight; the operation owner performs it.
	closeAfterPhaseTwo bool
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

func (c *XAConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if err := c.checkBusinessUse(false); err != nil {
		return nil, err
	}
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
	if err := c.checkBusinessUse(false); err != nil {
		return nil, err
	}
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
	if err := c.checkBusinessUse(false); err != nil {
		return nil, err
	}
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
	c.Conn.xaConn = c
	if err := c.checkBusinessUse(true); err != nil {
		return nil, err
	}
	if !tm.IsGlobalTx(ctx) {
		if c.txCtx != nil && c.txCtx.TransactionMode == types.XAMode {
			c.txCtx = types.NewTxCtx()
		}
		tx, err := c.Conn.BeginTx(ctx, opts)
		return tx, err
	}

	previousAutoCommit := c.autoCommit
	previousTxCtx := c.txCtx
	c.keeperMu.Lock()
	c.phaseOneStarting = true
	c.prepareAttempted = false
	c.keeperMu.Unlock()
	defer func() { c.keeperMu.Lock(); c.phaseOneStarting = false; c.keeperMu.Unlock() }()
	c.autoCommit = false

	c.txCtx = types.NewTxCtx()
	c.txCtx.DBType = c.res.dbType
	c.txCtx.TxOpt = opts
	c.txCtx.ResourceID = c.res.resourceID
	c.txCtx.XID = tm.GetXID(ctx)
	c.txCtx.TransactionMode = types.XAMode

	var tx driver.Tx
	var err error
	if c.dbType == types.DBTypeOracle {
		tx, err = c.Conn.beginTx(ctx, opts)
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

	c.keeperMu.Lock()
	if c.xaActive {
		c.keeperMu.Unlock()
		return nil, errors.New("should NEVER happen: setAutoCommit from true to false while xa branch is active")
	}
	// rollBacked belongs to the active XA branch. A pooled XAConn can be
	// reused for a different branch after the previous branch was rolled back.
	c.rollBacked = false
	c.keeperMu.Unlock()

	baseTx, ok := tx.(*Tx)
	if !ok {
		err := fmt.Errorf("start xa %s transaction failure for the tx is a wrong type", c.txCtx.XID)
		return nil, c.cleanXABeginFailure(tx, err, previousAutoCommit, previousTxCtx)
	}

	baseTx.xaConn = c

	c.branchRegisterTime = time.Now()
	c.res.beginRegistration(c.txCtx.XID)
	if err := baseTx.register(c.txCtx); err != nil {
		c.res.finishRegistration(c.txCtx.XID, nil)
		err = fmt.Errorf("failed to register xa branch %s, err:%w", c.txCtx.XID, err)
		return nil, c.cleanXABeginFailure(tx, err, previousAutoCommit, previousTxCtx)
	}

	c.keeperMu.Lock()
	c.xaBranchXid = XaIdBuild(c.txCtx.XID, c.txCtx.BranchID)
	c.keeperMu.Unlock()
	c.res.finishRegistration(c.txCtx.XID, c.xaBranchXid)
	c.configureConnectionHold(ctx)

	if err = c.start(ctx); err != nil {
		xid := c.xaBranchXid
		beginErr := c.cleanXABeginFailure(tx, fmt.Errorf("failed to start xa branch xid:%s err:%w", c.txCtx.XID, err), previousAutoCommit, previousTxCtx)
		if c.xaDBType() != types.DBTypeOracle || !c.Conn.IsValid() {
			c.invalidate()
			beginErr = errors.Join(beginErr, c.CloseForce())
		}
		c.res.publishBranch(xid, false, branch.BranchStatusPhasetwoRollbacked)
		return nil, beginErr
	}
	c.keeperMu.Lock()
	c.xaActive = true
	c.rollBacked = false
	c.keeperMu.Unlock()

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

func (c *XAConn) ResetSession(ctx context.Context) error {
	c.keeperMu.Lock()
	if c.physicalClosed || c.isConnKept || c.preparedForPhaseTwo || c.phaseTwoDone != nil || c.xaActive || c.phaseOneStarting {
		c.poolDiscarded = true
		c.keeperMu.Unlock()
		return driver.ErrBadConn
	}
	c.rollBacked = false
	if !isNativeMySQLConn(c.targetConn) {
		c.detachOnPrepareKnown = false
	}
	c.keeperMu.Unlock()

	return c.Conn.resetSession(ctx)
}

func (c *XAConn) isKept() bool {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()
	return c.isConnKept
}

func (c *XAConn) configureConnectionHold(ctx context.Context) {
	c.keeperMu.Lock()
	c.keepInKeeper = c.res.keepInKeeper
	c.shouldBeHeld = c.res.IsShouldBeHeld()
	if c.res.detachUnsupported.Load() {
		c.shouldBeHeld = true
		c.keeperMu.Unlock()
		return
	}
	if c.probeUntrusted || (c.xaDBType() == types.DBTypeMySQL && !xa.UsesDefaultMySQLFactory()) {
		c.shouldBeHeld = true
		c.keeperMu.Unlock()
		return
	}
	probeXADetachOnPrepare := c.res.probeXADetachOnPrepare
	detachOnPrepareKnown := c.detachOnPrepareKnown
	detachOnPrepare := c.detachOnPrepare
	c.keeperMu.Unlock()
	if !probeXADetachOnPrepare {
		return
	}
	if detachOnPrepareKnown {
		c.keeperMu.Lock()
		c.shouldBeHeld = !detachOnPrepare
		c.keeperMu.Unlock()
		return
	}

	probedDetachOnPrepare, err := selectMySQLXADetachOnPrepare(ctx, c.Conn.targetConn)
	c.keeperMu.Lock()
	c.detachOnPrepareKnown = err == nil
	c.detachOnPrepare = probedDetachOnPrepare
	if err != nil {
		c.res.cacheUnsupportedDetach(err)
		// The safe fallback is to retain the actual owner connection.
		c.shouldBeHeld = true
		c.keeperMu.Unlock()
		log.Errorf("probe xa_detach_on_prepare on XA connection: %v", err)
		return
	}
	c.shouldBeHeld = !probedDetachOnPrepare
	c.keeperMu.Unlock()
}

func (c *XAConn) keepIfNecessary() {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()

	if c.xaBranchXid == nil {
		return
	}
	// Keep the owner whenever the resource explicitly requires it or when the
	// database type is unknown. Unknown/custom XA resources must use the
	// conservative ShouldBeHeld fallback even though DBResource.checkDbVersion
	// cannot set keepInKeeper for them.
	if c.ShouldBeHeld() {
		if err := c.res.Hold(c.xaBranchXid.String(), c); err == nil {
			c.isConnKept = true
		}
	}
}

func (c *XAConn) releaseIfNecessary() {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()
	c.releaseIfNecessaryLocked()
}

func (c *XAConn) releaseIfNecessaryLocked() {
	if !c.isConnKept || c.xaBranchXid == nil {
		return
	}

	c.res.Release(c.xaBranchXid.String())
	c.isConnKept = false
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
	status, err := branchStatus(xaBranchXid)
	if err != nil {
		return fmt.Errorf("get XA branch status for [%s]: %w", xaBranchXid, err)
	}

	switch status {
	case branch.BranchStatusPhasetwoCommitted, branch.BranchStatusPhasetwoRollbacked:
		c.releaseIfNecessary()
		return fmt.Errorf(
			"XA branch [%v] has already terminated, branch status: [%v]",
			c.txCtx.XID,
			status,
		)
	}

	return nil
}

func (c *XAConn) cleanXABranchContext() {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()
	c.cleanXABranchContextLocked()
}

func (c *XAConn) cleanXABranchContextLocked() {
	h, _ := time.ParseDuration("-1000h")
	c.branchRegisterTime = time.Now().Add(h)
	c.prepareTime = time.Now().Add(h)
	c.preparedForPhaseTwo = false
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
	if !c.xaActive || c.xaBranchXid == nil {
		return fmt.Errorf("should NOT rollback on an inactive session")
	}
	if c.autoCommit {
		return nil
	}
	xid := c.xaBranchXid
	var endErr error
	if !c.rollBacked {
		endErr = c.xaResource.End(ctx, xid.String(), c.rollbackEndFlag())
		if endErr != nil && c.xaErrorClassifier != nil && c.xaErrorClassifier.IsAlreadyEnded(endErr) {
			endErr = nil
		}
		status, rollbackErr := c.rollbackPhaseOne(ctx, xid)
		if rollbackErr != nil {
			c.finishFailedPhaseOne(xid, status)
			return c.rollbackErrorHandle(xid.GetBranchId(), errors.Join(endErr, rollbackErr))
		}
		c.rollBacked = true
	}
	c.res.publishBranch(xid, false, branch.BranchStatusPhasetwoRollbacked)
	c.cleanXABranchContext()
	c.autoCommit = true
	if endErr != nil {
		return c.rollbackErrorHandle(xid.GetBranchId(), endErr)
	}
	return nil
}

func (c *XAConn) rollbackRegisteredBranch(ctx context.Context, xid XAXid, prepared bool) error {
	c.keeperMu.Lock()
	matching := c.xaBranchXid != nil && c.xaBranchXid.String() == xid.String()
	active := matching && c.xaActive
	recoverable := prepared || (matching && c.preparedForPhaseTwo)
	c.keeperMu.Unlock()
	if active {
		return c.Rollback(ctx)
	}
	if !recoverable {
		return fmt.Errorf("should NOT rollback on an inactive session")
	}
	status, err := c.res.executePhaseTwo(ctx, xid, xa.PhaseTwoRollback)
	if status == branch.BranchStatusPhasetwoRollbacked {
		return nil
	}
	if status == branch.BranchStatusPhasetwoCommitted {
		return fmt.Errorf("XA branch %s already committed", xid.String())
	}
	return err
}

func (c *XAConn) commitRegisteredBranch(ctx context.Context, xid XAXid) error {
	c.keeperMu.Lock()
	active := c.xaBranchXid != nil && c.xaBranchXid.String() == xid.String() && c.xaActive
	c.keeperMu.Unlock()
	if !active {
		return fmt.Errorf("should NOT commit on an inactive session")
	}
	return c.Commit(ctx)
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
	xid := c.xaBranchXid
	if err := c.end(ctx, xa.TMSuccess); err != nil {
		return c.commitErrorHandle(ctx, err)
	}
	if err := c.checkTimeout(time.Now()); err != nil {
		return c.commitErrorHandle(ctx, err)
	}
	c.configureConnectionHold(ctx)
	c.prepareAttempted = true
	err := c.xaResource.XAPrepare(ctx, xid.String())
	if errors.Is(err, xa.ErrXAReadOnly) {
		c.finishCompletedTargetTx(true)
		c.releaseIfNecessary()
		c.cleanXABranchContext()
		c.autoCommit = true
		c.res.publishBranch(xid, false, branch.BranchStatusPhasetwoCommitted)
		return nil
	}
	if err != nil {
		return c.commitErrorHandle(ctx, err)
	}
	c.keeperMu.Lock()
	c.prepareTime = time.Now()
	c.preparedForPhaseTwo = true
	c.xaActive = false
	c.keeperMu.Unlock()
	c.keepIfNecessary()
	c.keeperMu.Lock()
	if !c.isConnKept {
		c.cleanXABranchContextLocked()
		c.tx = nil
		c.autoCommit = true
		c.txCtx = types.NewTxCtx()
	}
	c.keeperMu.Unlock()
	c.res.publishBranch(xid, false, branch.BranchStatusUnknown)
	return nil
}

func (c *XAConn) commitErrorHandle(ctx context.Context, cause error) error {
	xid := c.xaBranchXid
	if status, rollbackErr := c.rollbackPhaseOne(ctx, xid); rollbackErr != nil {
		c.finishFailedPhaseOne(xid, status)
		return errors.Join(cause, fmt.Errorf("failed to rollback XA branch after commit failure: %w", rollbackErr))
	}
	c.res.publishBranch(xid, false, branch.BranchStatusPhasetwoRollbacked)
	c.cleanXABranchContext()
	c.autoCommit = true
	return cause
}

func (c *XAConn) rollbackPhaseOne(ctx context.Context, xid XAXid) (branch.BranchStatus, error) {
	status, err := c.runPhaseTwo(ctx, xid, false, xa.PhaseTwoRollback, nil)
	if status == branch.BranchStatusPhasetwoRollbacked {
		return status, nil
	}
	return status, err
}

func (c *XAConn) finishFailedPhaseOne(xid XAXid, status branch.BranchStatus) {
	if isXATerminal(status) {
		c.res.publishBranch(xid, false, status)
		c.cleanXABranchContext()
		c.autoCommit = true
		return
	}
	c.failPhaseOne(xid, c.prepareAttempted)
}

func (c *XAConn) failPhaseOne(xid XAXid, mayBePrepared bool) {
	c.keeperMu.Lock()
	c.xaActive = false
	if mayBePrepared && !c.physicalClosed && c.Conn.IsValid() {
		c.preparedForPhaseTwo = true
		c.prepareTime = time.Now()
		c.shouldBeHeld = true
		_ = c.res.Hold(xid.String(), c)
		c.isConnKept = true
		c.keeperMu.Unlock()
	} else {
		c.invalidate()
		_ = c.closeForceLocked()
		c.keeperMu.Unlock()
	}
	c.res.publishBranch(xid, true, branch.BranchStatusUnknown)
}

func (c *XAConn) ShouldBeHeld() bool {
	return c.shouldBeHeld || c.Conn == nil || c.res == nil || c.xaDBType() == types.DBTypeUnknown
}

func (c *XAConn) phaseTwoTimeoutSnapshot() (prepared bool, holdUntilPhaseTwo bool, preparedAt time.Time) {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()
	return c.preparedForPhaseTwo, c.ShouldBeHeld(), c.prepareTime
}

// checkTimeout only reports expiration. Commit routes the error through
// commitErrorHandle, which rolls the branch back once and preserves this cause.
func (c *XAConn) checkTimeout(now time.Time) error {
	if now.Sub(c.branchRegisterTime) > xaConnTimeout {
		return fmt.Errorf("XA branch timeout error xid:%s", c.txCtx.XID)
	}
	return nil
}

func (c *XAConn) Close() error {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()

	c.rollBacked = false
	if c.isConnKept {
		c.poolDiscarded = true
		return nil
	}
	if c.phaseTwoDone != nil {
		c.closeAfterPhaseTwo = true
		return nil
	}
	c.cleanXABranchContextLocked()
	return c.closePhysicalLocked()
}

func (c *XAConn) CloseForce() error {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()

	if c.phaseTwoDone != nil {
		c.closeAfterPhaseTwo = true
		return nil
	}
	return c.closeForceLocked()
}

func (c *XAConn) closeForceLocked() error {
	err := c.closePhysicalLocked()
	c.rollBacked = false
	c.releaseIfNecessaryLocked()
	c.cleanXABranchContextLocked()
	return err
}

func (c *XAConn) XaCommit(ctx context.Context, xaXid XAXid) error {
	return c.xaCommit(ctx, xaXid, nil)
}

func (c *XAConn) xaCommit(ctx context.Context, xaXid XAXid, beforeRelease func()) error {
	_, err := c.runPhaseTwo(ctx, xaXid, false, xa.PhaseTwoCommit, beforeRelease)
	return err
}

func (c *XAConn) XaRollbackByBranchId(ctx context.Context, xaXid XAXid) error {
	return c.XaRollback(ctx, xaXid)
}

func (c *XAConn) XaRollback(ctx context.Context, xaXid XAXid) error {
	return c.xaRollback(ctx, xaXid, nil)
}

func (c *XAConn) xaRollback(ctx context.Context, xaXid XAXid, beforeRelease func()) error {
	_, err := c.runPhaseTwo(ctx, xaXid, false, xa.PhaseTwoRollback, beforeRelease)
	return err
}

// runPhaseTwo executes one XA COMMIT/ROLLBACK on the physical connection.
//
// keeperMu only guards state transitions; the database call runs outside the
// lock so keeper maintenance (CloseForce, Close, ResetSession, isKept) never
// waits on network I/O. Phase-two operations on the same connection are still
// serialized through phaseTwoDone: a later caller waits for the in-flight one
// (or for its own ctx), and when checkTerminal is set it then observes the
// terminal status published by the earlier caller instead of reissuing the
// operation against the resource.
func (c *XAConn) runPhaseTwo(
	ctx context.Context,
	xaXid XAXid,
	checkTerminal bool,
	operation xa.PhaseTwoOperation,
	beforeRelease func(),
) (branch.BranchStatus, error) {
	c.keeperMu.Lock()
	for c.phaseTwoDone != nil {
		inFlight := c.phaseTwoDone
		c.keeperMu.Unlock()
		select {
		case <-inFlight:
		case <-ctx.Done():
			return branch.BranchStatusUnknown, ctx.Err()
		}
		c.keeperMu.Lock()
	}

	if checkTerminal {
		if status, err := branchStatus(xaXid.String()); err == nil {
			switch status {
			case branch.BranchStatusPhasetwoCommitted, branch.BranchStatusPhasetwoRollbacked:
				c.keeperMu.Unlock()
				return status, nil
			}
		}
		if c.xaBranchXid == nil || c.xaBranchXid.String() != xaXid.String() || (!c.phaseTwoOnly && !c.isConnKept) {
			c.keeperMu.Unlock()
			return branch.BranchStatusUnknown, driver.ErrBadConn
		}
	}

	if c.physicalClosed || (c.Conn != nil && !c.Conn.IsValid()) {
		if !c.physicalClosed {
			_ = c.closeForceLocked()
		}
		c.keeperMu.Unlock()
		return branch.BranchStatusUnknown, driver.ErrBadConn
	}
	resource := c.xaResource
	if resource == nil {
		c.keeperMu.Unlock()
		return branch.BranchStatusUnknown, errXABranchBusy
	}
	classifier := c.xaErrorClassifier
	done := make(chan struct{})
	c.phaseTwoDone = done
	c.keeperMu.Unlock()

	succeeded := false
	status := branch.BranchStatus(branch.BranchStatusUnknown)
	classification := xa.PhaseTwoRetryable
	dead := false
	defer func() {
		if succeeded || isXATerminal(status) {
			commit := operation == xa.PhaseTwoCommit
			if isXATerminal(status) {
				commit = status == branch.BranchStatusPhasetwoCommitted
			}
			c.finishCompletedTargetTx(commit)
		}
		c.keeperMu.Lock()
		defer c.keeperMu.Unlock()
		if checkTerminal && (succeeded || isXATerminal(status)) {
			c.needsSessionCleanup = true
		}
		if succeeded {
			if beforeRelease != nil {
				beforeRelease()
			}
			c.completePhaseTwoLocked()
		} else if status == branch.BranchStatusPhasetwoCommitted || status == branch.BranchStatusPhasetwoRollbacked {
			setBranchStatus(xaXid.String(), status)
			c.completePhaseTwoLocked()
		}
		if c.closeAfterPhaseTwo || dead || classification == xa.PhaseTwoUnretryable {
			c.closeAfterPhaseTwo = false
			if err := c.closeForceLocked(); err != nil {
				log.Errorf("close XA connection deferred during phase two: %v", err)
			}
		}
		for len(c.pendingStmtCloses) > 0 {
			stmts := c.pendingStmtCloses
			c.pendingStmtCloses = nil
			closed := c.physicalClosed
			c.keeperMu.Unlock()
			if !closed {
				for _, stmt := range stmts {
					_ = stmt.Close()
				}
			}
			c.keeperMu.Lock()
		}
		c.phaseTwoDone = nil
		close(done)
	}()

	var err error
	if operation == xa.PhaseTwoCommit {
		err = resource.Commit(ctx, xaXid.String(), false)
	} else {
		err = resource.Rollback(ctx, xaXid.String())
	}
	succeeded = err == nil
	dead = errors.Is(err, driver.ErrBadConn) || (c.Conn != nil && !c.Conn.IsValid())
	if err != nil && classifier != nil {
		classification = classifyXAError(classifier, operation, err)
		switch classification {
		case xa.PhaseTwoAlreadyCommitted:
			status = branch.BranchStatusPhasetwoCommitted
		case xa.PhaseTwoAlreadyRolledBack:
			status = branch.BranchStatusPhasetwoRollbacked
		case xa.PhaseTwoUnretryable:
			status = branch.BranchStatusPhasetwoCommitFailedUnretryable
			if operation == xa.PhaseTwoRollback {
				status = branch.BranchStatusPhasetwoRollbackFailedUnretryable
			}
		}
	}
	return status, err
}

func classifyXAError(classifier xa.XAErrorClassifier, operation xa.PhaseTwoOperation, err error) xa.PhaseTwoErrorClassification {
	if c, ok := classifier.(xa.XAPhaseTwoErrorClassifier); ok {
		return c.ClassifyPhaseTwoError(operation, err)
	}
	if c, ok := classifier.(xa.XARollbackErrorClassifier); ok && c.IsAlreadyRollbacked(err) {
		return xa.PhaseTwoAlreadyRolledBack
	}
	if c, ok := classifier.(xa.XACommitErrorClassifier); ok && c.IsAlreadyCommitted(err) {
		return xa.PhaseTwoAlreadyCommitted
	}
	return xa.PhaseTwoRetryable
}

func (c *XAConn) completePhaseTwoLocked() {
	c.releaseIfNecessaryLocked()
	c.preparedForPhaseTwo = false
	c.xaActive = false
	if c.poolDiscarded {
		if err := c.closePhysicalLocked(); err != nil {
			log.Errorf("close discarded XA connection after phase two: %v", err)
		}
	}
}

func (c *XAConn) closePhysicalLocked() error {
	if c.physicalClosed {
		return nil
	}
	c.physicalClosed = true
	releaseSlot := c.releaseRecoverySlot
	c.releaseRecoverySlot = nil
	if releaseSlot != nil {
		defer releaseSlot()
	}
	if c.Conn == nil {
		return nil
	}
	c.invalidate()
	c.keeperMu.Unlock()
	err := c.targetConn.Close()
	c.keeperMu.Lock()
	return err
}

func (c *XAConn) checkBusinessUse(begin bool) error {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()
	if c.physicalClosed || (c.Conn != nil && c.invalid.Load()) {
		return driver.ErrBadConn
	}
	if c.preparedForPhaseTwo || c.isConnKept || c.phaseTwoDone != nil || c.phaseOneStarting || (begin && c.xaActive) {
		return errXABranchBusy
	}
	if c.needsSessionCleanup {
		c.autoCommit = true
		c.txCtx = types.NewTxCtx()
		c.tx = nil
		c.needsSessionCleanup = false
	}
	return nil
}

func (c *XAConn) beforeBusinessSQL(query string) error {
	if err := c.checkBusinessUse(false); err != nil {
		return err
	}
	fields := strings.Fields(strings.ToUpper(strings.TrimSpace(query)))
	safe := len(fields) > 0 && !strings.ContainsAny(query, ";#") && !strings.Contains(query, "/*") && !strings.Contains(query, "--")
	if safe {
		switch fields[0] {
		case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE":
		default:
			safe = false
		}
	}
	if !safe {
		c.keeperMu.Lock()
		c.detachOnPrepareKnown = false
		c.keeperMu.Unlock()
	}
	return nil
}

func isNativeMySQLConn(conn driver.Conn) bool {
	t := reflect.TypeOf(conn)
	return t != nil && t.Kind() == reflect.Ptr && t.Elem().PkgPath() == "github.com/go-sql-driver/mysql"
}

func (c *XAConn) IsValid() bool {
	c.keeperMu.Lock()
	defer c.keeperMu.Unlock()
	if c.physicalClosed || c.invalid.Load() {
		return false
	}
	if c.phaseTwoDone != nil || c.isConnKept {
		return true
	}
	return c.Conn.IsValid()
}

func (c *XAConn) finishTargetTx(commit bool) error {
	if c.xaDBType() != types.DBTypeOracle || c.tx == nil {
		return nil
	}
	tx, ok := c.tx.(*Tx)
	if !ok || tx.target == nil {
		return nil
	}
	c.tx = nil
	c.keeperMu.Lock()
	c.needsSessionCleanup = true
	c.keeperMu.Unlock()
	if commit {
		return tx.target.Commit()
	}
	return tx.target.Rollback()
}

func (c *XAConn) finishCompletedTargetTx(commit bool) {
	if err := c.finishTargetTx(commit); err != nil {
		c.invalidate()
		log.Errorf("finish target transaction after XA completion: %v", err)
	}
}

func (c *XAConn) xaDBType() types.DBType {
	if c.Conn == nil {
		return types.DBTypeUnknown
	}
	if c.dbType != 0 && c.dbType != types.DBTypeUnknown {
		return c.dbType
	}
	if c.res != nil {
		return c.res.GetDbType()
	}
	return types.DBTypeUnknown
}

func (c *XAConn) closeStatement(stmt driver.Stmt) error {
	c.keeperMu.Lock()
	if c.physicalClosed {
		c.keeperMu.Unlock()
		return nil
	}
	if c.preparedForPhaseTwo || c.phaseTwoDone != nil {
		c.pendingStmtCloses = append(c.pendingStmtCloses, stmt)
		c.keeperMu.Unlock()
		return nil
	}
	c.keeperMu.Unlock()
	return stmt.Close()
}
