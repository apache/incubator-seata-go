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
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/mock"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
)

type dmProviderTestDriver struct {
	openCalls int
	lastDSN   string
	openErr   error
}

type dmProviderTestConnector struct {
	driver       driver.Driver
	connectCalls int
}

func (c *dmProviderTestConnector) Connect(context.Context) (driver.Conn, error) {
	c.connectCalls++
	return nil, nil
}

func (c *dmProviderTestConnector) Driver() driver.Driver { return c.driver }

type dmProviderTestContextDriver struct {
	connector          driver.Connector
	openConnectorCalls int
	lastDSN            string
	openConnectorErr   error
}

func (d *dmProviderTestContextDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("Open should not be used when DriverContext is available")
}

func (d *dmProviderTestContextDriver) OpenConnector(dsn string) (driver.Connector, error) {
	d.openConnectorCalls++
	d.lastDSN = dsn
	return d.connector, d.openConnectorErr
}

func (d *dmProviderTestDriver) Open(dsn string) (driver.Conn, error) {
	d.openCalls++
	d.lastDSN = dsn
	return nil, d.openErr
}

func TestDMDriverProviderRequiresRegistration(t *testing.T) {
	provider := &dmDriverProvider{}
	_, err := provider.OpenConnector("dm://user:password@db.example:5236/APP")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "RegisterDMDriver")
	assert.Error(t, RegisterDMDriver(nil))
	var typedNilDriver *dmProviderTestDriver
	assert.Error(t, RegisterDMDriver(typedNilDriver))
}

func TestDMDriverProviderDelegatesOpenConnector(t *testing.T) {
	dsn := "dm://user:password@db.example:5236/APP"
	target := &dmProviderTestDriver{}
	provider := &dmDriverProvider{}
	require.NoError(t, provider.register(target))

	connector, err := provider.OpenConnector(dsn)
	require.NoError(t, err)
	assert.Same(t, target, connector.Driver())

	_, err = connector.Connect(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, target.openCalls)
	assert.Equal(t, dsn, target.lastDSN)

	assert.Error(t, provider.register(&dmProviderTestDriver{}), "replacing an active DM driver would change a pool's RM identity")
}

func TestDMDriverProviderDelegatesDriverContext(t *testing.T) {
	dsn := "dm://user:password@db.example:5236/APP"
	targetDriver := &dmProviderTestDriver{}
	targetConnector := &dmProviderTestConnector{driver: targetDriver}
	target := &dmProviderTestContextDriver{connector: targetConnector}
	provider := &dmDriverProvider{}
	require.NoError(t, provider.register(target))

	connector, err := provider.OpenConnector(dsn)
	require.NoError(t, err)
	assert.Same(t, targetConnector, connector)
	assert.Equal(t, 1, target.openConnectorCalls)
	assert.Equal(t, dsn, target.lastDSN)

	_, err = connector.Connect(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 1, targetConnector.connectCalls)
	assert.Zero(t, targetDriver.openCalls)
}

func TestDMDriverProviderReportsInvalidDriverContextResults(t *testing.T) {
	openErr := errors.New("invalid DM configuration")
	provider := &dmDriverProvider{}
	target := &dmProviderTestContextDriver{openConnectorErr: openErr}
	require.NoError(t, provider.register(target))

	_, err := provider.OpenConnector("dm://db.example:5236/APP")
	assert.ErrorIs(t, err, openErr)

	typedNilConnector := (*dmProviderTestConnector)(nil)
	provider = &dmDriverProvider{}
	require.NoError(t, provider.register(&dmProviderTestContextDriver{connector: typedNilConnector}))
	_, err = provider.OpenConnector("dm://db.example:5236/APP")
	assert.EqualError(t, err, "DM driver returned a nil connector")
}

func TestDMDriverProviderPreservesDriverOpenError(t *testing.T) {
	openErr := errors.New("DM network unavailable")
	target := &dmProviderTestDriver{openErr: openErr}
	provider := &dmDriverProvider{}
	require.NoError(t, provider.register(target))

	conn, err := provider.Open("dm://user:password@db.example:5236/APP")
	assert.Nil(t, conn)
	assert.ErrorIs(t, err, openErr)
}

func TestSeataXADMDriverIsRegisteredButRequiresBaseDriver(t *testing.T) {
	db, err := sql.Open(SeataXADMDriver, "dm://user:password@db.example:5236/APP")
	assert.Nil(t, db)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no DM database/sql driver registered")
}

func TestSeataXADMDriverRoutesToDMDescriptor(t *testing.T) {
	controller := gomock.NewController(t)
	resourceManager := mock.NewMockDataSourceManager(controller)
	resourceManager.SetBranchType(branch.BranchTypeXA)
	resourceManager.EXPECT().RegisterResource(gomock.Any()).Return(nil)
	registerResourceManagerForTest(t, resourceManager)

	provider := &dmDriverProvider{}
	target := &dmProviderTestDriver{}
	require.NoError(t, provider.register(target))
	descriptor := dmDriverDescriptor
	descriptor.target = provider
	driver := &seataXADriver{seataDriver: &seataDriver{
		branchType: branch.BranchTypeXA,
		transType:  types.XAMode,
		descriptor: descriptor,
		target:     provider,
		targetName: "dm",
	}}

	connector, err := driver.OpenConnector("dm://user:secret@db.example:5236/APP")
	require.NoError(t, err)
	dmConnector, ok := connector.(*seataXAConnector)
	require.True(t, ok)
	defer dmConnector.res.db.Close()
	assert.Equal(t, types.DBTypeDM, dmConnector.dbType)
	assert.Equal(t, "APP", dmConnector.dbName)
	assert.Equal(t, "dm://db.example:5236", dmConnector.res.GetResourceId())

	conn, err := connector.Connect(context.Background())
	require.NoError(t, err)
	xaConn, ok := conn.(*XAConn)
	require.True(t, ok)
	assert.Equal(t, types.DBTypeDM, xaConn.dbType)
	assert.Equal(t, "APP", xaConn.dbName)
	assert.Equal(t, 1, target.openCalls)
}

var _ driver.Driver = (*dmProviderTestDriver)(nil)
var _ driver.DriverContext = (*dmProviderTestContextDriver)(nil)
var _ driver.Connector = (*dmProviderTestConnector)(nil)
