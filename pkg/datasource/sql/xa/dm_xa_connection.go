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
	"fmt"
	"math"
	"time"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

const dmXIDDeclaration = `DECLARE
  v_xid SYS.DBMS_XA_XID;
BEGIN
  v_xid := SYS.DBMS_XA_XID(:format_id, HEXTORAW(:gtrid_hex), HEXTORAW(:bqual_hex));
`

const (
	dmXAStartBlock = dmXIDDeclaration + `  :return_code := SYS.DBMS_XA.XA_START(v_xid, :flag);
END;`
	dmXAEndBlock = dmXIDDeclaration + `  :return_code := SYS.DBMS_XA.XA_END(v_xid, :flag);
END;`
	dmXAPrepareBlock = dmXIDDeclaration + `  :return_code := SYS.DBMS_XA.XA_PREPARE(v_xid);
END;`
	dmXACommitBlock = dmXIDDeclaration + `  IF :one_phase = 1 THEN
    :return_code := SYS.DBMS_XA.XA_COMMIT(v_xid, TRUE);
  ELSE
    :return_code := SYS.DBMS_XA.XA_COMMIT(v_xid, FALSE);
  END IF;
END;`
	dmXARollbackBlock = dmXIDDeclaration + `  :return_code := SYS.DBMS_XA.XA_ROLLBACK(v_xid);
END;`
)

var (
	errDMXARecoverUnsupported = errors.New("DM XA_RECOVER returns DBMS_XA_XID_ARRAY, whose Go driver decoding is not configured")
	errDMXAForgetUnsupported  = errors.New("DM DBMS_XA.XA_FORGET is documented as syntax-compatible only")
)

type dmXAResourceFactory struct{}

func init() {
	RegisterXAResourceFactory(types.DBTypeDM, &dmXAResourceFactory{})
}

func (*dmXAResourceFactory) CreateXAResource(conn driver.Conn) XAResource {
	return &DMXAConn{Conn: conn}
}

func (*dmXAResourceFactory) CreateErrorClassifier() XAErrorClassifier {
	return &dmXAErrorClassifier{}
}

// DMXAConn invokes the DM DBMS_XA package on its underlying physical connection.
// The SQL blocks use fixed operation text and bind all XID values and flags.
type DMXAConn struct {
	driver.Conn
}

// DMXAError preserves either a DBMS_XA return code or an underlying driver
// failure together with the operation and branch XID.
type DMXAError struct {
	Operation  string
	XID        string
	ReturnCode int32
	DriverErr  error
}

func (e *DMXAError) Error() string {
	if e.DriverErr != nil {
		return fmt.Sprintf("DM XA %s failed for xid %q: %v", e.Operation, e.XID, e.DriverErr)
	}
	return fmt.Sprintf("DM XA %s returned code %d for xid %q", e.Operation, e.ReturnCode, e.XID)
}

func (e *DMXAError) Unwrap() error { return e.DriverErr }

func (e *DMXAError) Is(target error) bool {
	return target == ErrXAReadOnly && e.DriverErr == nil && e.ReturnCode == XAReadOnly
}

func (c *DMXAConn) Start(ctx context.Context, xid string, flags int) error {
	if flags != TMNoFlags {
		return fmt.Errorf("DM XA_START does not support flags %d", flags)
	}
	return c.call(ctx, "XA_START", dmXAStartBlock, xid, int64(flags), nil)
}

func (c *DMXAConn) End(ctx context.Context, xid string, flags int) error {
	switch flags {
	case TMSuccess:
		return c.call(ctx, "XA_END", dmXAEndBlock, xid, int64(TMSuccess), nil)
	case TMFail:
		// XAConn.Rollback calls XA_ROLLBACK immediately after End(TMFail). DM's
		// documented DBMS_XA flags omit TMFAIL, so detach with TMSUCCESS and let
		// that explicit rollback determine the final branch outcome.
		return c.call(ctx, "XA_END", dmXAEndBlock, xid, int64(TMSuccess), nil)
	default:
		return fmt.Errorf("DM XA_END does not support flags %d", flags)
	}
}

func (c *DMXAConn) Forget(_ context.Context, _ string) error {
	return errDMXAForgetUnsupported
}

func (c *DMXAConn) GetTransactionTimeout() time.Duration { return 0 }

func (c *DMXAConn) IsSameRM(_ context.Context, _ XAResource) bool { return false }

func (c *DMXAConn) XAPrepare(ctx context.Context, xid string) error {
	return c.call(ctx, "XA_PREPARE", dmXAPrepareBlock, xid, 0, nil)
}

func (c *DMXAConn) Recover(_ context.Context, flag int) ([]string, error) {
	if flag&^(TMStartRScan|TMEndRScan) != 0 {
		return nil, fmt.Errorf("DM XA_RECOVER does not support flags %d", flag)
	}
	return nil, errDMXARecoverUnsupported
}

func (c *DMXAConn) Rollback(ctx context.Context, xid string) error {
	return c.call(ctx, "XA_ROLLBACK", dmXARollbackBlock, xid, 0, nil)
}

func (c *DMXAConn) SetTransactionTimeout(time.Duration) bool { return false }

func (c *DMXAConn) Commit(ctx context.Context, xid string, onePhase bool) error {
	onePhaseFlag := int64(0)
	if onePhase {
		onePhaseFlag = 1
	}
	return c.call(ctx, "XA_COMMIT", dmXACommitBlock, xid, 0, &onePhaseFlag)
}

func (c *DMXAConn) call(ctx context.Context, operation, statement, xid string, flag int64, onePhase *int64) error {
	encoded, err := encodeDMXID(xid)
	if err != nil {
		return err
	}
	execer, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return &DMXAError{Operation: operation, XID: xid, DriverErr: errors.New("driver connection does not implement ExecerContext")}
	}

	returnCode := int64(math.MinInt64)
	args := []driver.NamedValue{
		{Ordinal: 1, Name: "format_id", Value: int64(encoded.FormatID)},
		{Ordinal: 2, Name: "gtrid_hex", Value: hex.EncodeToString(encoded.GTRID)},
		{Ordinal: 3, Name: "bqual_hex", Value: hex.EncodeToString(encoded.BQUAL)},
	}
	if operation == "XA_START" || operation == "XA_END" {
		args = append(args, driver.NamedValue{Ordinal: len(args) + 1, Name: "flag", Value: flag})
	}
	if onePhase != nil {
		args = append(args, driver.NamedValue{Ordinal: len(args) + 1, Name: "one_phase", Value: *onePhase})
	}
	args = append(args, driver.NamedValue{
		Ordinal: len(args) + 1,
		Name:    "return_code",
		Value:   sql.Out{Dest: &returnCode},
	})

	if _, err = execer.ExecContext(ctx, statement, args); err != nil {
		return &DMXAError{Operation: operation, XID: xid, DriverErr: err}
	}
	if returnCode == math.MinInt64 {
		return &DMXAError{Operation: operation, XID: xid, DriverErr: errors.New("driver did not populate DBMS_XA return code")}
	}
	if returnCode < math.MinInt32 || returnCode > math.MaxInt32 {
		return &DMXAError{Operation: operation, XID: xid, DriverErr: fmt.Errorf("DBMS_XA return code %d is outside PLS_INTEGER", returnCode)}
	}
	if returnCode != XAOk {
		return &DMXAError{Operation: operation, XID: xid, ReturnCode: int32(returnCode)}
	}
	return nil
}

type dmXAErrorClassifier struct{}

func (*dmXAErrorClassifier) IsAlreadyEnded(error) bool { return false }
