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
	gosql "database/sql"
	"database/sql/driver"
	"errors"
	"reflect"
	"sync"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
)

var dmDriver = &dmDriverProvider{}

var dmDriverDescriptor = driverDescriptor{
	dbType:          types.DBTypeDM,
	target:          dmDriver,
	parseDBName:     parseDMDBName,
	parseResourceID: parseDMResourceID,
}

// RegisterDMDriver supplies the separately distributed DM database/sql driver
// used by the seata-xa-dm wrapper. Register it before opening a DM Seata DB. This
// keeps the DM adapter independent of driver licensing and packaging choices.
// The target driver's Conn must implement ExecerContext and support named bind
// values plus sql.Out for the scalar DBMS_XA return code.
func RegisterDMDriver(target driver.Driver) error {
	if isNilDynamicValue(target) {
		return errors.New("DM driver must not be nil")
	}
	return dmDriver.register(target)
}

func isNilDynamicValue(value interface{}) bool {
	if value == nil {
		return true
	}
	dynamicValue := reflect.ValueOf(value)
	switch dynamicValue.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return dynamicValue.IsNil()
	default:
		return false
	}
}

type dmDriverProvider struct {
	mu     sync.RWMutex
	target driver.Driver
}

func (p *dmDriverProvider) register(target driver.Driver) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.target != nil {
		return errors.New("DM driver has already been registered")
	}
	p.target = target
	return nil
}

func (p *dmDriverProvider) get() (driver.Driver, error) {
	p.mu.RLock()
	target := p.target
	p.mu.RUnlock()
	if target == nil {
		return nil, errors.New("no DM database/sql driver registered; call RegisterDMDriver before opening seata-xa-dm")
	}
	return target, nil
}

func (p *dmDriverProvider) Open(name string) (driver.Conn, error) {
	target, err := p.get()
	if err != nil {
		return nil, err
	}
	return target.Open(name)
}

func (p *dmDriverProvider) OpenConnector(name string) (driver.Connector, error) {
	target, err := p.get()
	if err != nil {
		return nil, err
	}
	if driverContext, ok := target.(driver.DriverContext); ok {
		connector, err := driverContext.OpenConnector(name)
		if err != nil {
			return nil, err
		}
		if isNilDynamicValue(connector) {
			return nil, errors.New("DM driver returned a nil connector")
		}
		return connector, nil
	}
	return &dsnConnector{dsn: name, driver: target}, nil
}

func (p *dmDriverProvider) Driver() driver.Driver { return p }

func initDMDriver() {
	gosql.Register(SeataXADMDriver, &seataXADriver{
		seataDriver: &seataDriver{
			branchType: branch.BranchTypeXA,
			transType:  types.XAMode,
			descriptor: dmDriverDescriptor,
			target:     dmDriver,
			targetName: "dm",
		},
	})
}

var _ driver.Driver = (*dmDriverProvider)(nil)
var _ driver.DriverContext = (*dmDriverProvider)(nil)
var _ driver.Connector = (*dsnConnector)(nil)
