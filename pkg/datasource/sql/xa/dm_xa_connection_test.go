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
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

type dmXAExecCall struct {
	statement string
	args      []driver.NamedValue
}

type dmXATestConn struct {
	calls              []dmXAExecCall
	returnCode         int64
	populateReturnCode bool
	execErr            error
}

func (*dmXATestConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (*dmXATestConn) Close() error                        { return nil }
func (*dmXATestConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }

func (c *dmXATestConn) ExecContext(_ context.Context, statement string, args []driver.NamedValue) (driver.Result, error) {
	call := dmXAExecCall{statement: statement, args: append([]driver.NamedValue(nil), args...)}
	c.calls = append(c.calls, call)
	if c.execErr != nil {
		return nil, c.execErr
	}
	if c.populateReturnCode {
		for _, arg := range args {
			if arg.Name != "return_code" {
				continue
			}
			out, ok := arg.Value.(sql.Out)
			if !ok {
				return nil, errors.New("return_code is not sql.Out")
			}
			destination, ok := out.Dest.(*int64)
			if !ok {
				return nil, errors.New("return_code destination is not *int64")
			}
			*destination = c.returnCode
		}
	}
	return dmXAExecResult{}, nil
}

type dmXAExecResult struct{}

func (dmXAExecResult) LastInsertId() (int64, error) { return 0, nil }
func (dmXAExecResult) RowsAffected() (int64, error) { return 0, nil }

func dmXATestResource(conn driver.Conn) *DMXAConn {
	return &DMXAConn{Conn: conn}
}

func dmXAArg(t *testing.T, call dmXAExecCall, name string) driver.NamedValue {
	t.Helper()
	for _, arg := range call.args {
		if arg.Name == name {
			return arg
		}
	}
	t.Fatalf("argument %q not found", name)
	return driver.NamedValue{}
}

func TestDMXAResourceFactoryRegistered(t *testing.T) {
	factory, ok := GetXAResourceFactory(types.DBTypeDM)
	require.True(t, ok)
	assert.IsType(t, &dmXAResourceFactory{}, factory)
	assert.IsType(t, &DMXAConn{}, factory.CreateXAResource(&dmXATestConn{}))
	assert.IsType(t, &dmXAErrorClassifier{}, factory.CreateErrorClassifier())
}

func TestDMXAConnStartBindsXIDAndFlags(t *testing.T) {
	testConn := &dmXATestConn{populateReturnCode: true}
	conn := dmXATestResource(testConn)
	xid := "global-transaction-17"

	require.NoError(t, conn.Start(context.Background(), xid, TMNoFlags))
	require.Len(t, testConn.calls, 1)
	call := testConn.calls[0]
	assert.Contains(t, call.statement, "SYS.DBMS_XA.XA_START")
	assert.NotContains(t, call.statement, xid)
	assert.Equal(t, int64(dmXIDFormatID), dmXAArg(t, call, "format_id").Value)
	assert.Equal(t, hex.EncodeToString([]byte("global-transaction")), dmXAArg(t, call, "gtrid_hex").Value)
	assert.Equal(t, hex.EncodeToString([]byte(dmXIDNamespace+"17")), dmXAArg(t, call, "bqual_hex").Value)
	assert.Equal(t, int64(TMNoFlags), dmXAArg(t, call, "flag").Value)
	assert.Equal(t, "return_code", call.args[len(call.args)-1].Name)
}

func TestDMXAConnStartRejectsUnsupportedFlags(t *testing.T) {
	testConn := &dmXATestConn{}
	err := dmXATestResource(testConn).Start(context.Background(), "global-1", TMJoin)
	assert.Error(t, err)
	assert.Empty(t, testConn.calls)
}

func TestDMXAConnEndFailureFlagEndsBeforeExplicitRollback(t *testing.T) {
	testConn := &dmXATestConn{populateReturnCode: true}
	conn := dmXATestResource(testConn)

	require.NoError(t, conn.End(context.Background(), "global-1", TMFail))
	require.NoError(t, conn.Rollback(context.Background(), "global-1"))
	require.Len(t, testConn.calls, 2)
	assert.Contains(t, testConn.calls[0].statement, "SYS.DBMS_XA.XA_END")
	assert.Equal(t, int64(TMSuccess), dmXAArg(t, testConn.calls[0], "flag").Value)
	assert.Contains(t, testConn.calls[1].statement, "SYS.DBMS_XA.XA_ROLLBACK")
}

func TestDMXAConnPrepareReadonlyReturnCode(t *testing.T) {
	testConn := &dmXATestConn{populateReturnCode: true, returnCode: int64(XAReadOnly)}
	err := dmXATestResource(testConn).XAPrepare(context.Background(), "global-2")
	assert.ErrorIs(t, err, ErrXAReadOnly)

	var xaErr *DMXAError
	require.ErrorAs(t, err, &xaErr)
	assert.Equal(t, int32(XAReadOnly), xaErr.ReturnCode)
	assert.Equal(t, "XA_PREPARE", xaErr.Operation)
}

func TestDMXAConnPreservesDriverAndReturnCodeErrors(t *testing.T) {
	driverErr := errors.New("driver transport error")
	testConn := &dmXATestConn{execErr: driverErr}
	err := dmXATestResource(testConn).Commit(context.Background(), "global-3", false)
	assert.ErrorIs(t, err, driverErr)

	var xaErr *DMXAError
	require.ErrorAs(t, err, &xaErr)
	assert.Equal(t, "XA_COMMIT", xaErr.Operation)
	assert.Equal(t, "global-3", xaErr.XID)

	testConn = &dmXATestConn{populateReturnCode: true, returnCode: -4}
	err = dmXATestResource(testConn).Commit(context.Background(), "global-4", false)
	require.ErrorAs(t, err, &xaErr)
	assert.Equal(t, int32(-4), xaErr.ReturnCode)
}

func TestDMXAConnCommitBindsOnePhaseChoice(t *testing.T) {
	testConn := &dmXATestConn{populateReturnCode: true}
	conn := dmXATestResource(testConn)

	require.NoError(t, conn.Commit(context.Background(), "global-5", true))
	assert.Contains(t, testConn.calls[0].statement, "IF :one_phase = 1 THEN")
	assert.Equal(t, int64(1), dmXAArg(t, testConn.calls[0], "one_phase").Value)

	testConn.calls = nil
	require.NoError(t, conn.Commit(context.Background(), "global-5", false))
	assert.Equal(t, int64(0), dmXAArg(t, testConn.calls[0], "one_phase").Value)
}

func TestDMXAConnRejectsMissingReturnCodeAndInvalidXID(t *testing.T) {
	testConn := &dmXATestConn{}
	err := dmXATestResource(testConn).Rollback(context.Background(), "global-6")
	assert.Error(t, err, "an unpopulated OUT bind must not be treated as XA_OK")

	testConn.calls = nil
	err = dmXATestResource(testConn).Rollback(context.Background(), "missing-branch-id")
	assert.Error(t, err)
	assert.Empty(t, testConn.calls)
}

func TestDMXAConnReportsUnsupportedRecoverAndForget(t *testing.T) {
	conn := dmXATestResource(&dmXATestConn{})

	xids, err := conn.Recover(context.Background(), TMStartRScan)
	assert.Nil(t, xids)
	assert.ErrorIs(t, err, errDMXARecoverUnsupported)
	assert.ErrorIs(t, conn.Forget(context.Background(), "global-7"), errDMXAForgetUnsupported)

	xids, err = conn.Recover(context.Background(), TMFail)
	assert.Nil(t, xids)
	assert.Error(t, err)
}

func TestDMXAErrorStringDoesNotAlterUnderlyingError(t *testing.T) {
	driverErr := errors.New("DM service unavailable")
	err := &DMXAError{Operation: "XA_START", XID: "global-8", DriverErr: driverErr}
	assert.Contains(t, err.Error(), "XA_START")
	assert.ErrorIs(t, err, driverErr)
}
