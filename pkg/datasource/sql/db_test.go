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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/xa"
)

type initProbeConnector struct {
	connectCalls int
}

func (c *initProbeConnector) Connect(context.Context) (driver.Conn, error) {
	c.connectCalls++
	return nil, nil
}

func (*initProbeConnector) Driver() driver.Driver { return nil }

func TestDBResourceInitDoesNotProbeVersionForDM(t *testing.T) {
	connector := &initProbeConnector{}
	resource := &DBResource{
		dbType:    types.DBTypeDM,
		connector: connector,
	}

	resource.init()

	assert.Zero(t, connector.connectCalls)
	assert.Empty(t, resource.GetDbVersion())
}

type dmPhaseTwoTestConnector struct {
	conn driver.Conn
}

func (c *dmPhaseTwoTestConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }
func (*dmPhaseTwoTestConnector) Driver() driver.Driver                          { return dmPhaseTwoTestDriver{} }

type dmPhaseTwoTestDriver struct{}

func (dmPhaseTwoTestDriver) Open(string) (driver.Conn, error) { return nil, errors.New("unused") }

type dmPhaseTwoTestConn struct {
	statements []string
	args       [][]driver.NamedValue
	closeCalls int
}

func (*dmPhaseTwoTestConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *dmPhaseTwoTestConn) Close() error {
	c.closeCalls++
	return nil
}
func (*dmPhaseTwoTestConn) Begin() (driver.Tx, error) { return nil, errors.New("unused") }
func (c *dmPhaseTwoTestConn) ExecContext(_ context.Context, statement string, args []driver.NamedValue) (driver.Result, error) {
	c.statements = append(c.statements, statement)
	c.args = append(c.args, append([]driver.NamedValue(nil), args...))
	for _, arg := range args {
		if arg.Name != "return_code" {
			continue
		}
		out, ok := arg.Value.(sql.Out)
		if !ok {
			return nil, errors.New("return_code is not sql.Out")
		}
		returnCode, ok := out.Dest.(*int64)
		if !ok {
			return nil, errors.New("return_code destination is not *int64")
		}
		*returnCode = 0
	}
	return driver.RowsAffected(0), nil
}

func TestDBResourceConnectionForXACreatesDMResourceForPhaseTwo(t *testing.T) {
	physicalConn := &dmPhaseTwoTestConn{}
	resource := &DBResource{
		dbType:    types.DBTypeDM,
		connector: &dmPhaseTwoTestConnector{conn: physicalConn},
	}
	xid := XaIdBuild("global-xid", 123)

	conn, err := resource.ConnectionForXA(context.Background(), xid)
	require.NoError(t, err)
	defer conn.Close()
	assert.IsType(t, &xa.DMXAConn{}, conn.xaResource)

	require.NoError(t, conn.XaCommit(context.Background(), xid))
	require.Len(t, physicalConn.statements, 1)
	assert.True(t, strings.Contains(physicalConn.statements[0], "SYS.DBMS_XA.XA_COMMIT"))
	assert.Equal(t, int64(0), findDMTestArg(t, physicalConn.args[0], "one_phase").Value)
	assert.NotContains(t, physicalConn.statements[0], xid.String())
}

func findDMTestArg(t *testing.T, args []driver.NamedValue, name string) driver.NamedValue {
	t.Helper()
	for _, arg := range args {
		if arg.Name == name {
			return arg
		}
	}
	t.Fatalf("argument %q not found", name)
	return driver.NamedValue{}
}
