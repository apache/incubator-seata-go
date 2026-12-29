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
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

const (
	oracleXAOK = 0
)

var _ XAResource = (*OracleXAConn)(nil)

func init() {
	RegisterXAResourceFactory(types.DBTypeOracle, &oracleXAResourceFactory{})
}

type oracleXAResourceFactory struct{}

func (f *oracleXAResourceFactory) CreateXAResource(conn driver.Conn) XAResource {
	return NewOracleXaConn(conn)
}

func (f *oracleXAResourceFactory) CreateErrorClassifier() XAErrorClassifier {
	return &OracleXAErrorClassifier{}
}

// OracleXAErrorClassifier recognizes Oracle errors that indicate an XA branch has already ended.
type OracleXAErrorClassifier struct{}

func (c *OracleXAErrorClassifier) IsAlreadyEnded(err error) bool {
	return oracleXAHasErrorCode(err, "24756") || oracleXAHasErrorCode(err, "24761")
}

func (c *OracleXAErrorClassifier) IsAlreadyCommitted(err error) bool {
	return false
}

func (c *OracleXAErrorClassifier) IsAlreadyRollbacked(err error) bool {
	return oracleXAHasErrorCode(err, "24761")
}

func oracleXAHasErrorCode(err error, code string) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "ORA-"+code) ||
		strings.Contains(message, "oer="+code)
}

// OracleXAConn implements Oracle XA lifecycle operations through DBMS_XA.
type OracleXAConn struct {
	driver.Conn
}

func NewOracleXaConn(conn driver.Conn) *OracleXAConn {
	return &OracleXAConn{Conn: conn}
}

func (c *OracleXAConn) Start(ctx context.Context, xid string, flags int) error {
	xaXID, err := EncodeOracleXID(xid)
	if err != nil {
		return err
	}

	flagExpr, err := oracleXAStartFlag(flags)
	if err != nil {
		return err
	}

	log.Infof("oracle xa branch start, %s, flag=%s", xaXID.String(), flagExpr)
	err = c.exec(ctx, oracleXAWithXidBlock(
		"XA_START",
		xaXID,
		fmt.Sprintf("DBMS_XA.XA_START(l_xid, %s)", flagExpr),
	))
	if err != nil {
		log.Errorf("oracle xa branch start failed, %s, flag=%s, err=%v", xaXID.String(), flagExpr, err)
	}
	return err
}

func (c *OracleXAConn) End(ctx context.Context, xid string, flags int) error {
	xaXID, err := EncodeOracleXID(xid)
	if err != nil {
		return err
	}

	flagExpr, err := oracleXAEndFlag(flags)
	if err != nil {
		return err
	}

	log.Infof("oracle xa branch end, %s, flag=%s", xaXID.String(), flagExpr)
	err = c.exec(ctx, oracleXAWithXidBlock(
		"XA_END",
		xaXID,
		fmt.Sprintf("DBMS_XA.XA_END(l_xid, %s)", flagExpr),
	))
	if err != nil {
		log.Errorf("oracle xa branch end failed, %s, flag=%s, err=%v", xaXID.String(), flagExpr, err)
	}
	return err
}

func (c *OracleXAConn) XAPrepare(ctx context.Context, xid string) error {
	xaXID, err := EncodeOracleXID(xid)
	if err != nil {
		return err
	}

	log.Infof("oracle xa branch prepare, %s", xaXID.String())
	ret, err := c.queryInt(ctx, oracleXASelectXidStatement(xaXID, "DBMS_XA.XA_PREPARE"))
	if err != nil {
		log.Errorf("oracle xa branch prepare failed, %s, err=%v", xaXID.String(), err)
		return err
	}
	switch ret {
	case oracleXAOK:
		return nil
	case XAReadOnly:
		log.Infof("oracle xa branch prepare read-only, %s", xaXID.String())
		return ErrXAReadOnly
	default:
		xaErr := c.xaError(ctx, "XA_PREPARE", ret)
		log.Errorf("oracle xa branch prepare failed, %s, err=%v", xaXID.String(), xaErr)
		return xaErr
	}
}

func (c *OracleXAConn) Commit(ctx context.Context, xid string, onePhase bool) error {
	xaXID, err := EncodeOracleXID(xid)
	if err != nil {
		return err
	}

	log.Infof("oracle xa branch commit, %s, onePhase=%t", xaXID.String(), onePhase)
	err = c.exec(ctx, oracleXAWithXidBlock(
		"XA_COMMIT",
		xaXID,
		fmt.Sprintf("DBMS_XA.XA_COMMIT(l_xid, %s)", oracleBooleanLiteral(onePhase)),
	))
	if err != nil {
		log.Errorf("oracle xa branch commit failed, %s, onePhase=%t, err=%v", xaXID.String(), onePhase, err)
	}
	return err
}

func (c *OracleXAConn) Rollback(ctx context.Context, xid string) error {
	xaXID, err := EncodeOracleXID(xid)
	if err != nil {
		return err
	}

	log.Infof("oracle xa branch rollback, %s", xaXID.String())
	err = c.exec(ctx, oracleXAWithXidBlock("XA_ROLLBACK", xaXID, "DBMS_XA.XA_ROLLBACK(l_xid)"))
	if err != nil {
		log.Errorf("oracle xa branch rollback failed, %s, err=%v", xaXID.String(), err)
	}
	return err
}

// Not supported in this stage: in-doubt branches must be resolved manually via
// DBA_XA_TRANSACTIONS (see #1116).
func (c *OracleXAConn) Recover(ctx context.Context, flag int) ([]string, error) {
	if flag&TMStartRScan == 0 {
		return nil, nil
	}
	return nil, errors.New("oracle xa recover is not supported")
}

func (c *OracleXAConn) Forget(ctx context.Context, xid string) error {
	return errors.New("oracle xa forget is not supported")
}

func (c *OracleXAConn) GetTransactionTimeout() time.Duration {
	return 0
}

func (c *OracleXAConn) IsSameRM(ctx context.Context, resource XAResource) bool {
	other, ok := resource.(*OracleXAConn)
	return ok && c.Conn == other.Conn
}

func (c *OracleXAConn) SetTransactionTimeout(duration time.Duration) bool {
	return false
}

func (c *OracleXAConn) exec(ctx context.Context, query string) error {
	conn, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return errors.New("oracle xa conn does not implement driver.ExecerContext")
	}

	_, err := conn.ExecContext(ctx, query, nil)
	return err
}

func (c *OracleXAConn) queryInt(ctx context.Context, query string) (int, error) {
	conn, ok := c.Conn.(driver.QueryerContext)
	if !ok {
		return 0, errors.New("oracle xa conn does not implement driver.QueryerContext")
	}

	rows, err := conn.QueryContext(ctx, query, nil)
	if err != nil {
		return 0, err
	}
	defer rows.Close()

	dest := make([]driver.Value, len(rows.Columns()))
	if len(dest) == 0 {
		return 0, errors.New("oracle xa query returned no columns")
	}
	if err = rows.Next(dest); err != nil {
		if err == io.EOF {
			return 0, errors.New("oracle xa query returned no rows")
		}
		return 0, err
	}
	return oracleXAInt(dest[0])
}

func (c *OracleXAConn) xaError(ctx context.Context, operation string, ret int) error {
	oer, err := c.queryInt(ctx, "SELECT DBMS_XA.XA_GETLASTOER() FROM DUAL")
	if err != nil {
		return fmt.Errorf("DBMS_XA.%s:ret=%d,oer=<unknown>: %w", operation, ret, err)
	}
	return fmt.Errorf("DBMS_XA.%s:ret=%d,oer=%d", operation, ret, oer)
}

func oracleXAStartFlag(flags int) (string, error) {
	switch flags {
	case TMNoFlags:
		return "DBMS_XA.TMNOFLAGS", nil
	case TMJoin:
		return "DBMS_XA.TMJOIN", nil
	case TMResume:
		return "DBMS_XA.TMRESUME", nil
	default:
		return "", errors.New("invalid arguments")
	}
}

func oracleXAEndFlag(flags int) (string, error) {
	switch flags {
	case TMSuccess:
		return "DBMS_XA.TMSUCCESS", nil
	case TMFail:
		return "", errors.New("oracle xa end TMFAIL is not supported")
	case TMSuspend:
		return "DBMS_XA.TMSUSPEND", nil
	default:
		return "", errors.New("invalid arguments")
	}
}

func oracleXASelectXidStatement(xid *OracleXID, function string) string {
	return fmt.Sprintf("SELECT %s(DBMS_XA_XID(%d, HEXTORAW('%s'), HEXTORAW('%s'))) FROM DUAL",
		function,
		xid.FormatID,
		xid.GtridHex(),
		xid.BqualHex(),
	)
}

func oracleXAInt(value driver.Value) (int, error) {
	switch v := value.(type) {
	case int64:
		return int(v), nil
	case int:
		return v, nil
	case int32:
		return int(v), nil
	case float64:
		return int(v), nil
	case string:
		return strconv.Atoi(strings.TrimSpace(v))
	case []byte:
		return strconv.Atoi(strings.TrimSpace(string(v)))
	default:
		return 0, fmt.Errorf("oracle xa returned unexpected value type %T", value)
	}
}

func oracleXAWithXidBlock(operation string, xid *OracleXID, statement string, allowedReturns ...string) string {
	if len(allowedReturns) == 0 {
		allowedReturns = []string{strconv.Itoa(oracleXAOK)}
	}
	return fmt.Sprintf(`DECLARE
	l_xid DBMS_XA_XID := DBMS_XA_XID(%d, HEXTORAW('%s'), HEXTORAW('%s'));
	l_ret PLS_INTEGER;
BEGIN
	l_ret := %s;
	IF l_ret NOT IN (%s) THEN
		RAISE_APPLICATION_ERROR(-20000, 'DBMS_XA.%s:ret=' || TO_CHAR(l_ret) || ',oer=' || TO_CHAR(DBMS_XA.XA_GETLASTOER()));
	END IF;
END;`,
		xid.FormatID,
		xid.GtridHex(),
		xid.BqualHex(),
		statement,
		strings.Join(allowedReturns, ", "),
		operation,
	)
}

func oracleBooleanLiteral(value bool) string {
	if value {
		return "TRUE"
	}
	return "FALSE"
}
