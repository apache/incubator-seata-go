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
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluele/gcache"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/xa"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/rm"
	"seata.apache.org/seata-go/v2/pkg/tm"
)

type oracleXAIntegrationManager struct {
	resources sync.Map
	nextID    int64
	lastID    int64
	reports   []rm.BranchReportParam
}

func (m *oracleXAIntegrationManager) BranchCommit(context.Context, rm.BranchResource) (branch.BranchStatus, error) {
	return branch.BranchStatusPhasetwoCommitted, nil
}

func (m *oracleXAIntegrationManager) BranchRollback(context.Context, rm.BranchResource) (branch.BranchStatus, error) {
	return branch.BranchStatusPhasetwoRollbacked, nil
}

func (m *oracleXAIntegrationManager) BranchRegister(_ context.Context, _ rm.BranchRegisterParam) (int64, error) {
	id := atomic.AddInt64(&m.nextID, 1)
	m.lastID = id
	return id, nil
}

func (m *oracleXAIntegrationManager) BranchReport(_ context.Context, param rm.BranchReportParam) error {
	m.reports = append(m.reports, param)
	return nil
}

func (m *oracleXAIntegrationManager) LockQuery(context.Context, rm.LockQueryParam) (bool, error) {
	return true, nil
}

func (m *oracleXAIntegrationManager) RegisterResource(resource rm.Resource) error {
	m.resources.Store(resource.GetResourceId(), resource)
	return nil
}

func (m *oracleXAIntegrationManager) UnregisterResource(rm.Resource) error {
	return nil
}

func (m *oracleXAIntegrationManager) GetCachedResources() *sync.Map {
	return &m.resources
}

func (m *oracleXAIntegrationManager) GetBranchType() branch.BranchType {
	return branch.BranchTypeXA
}

func setupOracleXAIntegrationState(t *testing.T, manager rm.ResourceManager) {
	t.Helper()

	prevBranchStatusCache := branchStatusCache
	prevXAConnTimeout := xaConnTimeout

	branchStatusCache = gcache.New(1024).LRU().Expiration(time.Minute * 10).Build()
	xaConnTimeout = time.Hour
	registerResourceManagerForTest(t, manager)

	t.Cleanup(func() {
		branchStatusCache = prevBranchStatusCache
		xaConnTimeout = prevXAConnTimeout
	})
}

func TestSetupOracleXAIntegrationStateRestoresGlobals(t *testing.T) {
	prevBranchStatusCache := gcache.New(1024).LRU().Expiration(time.Minute * 10).Build()
	prevXAConnTimeout := 2 * time.Second
	prevManager := &oracleXAIntegrationManager{}
	branchStatusCache = prevBranchStatusCache
	xaConnTimeout = prevXAConnTimeout
	registerResourceManagerForTest(t, prevManager)

	t.Run("setup", func(t *testing.T) {
		manager := &oracleXAIntegrationManager{}
		setupOracleXAIntegrationState(t, manager)

		require.False(t, prevBranchStatusCache == branchStatusCache)
		require.Equal(t, time.Hour, xaConnTimeout)
		require.Same(t, manager, rm.GetRmCacheInstance().GetResourceManager(branch.BranchTypeXA))
	})

	require.True(t, prevBranchStatusCache == branchStatusCache)
	require.Equal(t, prevXAConnTimeout, xaConnTimeout)
	require.Same(t, prevManager, rm.GetRmCacheInstance().GetResourceManager(branch.BranchTypeXA))
}

func TestOracleXAIntegration_SeataXAOracleFirstAndSecondPhase(t *testing.T) {
	dsn := os.Getenv("ORACLE_XA_DSN")
	if dsn == "" {
		t.Skip("set ORACLE_XA_DSN to run Oracle XA integration test")
	}

	ctx := context.Background()
	manager := &oracleXAIntegrationManager{}
	setupOracleXAIntegrationState(t, manager)

	directDB, err := sql.Open("oracle", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = directDB.Close()
	})
	require.NoError(t, directDB.PingContext(ctx))
	tableName := fmt.Sprintf("SXAPROBE_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		_, _ = directDB.ExecContext(context.Background(), "DROP TABLE "+tableName+" PURGE")
	})
	_, err = directDB.ExecContext(ctx, "CREATE TABLE "+tableName+" (id NUMBER PRIMARY KEY, val VARCHAR2(32))")
	require.NoError(t, err)

	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})
	require.NoError(t, db.PingContext(ctx))

	globalXID := fmt.Sprintf("oracle-framework-%d", time.Now().UnixNano()%1_000_000_000)
	globalCtx := tm.InitSeataContext(context.Background())
	tm.SetXID(globalCtx, globalXID)

	_, err = db.ExecContext(globalCtx, "INSERT INTO "+tableName+" (id, val) VALUES (10, 'prepared')")
	require.NoError(t, err)
	require.NotEmpty(t, manager.reports)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhaseoneDone), manager.reports[len(manager.reports)-1].Status)

	var count int
	require.NoError(t, directDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tableName+" WHERE id = 10").Scan(&count))
	require.Equal(t, 0, count)

	_, err = db.ExecContext(ctx, "INSERT INTO "+tableName+" (id, val) VALUES (20, 'autocommit')")
	require.NoError(t, err)
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 20 AND val = 'autocommit'").Scan(&count))
	require.Equal(t, 1, count)

	resourceID := parseResourceID(dsn, types.DBTypeOracle)
	resourceAny, ok := manager.resources.Load(resourceID)
	require.True(t, ok)
	resource := resourceAny.(*DBResource)
	require.False(t, resource.IsShouldBeHeld())

	xaID := XaIdBuild(globalXID, uint64(manager.lastID))
	_, held := resource.Lookup(xaID.String())
	require.False(t, held, "oracle prepared branch should not hold the phase-1 connection")

	// Close the phase-1 pool completely to prove phase-2 commits on a fresh session.
	require.NoError(t, db.Close())

	xaManager := &XAResourceManager{}
	xaManager.resourceCache.Store(resourceID, resource)
	status, err := xaManager.BranchCommit(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID.GetGlobalXid(),
		BranchId:   int64(xaID.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)

	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 10 AND val = 'prepared'").Scan(&count))
	require.Equal(t, 1, count)
}

func TestOracleXAIntegration_SeataXAOracleRollback(t *testing.T) {
	dsn := os.Getenv("ORACLE_XA_DSN")
	if dsn == "" {
		t.Skip("set ORACLE_XA_DSN to run Oracle XA integration test")
	}

	ctx := context.Background()
	manager := &oracleXAIntegrationManager{}
	setupOracleXAIntegrationState(t, manager)

	directDB, err := sql.Open("oracle", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = directDB.Close()
	})
	require.NoError(t, directDB.PingContext(ctx))
	tableName := fmt.Sprintf("SXARB_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		_, _ = directDB.ExecContext(context.Background(), "DROP TABLE "+tableName+" PURGE")
	})
	_, err = directDB.ExecContext(ctx, "CREATE TABLE "+tableName+" (id NUMBER PRIMARY KEY, val VARCHAR2(32))")
	require.NoError(t, err)

	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})
	require.NoError(t, db.PingContext(ctx))

	globalCtx := tm.InitSeataContext(context.Background())
	tm.SetXID(globalCtx, fmt.Sprintf("oracle-rollback-%d", time.Now().UnixNano()%1_000_000_000))

	tx, err := db.BeginTx(globalCtx, &sql.TxOptions{})
	require.NoError(t, err)
	_, err = tx.ExecContext(context.Background(), "INSERT INTO "+tableName+" (id, val) VALUES (10, 'rolled-back')")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())

	var count int
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 10").Scan(&count))
	require.Equal(t, 0, count)

	_, err = db.ExecContext(ctx, "INSERT INTO "+tableName+" (id, val) VALUES (20, 'autocommit')")
	require.NoError(t, err)
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 20 AND val = 'autocommit'").Scan(&count))
	require.Equal(t, 1, count)
}

func TestOracleXAIntegration_SeataXAOracleReadOnlySkipsSecondPhaseCommit(t *testing.T) {
	dsn := os.Getenv("ORACLE_XA_DSN")
	if dsn == "" {
		t.Skip("set ORACLE_XA_DSN to run Oracle XA integration test")
	}

	ctx := context.Background()
	manager := &oracleXAIntegrationManager{}
	setupOracleXAIntegrationState(t, manager)

	directDB, err := sql.Open("oracle", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = directDB.Close()
	})
	require.NoError(t, directDB.PingContext(ctx))
	tableName := fmt.Sprintf("SXARO_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		_, _ = directDB.ExecContext(context.Background(), "DROP TABLE "+tableName+" PURGE")
	})
	_, err = directDB.ExecContext(ctx, "CREATE TABLE "+tableName+" (id NUMBER PRIMARY KEY, val VARCHAR2(32))")
	require.NoError(t, err)

	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})
	require.NoError(t, db.PingContext(ctx))

	globalXID := fmt.Sprintf("oracle-readonly-%d", time.Now().UnixNano()%1_000_000_000)
	globalCtx := tm.InitSeataContext(context.Background())
	tm.SetXID(globalCtx, globalXID)

	var value int
	require.NoError(t, db.QueryRowContext(globalCtx, "SELECT 1 FROM DUAL").Scan(&value))
	require.Equal(t, 1, value)
	require.NotEmpty(t, manager.reports)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhaseoneDone), manager.reports[len(manager.reports)-1].Status)

	resourceID := parseResourceID(dsn, types.DBTypeOracle)
	resourceAny, ok := manager.resources.Load(resourceID)
	require.True(t, ok)
	resource := resourceAny.(*DBResource)
	xaID := XaIdBuild(globalXID, uint64(manager.lastID))

	xaManager := &XAResourceManager{}
	xaManager.resourceCache.Store(resourceID, resource)
	status, err := xaManager.BranchCommit(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID.GetGlobalXid(),
		BranchId:   int64(xaID.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)

	_, err = db.ExecContext(ctx, "INSERT INTO "+tableName+" (id, val) VALUES (10, 'autocommit')")
	require.NoError(t, err)
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 10 AND val = 'autocommit'").Scan(&value))
	require.Equal(t, 1, value)
}

func TestOracleXAIntegration_PhaseTwoRollbackOnFreshConnectionAfterOriginClosed(t *testing.T) {
	dsn := os.Getenv("ORACLE_XA_DSN")
	if dsn == "" {
		t.Skip("set ORACLE_XA_DSN to run Oracle XA integration test")
	}

	ctx := context.Background()
	manager := &oracleXAIntegrationManager{}
	setupOracleXAIntegrationState(t, manager)

	directDB, err := sql.Open("oracle", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = directDB.Close()
	})
	require.NoError(t, directDB.PingContext(ctx))
	tableName := fmt.Sprintf("SXAP2RB_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		_, _ = directDB.ExecContext(context.Background(), "DROP TABLE "+tableName+" PURGE")
	})
	_, err = directDB.ExecContext(ctx, "CREATE TABLE "+tableName+" (id NUMBER PRIMARY KEY, val VARCHAR2(32))")
	require.NoError(t, err)

	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})
	require.NoError(t, db.PingContext(ctx))

	globalXID := fmt.Sprintf("oracle-p2rb-%d", time.Now().UnixNano()%1_000_000_000)
	globalCtx := tm.InitSeataContext(context.Background())
	tm.SetXID(globalCtx, globalXID)

	_, err = db.ExecContext(globalCtx, "INSERT INTO "+tableName+" (id, val) VALUES (10, 'to-rollback')")
	require.NoError(t, err)
	branchID := uint64(manager.lastID)

	resourceID := parseResourceID(dsn, types.DBTypeOracle)
	resourceAny, ok := manager.resources.Load(resourceID)
	require.True(t, ok)
	resource := resourceAny.(*DBResource)
	xaID := XaIdBuild(globalXID, branchID)
	_, held := resource.Lookup(xaID.String())
	require.False(t, held)

	// Destroy the phase-1 pool so phase-2 rollback must execute on a brand-new Oracle session.
	require.NoError(t, db.Close())

	xaManager := &XAResourceManager{}
	xaManager.resourceCache.Store(resourceID, resource)
	status, err := xaManager.BranchRollback(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID.GetGlobalXid(),
		BranchId:   int64(xaID.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoRollbacked), status)

	var count int
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 10").Scan(&count))
	require.Equal(t, 0, count)

	// Confirm the row lock from the prepared insert was released by inserting the same PK.
	_, err = directDB.ExecContext(ctx, "INSERT INTO "+tableName+" (id, val) VALUES (10, 'reused-pk')")
	require.NoError(t, err)
}

func TestOracleXAIntegration_MultipleBranchesInSameGlobalTxAndDictionaryTracing(t *testing.T) {
	dsn := os.Getenv("ORACLE_XA_DSN")
	if dsn == "" {
		t.Skip("set ORACLE_XA_DSN to run Oracle XA integration test")
	}

	ctx := context.Background()
	manager := &oracleXAIntegrationManager{}
	setupOracleXAIntegrationState(t, manager)

	directDB, err := sql.Open("oracle", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = directDB.Close()
	})
	require.NoError(t, directDB.PingContext(ctx))
	tableName := fmt.Sprintf("SXAMULTI_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		_, _ = directDB.ExecContext(context.Background(), "DROP TABLE "+tableName+" PURGE")
	})
	_, err = directDB.ExecContext(ctx, "CREATE TABLE "+tableName+" (id NUMBER PRIMARY KEY, val VARCHAR2(32))")
	require.NoError(t, err)

	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})
	require.NoError(t, db.PingContext(ctx))

	globalXID := fmt.Sprintf("127.0.0.1:8091:%d", time.Now().UnixNano()%1_000_000_000)
	globalCtx := tm.InitSeataContext(context.Background())
	tm.SetXID(globalCtx, globalXID)

	// Two sequential autoCommit branches under the same global XID reuse the single pooled
	// connection and must not fail with ORA-02079 (tight-coupling conflict).
	_, err = db.ExecContext(globalCtx, "INSERT INTO "+tableName+" (id, val) VALUES (10, 'branch-commit')")
	require.NoError(t, err)
	branch1ID := uint64(manager.lastID)

	_, err = db.ExecContext(globalCtx, "INSERT INTO "+tableName+" (id, val) VALUES (20, 'branch-rollback')")
	require.NoError(t, err)
	branch2ID := uint64(manager.lastID)
	require.NotEqual(t, branch1ID, branch2ID)

	xaID1 := XaIdBuild(globalXID, branch1ID)
	xaID2 := XaIdBuild(globalXID, branch2ID)

	// Verify both prepared branches are traceable in DBA_PENDING_TRANSACTIONS and decode losslessly.
	for _, xaID := range []*XABranchXid{xaID1, xaID2} {
		oracleXID, err := xa.EncodeOracleXID(xaID.String())
		require.NoError(t, err)

		var formatID int
		var gtridHex, bqualHex string
		err = directDB.QueryRowContext(ctx,
			"SELECT FORMATID, RAWTOHEX(GLOBALID), RAWTOHEX(BRANCHID) FROM DBA_PENDING_TRANSACTIONS "+
				"WHERE FORMATID = :1 AND GLOBALID = HEXTORAW(:2) AND BRANCHID = HEXTORAW(:3)",
			oracleXID.FormatID, oracleXID.GtridHex(), oracleXID.BqualHex(),
		).Scan(&formatID, &gtridHex, &bqualHex)
		require.NoError(t, err)

		decoded, err := xa.DecodeOracleXIDHex(formatID, gtridHex, bqualHex)
		require.NoError(t, err)
		require.Equal(t, xaID.String(), decoded.BranchXID())
		require.Equal(t, xaID.GetGlobalXid(), decoded.GlobalXID())
		require.Equal(t, xaID.GetBranchId(), decoded.BranchID())
	}

	resourceID := parseResourceID(dsn, types.DBTypeOracle)
	resourceAny, ok := manager.resources.Load(resourceID)
	require.True(t, ok)
	resource := resourceAny.(*DBResource)

	// Close the phase-1 pool before running independent phase-2 outcomes on fresh connections.
	require.NoError(t, db.Close())

	xaManager := &XAResourceManager{}
	xaManager.resourceCache.Store(resourceID, resource)

	status, err := xaManager.BranchCommit(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID1.GetGlobalXid(),
		BranchId:   int64(xaID1.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)

	status, err = xaManager.BranchRollback(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID2.GetGlobalXid(),
		BranchId:   int64(xaID2.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoRollbacked), status)

	var count1, count2 int
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 10 AND val = 'branch-commit'").Scan(&count1))
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 20").Scan(&count2))
	require.Equal(t, 1, count1)
	require.Equal(t, 0, count2)
}

func TestOracleXAIntegration_FullFormIPv6XIDMultipleBranches(t *testing.T) {
	dsn := os.Getenv("ORACLE_XA_DSN")
	if dsn == "" {
		t.Skip("set ORACLE_XA_DSN to run Oracle XA integration test")
	}

	ctx := context.Background()
	manager := &oracleXAIntegrationManager{nextID: 8179390445094002689}
	setupOracleXAIntegrationState(t, manager)

	directDB, err := sql.Open("oracle", dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = directDB.Close()
	})
	require.NoError(t, directDB.PingContext(ctx))
	tableName := fmt.Sprintf("SXAIPV6_%d", time.Now().UnixNano()%1_000_000_000)
	t.Cleanup(func() {
		_, _ = directDB.ExecContext(context.Background(), "DROP TABLE "+tableName+" PURGE")
	})
	_, err = directDB.ExecContext(ctx, "CREATE TABLE "+tableName+" (id NUMBER PRIMARY KEY, val VARCHAR2(32))")
	require.NoError(t, err)

	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})
	require.NoError(t, db.PingContext(ctx))

	// 65-byte full-form IPv6 global XID + 19-digit branch ID (85-byte branch XID -> compact layout).
	globalXID := fmt.Sprintf("2000:0000:0000:0000:0001:2345:6789:abcd:65535:9223372036%09d",
		time.Now().UnixNano()%1_000_000_000)
	globalCtx := tm.InitSeataContext(context.Background())
	tm.SetXID(globalCtx, globalXID)

	_, err = db.ExecContext(globalCtx, "INSERT INTO "+tableName+" (id, val) VALUES (10, 'ipv6-commit')")
	require.NoError(t, err)
	branch1ID := uint64(manager.lastID)

	_, err = db.ExecContext(globalCtx, "INSERT INTO "+tableName+" (id, val) VALUES (20, 'ipv6-rollback')")
	require.NoError(t, err)
	branch2ID := uint64(manager.lastID)

	xaID1 := XaIdBuild(globalXID, branch1ID)
	xaID2 := XaIdBuild(globalXID, branch2ID)
	require.Greater(t, len(xaID1.String()), xa.OracleXAMaxGtridLen)

	for _, xaID := range []*XABranchXid{xaID1, xaID2} {
		oracleXID, err := xa.EncodeOracleXID(xaID.String())
		require.NoError(t, err)

		var formatID int
		var gtridHex, bqualHex string
		err = directDB.QueryRowContext(ctx,
			"SELECT FORMATID, RAWTOHEX(GLOBALID), RAWTOHEX(BRANCHID) FROM DBA_PENDING_TRANSACTIONS "+
				"WHERE FORMATID = :1 AND GLOBALID = HEXTORAW(:2) AND BRANCHID = HEXTORAW(:3)",
			oracleXID.FormatID, oracleXID.GtridHex(), oracleXID.BqualHex(),
		).Scan(&formatID, &gtridHex, &bqualHex)
		require.NoError(t, err)

		decoded, err := xa.DecodeOracleXIDHex(formatID, gtridHex, bqualHex)
		require.NoError(t, err)
		require.Equal(t, xaID.String(), decoded.BranchXID())
		require.Equal(t, xaID.GetGlobalXid(), decoded.GlobalXID())
		require.Equal(t, xaID.GetBranchId(), decoded.BranchID())
	}

	resourceID := parseResourceID(dsn, types.DBTypeOracle)
	resourceAny, ok := manager.resources.Load(resourceID)
	require.True(t, ok)
	resource := resourceAny.(*DBResource)

	require.NoError(t, db.Close())

	xaManager := &XAResourceManager{}
	xaManager.resourceCache.Store(resourceID, resource)

	status, err := xaManager.BranchCommit(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID1.GetGlobalXid(),
		BranchId:   int64(xaID1.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoCommitted), status)

	status, err = xaManager.BranchRollback(ctx, rm.BranchResource{
		ResourceId: resourceID,
		Xid:        xaID2.GetGlobalXid(),
		BranchId:   int64(xaID2.GetBranchId()),
	})
	require.NoError(t, err)
	require.Equal(t, branch.BranchStatus(branch.BranchStatusPhasetwoRollbacked), status)

	var count1, count2 int
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 10 AND val = 'ipv6-commit'").Scan(&count1))
	require.NoError(t, directDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM "+tableName+" WHERE id = 20").Scan(&count2))
	require.Equal(t, 1, count1)
	require.Equal(t, 0, count2)
}
