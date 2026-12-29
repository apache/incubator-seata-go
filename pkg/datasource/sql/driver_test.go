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
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/exec"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/mock"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/rm"
	"seata.apache.org/seata-go/v2/pkg/util/reflectx"
)

func initMockResourceManager(branchType branch.BranchType, ctrl *gomock.Controller) *mock.MockDataSourceManager {
	mockResourceMgr := mock.NewMockDataSourceManager(ctrl)
	mockResourceMgr.SetBranchType(branchType)
	mockResourceMgr.EXPECT().BranchRegister(gomock.Any(), gomock.Any()).AnyTimes().Return(int64(0), nil)
	rm.GetRmCacheInstance().RegisterResourceManager(mockResourceMgr)
	mockResourceMgr.EXPECT().RegisterResource(gomock.Any()).AnyTimes().Return(nil)

	return mockResourceMgr
}

func Test_seataATDriver_Open(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockMgr := initMockResourceManager(branch.BranchTypeAT, ctrl)
	_ = mockMgr

	db, err := sql.Open("seata-at-mysql", "root:seata_go@tcp(127.0.0.1:3306)/seata_go_test?multiStatements=true")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()

	_ = initMockAtConnector(t, ctrl, db, func(t *testing.T, ctrl *gomock.Controller) driver.Connector {
		connector := mock.NewMockTestDriverConnector(ctrl)
		connector.EXPECT().Connect(gomock.Any()).Return(nil, fmt.Errorf("connect error"))
		return connector
	})

	conn, err := db.Conn(context.Background())
	assert.NotNil(t, err)
	assert.Nil(t, conn)
}

func Test_seataATDriver_OpenConnector(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockMgr := initMockResourceManager(branch.BranchTypeAT, ctrl)
	_ = mockMgr

	db, err := sql.Open("seata-at-mysql", "root:seata_go@tcp(127.0.0.1:3306)/seata_go_test?multiStatements=true")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()

	v := reflect.ValueOf(db)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	field := v.FieldByName("connector")
	fieldVal := reflectx.GetUnexportedField(field)

	connector, ok := fieldVal.(*seataATConnector)
	require.True(t, ok, "need return seata at connector")
	assert.Equal(t, types.DBTypeMySQL, connector.res.dbType)
	require.NotNil(t, connector.res.atExecutorBuilder)
	require.NotNil(t, connector.res.undoLogMgr)
	assert.Equal(t, types.DBTypeMySQL, connector.res.undoLogMgr.DBType())
	assert.Equal(t, SeataATMySQLDriver, db.Driver().(*seataATDriver).name)
}

func Test_seataATPostgresDriver_OpenConnector(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockMgr := initMockResourceManager(branch.BranchTypeAT, ctrl)
	_ = mockMgr

	db, err := sql.Open(SeataATPostgresDriver, postgresTestDSN)
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()

	v := reflect.ValueOf(db)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	field := v.FieldByName("connector")
	fieldVal := reflectx.GetUnexportedField(field)

	connector, ok := fieldVal.(*seataATConnector)
	require.True(t, ok, "need return seata at connector")
	assert.Equal(t, types.DBTypePostgreSQL, connector.dbType)
	assert.Equal(t, "seata_go_test", connector.dbName)
	require.NotNil(t, connector.res.atExecutorBuilder)
	require.NotNil(t, connector.res.undoLogMgr)
	assert.Equal(t, types.DBTypePostgreSQL, connector.res.undoLogMgr.DBType())
	assert.Equal(t, SeataATPostgresDriver, db.Driver().(*seataATDriver).name)
}

func TestATOpenConnectorBindsExecutorBuilder(t *testing.T) {
	const dbType = types.DBTypeMySQL
	const dsn = "root:pass@tcp(mock:3306)/test"
	originalBuilder := exec.GetATExecutorBuilder(dbType)
	t.Cleanup(func() { exec.RegisterATExecutor(dbType, originalBuilder) })
	registerResourceManagerForTest(t, &ATSourceManager{rmRemoting: &registrationRemoting{
		register: func(rm.Resource) error { return nil },
	}})

	var builds atomic.Int32
	exec.RegisterATExecutor(dbType, func() exec.SQLExecutor {
		builds.Add(1)
		return &exec.BaseExecutor{}
	})
	d := &seataDriver{branchType: branch.BranchTypeAT, transType: types.ATMode, descriptor: mySQLDriverDescriptor}
	target := disconnectedTestConnector{}
	pool := sql.OpenDB(target)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	connector, err := d.getOpenConnectorProxy(target, dbType, pool, dsn)
	require.NoError(t, err)
	res := connector.(*seataConnector).res
	t.Cleanup(func() { require.NoError(t, res.metaCache.Destroy()) })
	require.Zero(t, builds.Load())

	exec.RegisterATExecutor(dbType, nil)
	t.Run("shared resource", func(t *testing.T) {
		for _, name := range []string{"first connection", "second connection"} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				conn := &ATConn{Conn: &Conn{res: res, dbType: dbType, txCtx: types.NewTxCtx()}}
				result, err := conn.execute(context.Background(), "SELECT 1", nil,
					func(context.Context, string, []driver.NamedValue) (types.ExecResult, error) {
						return types.NewResult(types.WithResult(driver.ResultNoRows)), nil
					})
				require.NoError(t, err)
				require.Equal(t, driver.ResultNoRows, result.GetResult())
			})
		}
	})
	require.EqualValues(t, 2, builds.Load())
}

func TestATOpenConnectorConcurrentExecutorRegistration(t *testing.T) {
	const dbType = types.DBTypeMySQL
	originalBuilder := exec.GetATExecutorBuilder(dbType)
	t.Cleanup(func() { exec.RegisterATExecutor(dbType, originalBuilder) })
	registerResourceManagerForTest(t, &ATSourceManager{rmRemoting: &registrationRemoting{
		register: func(rm.Resource) error { return nil },
	}})

	t.Run("register builder", func(t *testing.T) {
		t.Parallel()
		exec.RegisterATExecutor(dbType, func() exec.SQLExecutor { return &exec.BaseExecutor{} })
	})
	t.Run("open resource", func(t *testing.T) {
		t.Parallel()
		d := &seataDriver{branchType: branch.BranchTypeAT, transType: types.ATMode, descriptor: mySQLDriverDescriptor}
		target := disconnectedTestConnector{}
		pool := sql.OpenDB(target)
		t.Cleanup(func() { require.NoError(t, pool.Close()) })
		connector, err := d.getOpenConnectorProxy(target, dbType, pool, "root:pass@tcp(mock:3306)/test")
		require.NoError(t, err)
		res := connector.(*seataConnector).res
		t.Cleanup(func() { require.NoError(t, res.metaCache.Destroy()) })
		require.NotNil(t, res.atExecutorBuilder)
	})
}

func TestATOpenConnectorRejectsUnknownDriverAndBadDSN(t *testing.T) {
	manager := &ATSourceManager{rmRemoting: &registrationRemoting{register: func(rm.Resource) error {
		t.Fatal("invalid connector must not register a resource")
		return nil
	}}}
	registerResourceManagerForTest(t, manager)

	connector, err := (&seataATDriver{name: "unknown"}).OpenConnector("")
	require.ErrorContains(t, err, "unknown AT driver")
	require.Nil(t, connector)

	db, err := sql.Open(SeataATMySQLDriver, "invalid dsn")
	require.Error(t, err)
	require.Nil(t, db)
}

type closeTrackingMetaCache struct {
	resourceTestMetaReader
	destroyed  bool
	destroyErr error
}

func (c *closeTrackingMetaCache) Destroy() error {
	c.destroyed = true
	return c.destroyErr
}

func TestATOpenConnectorRegistrationFailureClosesUnpublishedResource(t *testing.T) {
	dsn := "root:pass@tcp(mock:3306)/test"
	registerErr := errors.New("TC unavailable")
	cleanupErr := errors.New("cache cleanup failed")
	var published *DBResource
	manager := &ATSourceManager{}
	manager.rmRemoting = &registrationRemoting{register: func(resource rm.Resource) error {
		cached, exists := manager.resourceCache.Load(resource.GetResourceId())
		require.Equal(t, published != nil, exists)
		if exists {
			require.Same(t, published, cached)
		}
		return registerErr
	}}
	registerResourceManagerForTest(t, manager)

	d := &seataDriver{branchType: branch.BranchTypeAT, transType: types.ATMode, descriptor: mySQLDriverDescriptor}
	metaCache := &closeTrackingMetaCache{destroyErr: cleanupErr}
	d.descriptor.newTableMetaCache = func(*sql.DB, string) datasource.TableMetaCache { return metaCache }
	target := disconnectedTestConnector{}
	for _, replace := range []bool{false, true} {
		if replace {
			published = &DBResource{resourceID: parseResourceID(dsn, types.DBTypeMySQL)}
			manager.resourceCache.Store(published.resourceID, published)
		}
		pool := sql.OpenDB(target)
		metaCache.destroyed = false
		connector, err := d.getOpenConnectorProxy(target, types.DBTypeMySQL, pool, dsn)
		require.ErrorIs(t, err, registerErr)
		require.ErrorIs(t, err, cleanupErr)
		require.Nil(t, connector)
		require.True(t, metaCache.destroyed)
		require.ErrorContains(t, pool.Ping(), "database is closed")
		cached, exists := manager.resourceCache.Load(parseResourceID(dsn, types.DBTypeMySQL))
		require.Equal(t, replace, exists)
		if exists {
			require.Same(t, published, cached)
		}
	}
}

func TestATOpenConnectorPanicClosesUnpublishedResource(t *testing.T) {
	for _, stage := range []string{"resource initialization", "resource manager lookup", "registration"} {
		t.Run(stage, func(t *testing.T) {
			var panicValue any = errors.New("open panicked")
			manager := &ATSourceManager{rmRemoting: &registrationRemoting{register: func(rm.Resource) error {
				panic(panicValue)
			}}}
			registerResourceManagerForTest(t, manager)
			var target driver.Connector = disconnectedTestConnector{}
			switch stage {
			case "resource initialization":
				connector := mock.NewMockTestDriverConnector(gomock.NewController(t))
				connector.EXPECT().Connect(gomock.Any()).DoAndReturn(func(context.Context) (driver.Conn, error) {
					panic(panicValue)
				})
				target = connector
			case "resource manager lookup":
				rm.GetRmCacheInstance().UnregisterResourceManager(branch.BranchTypeAT)
				panicValue = fmt.Sprintf("No ResourceManagerCache for BranchType: %v", branch.BranchTypeAT)
			}
			pool := sql.OpenDB(target)
			t.Cleanup(func() { _ = pool.Close() })
			metaCache := &closeTrackingMetaCache{destroyErr: errors.New("cache cleanup failed")}
			d := &seataDriver{branchType: branch.BranchTypeAT, descriptor: mySQLDriverDescriptor}
			d.descriptor.newTableMetaCache = func(*sql.DB, string) datasource.TableMetaCache { return metaCache }

			require.PanicsWithValue(t, panicValue, func() {
				_, _ = d.getOpenConnectorProxy(target, types.DBTypeMySQL, pool, "root:pass@tcp(mock:3306)/test")
			})
			require.True(t, metaCache.destroyed)
			require.ErrorContains(t, pool.Ping(), "database is closed")
			require.Empty(t, manager.registrations)
		})
	}
}

func TestATOpenConnectorKeepsPublishedResourceOpen(t *testing.T) {
	manager := &ATSourceManager{rmRemoting: &registrationRemoting{register: func(rm.Resource) error { return nil }}}
	registerResourceManagerForTest(t, manager)
	target := disconnectedTestConnector{}
	pool := sql.OpenDB(target)
	t.Cleanup(func() { _ = pool.Close() })
	metaCache := &closeTrackingMetaCache{}
	d := &seataDriver{branchType: branch.BranchTypeAT, descriptor: mySQLDriverDescriptor}
	d.descriptor.newTableMetaCache = func(*sql.DB, string) datasource.TableMetaCache { return metaCache }

	connector, err := d.getOpenConnectorProxy(target, types.DBTypeMySQL, pool, "root:pass@tcp(mock:3306)/test")
	require.NoError(t, err)
	res := connector.(*seataConnector).res
	cached, ok := manager.resourceCache.Load(res.resourceID)
	require.True(t, ok)
	require.Same(t, res, cached)
	require.False(t, metaCache.destroyed)
	require.EqualError(t, pool.Ping(), "test connector has no server")
}

func TestATOpenConnectorCleanupWithoutPool(t *testing.T) {
	d := &seataDriver{branchType: branch.BranchTypeAT}
	connector, err := d.getOpenConnectorProxy(disconnectedTestConnector{}, types.DBTypeOracle, nil, "")
	require.ErrorContains(t, err, "resolve AT undo log manager for DBTypeOracle")
	require.Nil(t, connector)
}

func TestATOpenConnectorRequiresUndoManager(t *testing.T) {
	d := &seataDriver{branchType: branch.BranchTypeAT}
	target := disconnectedTestConnector{}
	pool := sql.OpenDB(target)
	t.Cleanup(func() { _ = pool.Close() })
	connector, err := d.getOpenConnectorProxy(target, types.DBTypeOracle, pool, "")
	require.ErrorContains(t, err, "resolve AT undo log manager for DBTypeOracle")
	require.Nil(t, connector)
	require.ErrorContains(t, pool.Ping(), "database is closed")
}

func Test_seataXADriver_OpenConnector(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockMgr := initMockResourceManager(branch.BranchTypeXA, ctrl)
	_ = mockMgr

	db, err := sql.Open("seata-xa-mysql", "root:seata_go@tcp(127.0.0.1:3306)/seata_go_test?multiStatements=true")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()

	v := reflect.ValueOf(db)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}

	field := v.FieldByName("connector")
	fieldVal := reflectx.GetUnexportedField(field)

	_, ok := fieldVal.(*seataXAConnector)
	assert.True(t, ok, "need return seata xa connector")
}

func Test_seataXAOracleDriver_OpenConnector(t *testing.T) {
	manager := &oracleXAIntegrationManager{}
	registerResourceManagerForTest(t, manager)
	dsn := "oracle://system:pass@localhost:1521/?SERVICE_NAME=FREEPDB1"
	db, err := sql.Open(SeataXAOracleDriver, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	resource, ok := manager.resources.Load(parseResourceID(dsn, types.DBTypeOracle))
	require.True(t, ok)
	res := resource.(*DBResource)
	t.Cleanup(func() { _ = res.db.Close() })
	require.Equal(t, "FREEPDB1", res.dbName)
	require.Nil(t, res.metaCache)
	require.True(t, res.shouldBeHeld)
}

func TestDriverDescriptorTableMetaCache(t *testing.T) {
	assert.NotNil(t, mySQLDriverDescriptor.newTableMetaCache)
	assert.NotNil(t, postgresDriverDescriptor.newTableMetaCache)
	assert.Nil(t, oracleDriverDescriptor.newTableMetaCache)
}

func TestParseResourceIDOracleIncludesServiceName(t *testing.T) {
	serviceOne := parseResourceID("oracle://system:pass@localhost:1521/?service name=FREEPDB1", types.DBTypeOracle)
	serviceTwo := parseResourceID("oracle://system:pass@localhost:1521/?SERVICE_NAME=FREEPDB2", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@localhost:1521/FREEPDB1", serviceOne)
	assert.Equal(t, "oracle://system:pass@localhost:1521/FREEPDB2", serviceTwo)
	assert.NotEqual(t, serviceOne, serviceTwo)
}

func TestParseResourceIDOracleIncludesSID(t *testing.T) {
	sidOne := parseResourceID("oracle://system:pass@localhost:1521/?SID=ORCL1", types.DBTypeOracle)
	sidTwo := parseResourceID("oracle://system:pass@localhost:1521/?sid=ORCL2", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@localhost:1521/ORCL1", sidOne)
	assert.Equal(t, "oracle://system:pass@localhost:1521/ORCL2", sidTwo)
	assert.NotEqual(t, sidOne, sidTwo)
}

func TestParseResourceIDOracleMatchesGoOraQueryPrecedence(t *testing.T) {
	queryService := parseResourceID("oracle://system:pass@localhost:1521/PATHDB?SERVICE NAME=QUERYDB", types.DBTypeOracle)
	sid := parseResourceID("oracle://system:pass@localhost:1521/PATHDB?SERVICE NAME=QUERYDB&SID=SIDDB", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@localhost:1521/QUERYDB", queryService)
	assert.Equal(t, "oracle://system:pass@localhost:1521/SIDDB", sid)
}

func TestParseResourceIDOracleIncludesConnStrServiceName(t *testing.T) {
	serviceOne := parseResourceID("oracle://system:pass@localhost:1521/?connStr=(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=FREEPDB1)))", types.DBTypeOracle)
	serviceTwo := parseResourceID("oracle://system:pass@localhost:1521/?connStr=(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=localhost)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=FREEPDB2)))", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@localhost:1521/FREEPDB1", serviceOne)
	assert.Equal(t, "oracle://system:pass@localhost:1521/FREEPDB2", serviceTwo)
	assert.NotEqual(t, serviceOne, serviceTwo)
}

func TestParseResourceIDOracleIncludesConnStrJDBCServiceName(t *testing.T) {
	resourceID := parseResourceID("oracle://system:pass@localhost:1521/?connStr=jdbc:oracle:thin:@//localhost:1521/FREEPDB1", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@localhost:1521/FREEPDB1", resourceID)
}

func TestParseResourceIDOracleIncludesServerQueryIdentity(t *testing.T) {
	serverOne := parseResourceID("oracle://system:pass@placeholder:1521/?SERVER=db1:1521&SERVICE%20NAME=XE", types.DBTypeOracle)
	serverTwo := parseResourceID("oracle://system:pass@placeholder:1521/?SERVER=db2:1521&SERVICE%20NAME=XE", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@db1:1521/XE", serverOne)
	assert.Equal(t, "oracle://system:pass@db2:1521/XE", serverTwo)
	assert.NotEqual(t, serverOne, serverTwo)
}

func TestParseResourceIDOracleIncludesConnStrServerIdentity(t *testing.T) {
	serverOne := parseResourceID("oracle://system:pass@placeholder:1521/?connStr=(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db1)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=XE)))", types.DBTypeOracle)
	serverTwo := parseResourceID("oracle://system:pass@placeholder:1521/?connStr=(DESCRIPTION=(ADDRESS=(PROTOCOL=TCP)(HOST=db2)(PORT=1521))(CONNECT_DATA=(SERVICE_NAME=XE)))", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@db1:1521/XE", serverOne)
	assert.Equal(t, "oracle://system:pass@db2:1521/XE", serverTwo)
	assert.NotEqual(t, serverOne, serverTwo)
}

func TestParseResourceIDOracleStripsNonIdentityQuery(t *testing.T) {
	resourceID := parseResourceID("oracle://system:pass@localhost:1521/FREEPDB1?TRACE FILE=trace.log", types.DBTypeOracle)

	assert.Equal(t, "oracle://system:pass@localhost:1521/FREEPDB1", resourceID)
}

func TestParseOracleDBNameUsesQueryIdentity(t *testing.T) {
	cases := map[string]string{
		"oracle://system:pass@localhost:1521/?service name=FREEPDB1":                                        "FREEPDB1",
		"oracle://system:pass@localhost:1521/?SID=ORCL1":                                                    "ORCL1",
		"oracle://system:pass@localhost:1521/PATHDB?SERVICE NAME=QUERYDB":                                   "QUERYDB",
		"oracle://system:pass@localhost:1521/PATHDB?SERVICE NAME=QUERYDB&SID=SIDDB":                         "SIDDB",
		"oracle://system:pass@localhost:1521/?connStr=(DESCRIPTION=(CONNECT_DATA=(SERVICE_NAME=FREEPDB1)))": "FREEPDB1",
	}

	for dsn, expected := range cases {
		dbName, err := parseOracleDBName(dsn)
		assert.NoError(t, err)
		assert.Equal(t, expected, dbName)
	}
}
