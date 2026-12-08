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
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-sql-driver/mysql"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/util"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/xa"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

type dbOption func(db *DBResource)

func withDsn(dsn string) dbOption {
	return func(db *DBResource) {
		db.dsn = dsn
	}
}

func withResourceID(id string) dbOption {
	return func(db *DBResource) {
		db.resourceID = id
	}
}

func withTableMetaCache(c datasource.TableMetaCache) dbOption {
	return func(db *DBResource) {
		db.metaCache = c
	}
}

func withDBType(dt types.DBType) dbOption {
	return func(db *DBResource) {
		db.dbType = dt
	}
}

func withBranchType(dt branch.BranchType) dbOption {
	return func(db *DBResource) {
		db.branchType = dt
	}
}

func withTarget(source *sql.DB) dbOption {
	return func(db *DBResource) {
		db.db = source
	}
}

func withConnector(ci driver.Connector) dbOption {
	return func(db *DBResource) {
		db.connector = ci
	}
}

func withDBName(dbName string) dbOption {
	return func(db *DBResource) {
		db.dbName = dbName
	}
}

func withConf(conf *XAConnConf) dbOption {
	return func(db *DBResource) {
		db.xaConnConf = conf
	}
}

func newResource(opts ...dbOption) (*DBResource, error) {
	db := new(DBResource)

	for i := range opts {
		opts[i](db)
	}

	db.init()
	return db, nil
}

// DBResource proxy sql.DB, enchance database/sql.DB to add distribute transaction ability
type DBResource struct {
	xaConnConf *XAConnConf
	// only use by mysql
	dbVersion  string
	dsn        string
	resourceID string
	db         *sql.DB
	connector  driver.Connector
	dbName     string
	dbType     types.DBType
	undoLogMgr undo.UndoLogManager
	branchType branch.BranchType

	// for xa
	metaCache              datasource.TableMetaCache
	keepInKeeper           bool
	shouldBeHeld           bool
	probeXADetachOnPrepare bool
	keeper                 sync.Map // xaBranchID -> *XAConn
	branchMu               sync.Mutex
	branches               map[string]*xaBranchState
	pendingRegistrations   map[string]int
	recoverySlots          chan struct{}
	compensationSlots      chan struct{}
	detachUnsupported      atomic.Bool
}

func (db *DBResource) GetResourceGroupId() string {
	panic("implement me")
}

func (db *DBResource) init() {
	if db.dbType == types.DBTypeOracle {
		db.shouldBeHeld = true
		return
	}
	if db.dbType != types.DBTypeMySQL && db.dbType != types.DBTypeMARIADB {
		return
	}
	if db.branchType == branch.BranchTypeXA {
		db.shouldBeHeld = true
	}

	ctx := context.Background()
	conn, err := db.connector.Connect(ctx)
	if err != nil {
		log.Errorf("connect: %v", err)
		return
	}
	defer conn.Close()
	version, err := selectDBVersion(ctx, conn)
	if err != nil {
		log.Errorf("select db version: %v", err)
	}
	db.SetDbVersion(version)
	if db.branchType == branch.BranchTypeXA {
		if err := db.checkDbVersion(ctx, conn); err != nil {
			log.Errorf("check db version and XA capabilities: %v", err)
		}
	}
}

func (db *DBResource) GetResourceId() string {
	return db.resourceID
}

func (db *DBResource) GetBranchType() branch.BranchType {
	return db.branchType
}

func (db *DBResource) GetDB() *sql.DB {
	return db.db
}

func (db *DBResource) GetDBName() string {
	return db.dbName
}

func (db *DBResource) GetDbType() types.DBType {
	return db.dbType
}

func (db *DBResource) SetDbType(dbType types.DBType) {
	db.dbType = dbType
}

func (db *DBResource) SetDbVersion(v string) {
	db.dbVersion = v
}

func (db *DBResource) GetDbVersion() string {
	return db.dbVersion
}

func (db *DBResource) IsShouldBeHeld() bool {
	return db.shouldBeHeld
}

// Hold the xa connection.
func (db *DBResource) Hold(xaBranchID string, v interface{}) error {
	_, exist := db.keeper.Load(xaBranchID)
	if !exist {
		db.keeper.Store(xaBranchID, v)
		return nil
	}
	return nil
}

func (db *DBResource) Release(xaBranchID string) {
	db.keeper.Delete(xaBranchID)
}

func (db *DBResource) Lookup(xaBranchID string) (interface{}, bool) {
	return db.keeper.Load(xaBranchID)
}

func (db *DBResource) GetKeeper() *sync.Map {
	return &db.keeper
}

func (db *DBResource) ConnectionForXA(ctx context.Context, xaXid XAXid) (*XAConn, error) {
	xaBranchXid := xaXid.String()
	db.branchMu.Lock()
	state := db.branches[xaBranchXid]
	busy := (state != nil && !state.ready) || (state == nil && db.pendingRegistrations[xaXid.GetGlobalXid()] > 0)
	db.branchMu.Unlock()
	if busy {
		return nil, errXABranchBusy
	}
	tmpConn, ok := db.Lookup(xaBranchXid)
	if ok && tmpConn != nil {
		connectionProxyXa, isConnectionProxyXa := tmpConn.(*XAConn)
		if !isConnectionProxyXa {
			return nil, fmt.Errorf("get connection proxy xa from cache error, xid:%s", xaXid.String())
		}
		return connectionProxyXa, nil
	}

	if db.connector == nil {
		return nil, fmt.Errorf("XA resource %s has no recovery connector", db.resourceID)
	}
	db.branchMu.Lock()
	if db.recoverySlots == nil {
		db.recoverySlots = make(chan struct{}, 8)
	}
	slots := db.recoverySlots
	db.branchMu.Unlock()
	select {
	case slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	newDriverConn, err := db.connector.Connect(ctx)
	if err != nil {
		<-slots
		return nil, fmt.Errorf("get xa new connection failure, xid:%s, err:%v", xaXid.String(), err)
	}
	xaResource, err := xa.CreateXAResource(newDriverConn, db.dbType)
	if err != nil {
		_ = newDriverConn.Close()
		<-slots
		return nil, fmt.Errorf("create xa resoruce err:%w", err)
	}
	xaConn := &XAConn{
		Conn: &Conn{
			targetConn: newDriverConn,
			res:        db,
		},
		xaBranchXid:         XaIdBuild(xaXid.GetGlobalXid(), xaXid.GetBranchId()),
		xaResource:          xaResource,
		xaErrorClassifier:   xa.CreateErrorClassifier(db.dbType),
		phaseTwoOnly:        true,
		releaseRecoverySlot: func() { <-slots },
	}
	return xaConn, nil
}

func (db *DBResource) checkDbVersion(ctx context.Context, conn driver.Conn) error {
	switch db.dbType {
	case types.DBTypeMySQL:
		db.keepInKeeper = true
		// Conservatively keep the owner unless both the version and the effective
		// session variable prove that cross-connection phase two is supported.
		db.shouldBeHeld = true

		currentVersion, err := util.ConvertDbVersion(db.dbVersion)
		if err != nil {
			return fmt.Errorf("new connection xa proxy convert db version:%s err:%v", db.GetDbVersion(), err)
		}

		shouldKeptVersion, err := util.ConvertDbVersion("8.0.29")
		if err != nil {
			return fmt.Errorf("new connection xa proxy convert db version 8.0.29 err:%v", err)
		}

		if currentVersion >= shouldKeptVersion {
			db.probeXADetachOnPrepare = true
			detachOnPrepare, err := selectMySQLXADetachOnPrepare(ctx, conn)
			if err != nil {
				db.cacheUnsupportedDetach(err)
				return err
			}
			db.shouldBeHeld = !detachOnPrepare
		}
	case types.DBTypeMARIADB:
		db.detachUnsupported.Store(true)
		db.keepInKeeper = true
		db.shouldBeHeld = true
	}
	return nil
}

func (db *DBResource) cacheUnsupportedDetach(err error) bool {
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1193 {
		db.detachUnsupported.Store(true)
		return true
	}
	return false
}

func selectMySQLXADetachOnPrepare(ctx context.Context, conn driver.Conn) (bool, error) {
	var (
		rows driver.Rows
		err  error
	)

	queryerCtx, ok := conn.(driver.QueryerContext)
	var queryer driver.Queryer
	if !ok {
		queryer, ok = conn.(driver.Queryer)
	}
	if !ok {
		return false, fmt.Errorf("target conn should implement driver.QueryerContext or driver.Queryer")
	}

	rows, err = util.CtxDriverQuery(ctx, queryerCtx, queryer, "SELECT @@session.xa_detach_on_prepare", nil)
	if err != nil {
		return false, fmt.Errorf("query xa_detach_on_prepare: %w", err)
	}
	defer rows.Close()

	dest := make([]driver.Value, 1)
	if err = rows.Next(dest); err != nil {
		if err == io.EOF {
			return false, fmt.Errorf("query xa_detach_on_prepare returned no rows")
		}
		return false, fmt.Errorf("read xa_detach_on_prepare: %w", err)
	}

	var value string
	switch typed := dest[0].(type) {
	case int64:
		if typed == 0 {
			return false, nil
		}
		if typed == 1 {
			return true, nil
		}
		return false, fmt.Errorf("unexpected xa_detach_on_prepare value: %d", typed)
	case []byte:
		value = string(typed)
	case string:
		value = typed
	default:
		return false, fmt.Errorf("unexpected xa_detach_on_prepare type: %T", dest[0])
	}

	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "on", "true":
		return true, nil
	case "0", "off", "false":
		return false, nil
	default:
		return false, fmt.Errorf("unexpected xa_detach_on_prepare value: %q", value)
	}
}

var errXABranchBusy = errors.New("XA branch is still owned by phase one or awaiting phase two")

type xaBranchState struct {
	xid              XAXid
	ready            bool
	rollbackRequired bool
	compensating     bool
	terminal         branch.BranchStatus
	done             chan struct{}
	refs             int
}

func (db *DBResource) beginRegistration(globalXID string) {
	db.branchMu.Lock()
	defer db.branchMu.Unlock()
	if db.pendingRegistrations == nil {
		db.pendingRegistrations = make(map[string]int)
	}
	db.pendingRegistrations[globalXID]++
}

func (db *DBResource) finishRegistration(globalXID string, xid XAXid) {
	db.branchMu.Lock()
	defer db.branchMu.Unlock()
	db.pendingRegistrations[globalXID]--
	if db.pendingRegistrations[globalXID] <= 0 {
		delete(db.pendingRegistrations, globalXID)
	}
	if xid != nil {
		if db.branches == nil {
			db.branches = make(map[string]*xaBranchState)
		}
		db.branches[xid.String()] = &xaBranchState{xid: xid}
	}
}

func (db *DBResource) publishBranch(xid XAXid, rollback bool, terminal branch.BranchStatus) {
	if xid == nil {
		return
	}
	db.branchMu.Lock()
	defer db.branchMu.Unlock()
	if s := db.branches[xid.String()]; s != nil {
		s.ready = true
		s.rollbackRequired = rollback
		s.terminal = terminal
		if isXATerminal(terminal) && s.refs == 0 {
			delete(db.branches, xid.String())
		}
	}
	if isXATerminal(terminal) {
		setBranchStatus(xid.String(), terminal)
	}
}

func isXATerminal(status branch.BranchStatus) bool {
	return status == branch.BranchStatusPhasetwoCommitted || status == branch.BranchStatusPhasetwoRollbacked
}

func (db *DBResource) acquireBranch(ctx context.Context, xid XAXid) (*xaBranchState, func(), error) {
	db.branchMu.Lock()
	s := db.branches[xid.String()]
	if s == nil {
		if db.pendingRegistrations[xid.GetGlobalXid()] > 0 {
			db.branchMu.Unlock()
			return nil, nil, errXABranchBusy
		}
		if db.branches == nil {
			db.branches = make(map[string]*xaBranchState)
		}
		s = &xaBranchState{xid: xid, ready: true}
		db.branches[xid.String()] = s
	}
	if !s.ready {
		db.branchMu.Unlock()
		return nil, nil, errXABranchBusy
	}
	s.refs++
	for s.done != nil {
		done := s.done
		db.branchMu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			db.branchMu.Lock()
			s.refs--
			if s.refs == 0 && isXATerminal(s.terminal) {
				delete(db.branches, xid.String())
			}
			db.branchMu.Unlock()
			return nil, nil, ctx.Err()
		}
		db.branchMu.Lock()
	}
	s.done = make(chan struct{})
	db.branchMu.Unlock()
	var once sync.Once
	return s, func() {
		once.Do(func() {
			db.branchMu.Lock()
			defer db.branchMu.Unlock()
			close(s.done)
			s.done = nil
			s.refs--
			if s.refs == 0 && isXATerminal(s.terminal) {
				delete(db.branches, xid.String())
			}
		})
	}, nil
}

func (db *DBResource) executePhaseTwo(ctx context.Context, xid XAXid, operation xa.PhaseTwoOperation) (branch.BranchStatus, error) {
	s, release, err := db.acquireBranch(ctx, xid)
	if err != nil {
		return branch.BranchStatusUnknown, err
	}
	defer release()
	db.branchMu.Lock()
	status, rollbackRequired := s.terminal, s.rollbackRequired
	db.branchMu.Unlock()
	if !isXATerminal(status) {
		status, _ = branchStatus(xid.String())
	}
	if isXATerminal(status) {
		db.publishBranch(xid, false, status)
		return status, nil
	}
	if rollbackRequired && operation == xa.PhaseTwoCommit {
		return branch.BranchStatusUnknown, fmt.Errorf("XA branch %s requires rollback after phase-one failure", xid.String())
	}
	conn, err := db.ConnectionForXA(ctx, xid)
	if err != nil {
		return branch.BranchStatusUnknown, err
	}
	if conn.phaseTwoOnly {
		defer conn.Close()
	}
	terminal := branch.BranchStatus(branch.BranchStatusPhasetwoCommitted)
	if operation == xa.PhaseTwoRollback {
		terminal = branch.BranchStatusPhasetwoRollbacked
	}
	status, err = conn.runPhaseTwo(ctx, xid, true, operation, func() {
		setBranchStatus(xid.String(), terminal)
	})
	if err == nil && !isXATerminal(status) {
		status = terminal
	}
	if isXATerminal(status) {
		db.publishBranch(xid, false, status)
	}
	return status, err
}

func (db *DBResource) scheduleCompensations() {
	db.branchMu.Lock()
	if db.compensationSlots == nil {
		db.compensationSlots = make(chan struct{}, 2)
	}
	for _, s := range db.branches {
		if !s.ready || !s.rollbackRequired || s.compensating || s.done != nil {
			continue
		}
		select {
		case db.compensationSlots <- struct{}{}:
			s.compensating = true
			go db.compensateBranch(s)
		default:
			db.branchMu.Unlock()
			return
		}
	}
	db.branchMu.Unlock()
}

func (db *DBResource) compensateBranch(s *xaBranchState) {
	defer func() {
		db.branchMu.Lock()
		s.compensating = false
		db.branchMu.Unlock()
		<-db.compensationSlots
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := db.executePhaseTwo(ctx, s.xid, xa.PhaseTwoRollback)
	if err != nil && !isXATerminal(status) {
		log.Errorf("XA compensation remains pending for %s: %v", s.xid.String(), err)
	}
}
