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
	"io"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

func init() {
	RegisterXAResourceFactory(types.DBTypeMySQL, &mysqlXAResourceFactory{})
}

// mysqlXAResourceFactory creates MySQL-specific XA resources and error classifiers.
type mysqlXAResourceFactory struct{}

func UsesDefaultMySQLFactory() bool {
	factory, _ := GetXAResourceFactory(types.DBTypeMySQL)
	_, ok := factory.(*mysqlXAResourceFactory)
	return ok
}

func (f *mysqlXAResourceFactory) CreateXAResource(conn driver.Conn) XAResource {
	return &MysqlXAConn{Conn: conn}
}

func (f *mysqlXAResourceFactory) CreateErrorClassifier() XAErrorClassifier {
	return &MysqlXAErrorClassifier{}
}

// MysqlXAErrorClassifier classifies MySQL-specific XA errors.
type MysqlXAErrorClassifier struct{}

// IsAlreadyEnded reports whether the XAER_RMFAIL error means the XA branch has
// already left the ACTIVE state, so a subsequent XA END(TMFAIL) is a no-op and the
// caller should proceed straight to XA ROLLBACK.
//
// Two states qualify, both raised as Error 1399 (XAE07) XAER_RMFAIL:
//   - IDLE:     "...cannot be executed when global transaction is in the IDLE state"
//     (branch already ended once, e.g. Commit ran XA END then failed later).
//   - PREPARED: "...cannot be executed when global transaction is in the PREPARED state"
//     (branch already ended AND prepared, e.g. Commit did XA END + XA PREPARE at the DB
//     but the phase-1 report to the TC failed, and Rollback now needs to release locks).
//
// Treating the PREPARED case as "already ended" is required so that Rollback does not
// bail out before XA ROLLBACK - otherwise a prepared branch would keep holding locks.
// XA ROLLBACK is a legal transition out of the PREPARED state, so it still releases them.
func (c *MysqlXAErrorClassifier) IsAlreadyEnded(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) {
		if mysqlErr.Number == types.ErrCodeXAER_RMFAIL_IDLE {
			return strings.Contains(mysqlErr.Message, "IDLE state") ||
				strings.Contains(mysqlErr.Message, "PREPARED state") ||
				strings.Contains(mysqlErr.Message, "already ended")
		}
	}
	return false
}

// ClassifyPhaseTwoError maps MySQL XA errors to operation-aware outcomes.
// XAER_NOTA is ambiguous for commit because the XID may have committed, rolled
// back, or never existed. For rollback, an absent XID already satisfies the
// requested postcondition and is therefore an idempotent success.
func (c *MysqlXAErrorClassifier) ClassifyPhaseTwoError(
	operation PhaseTwoOperation,
	err error,
) PhaseTwoErrorClassification {
	var mysqlErr *mysql.MySQLError
	if !errors.As(err, &mysqlErr) {
		return PhaseTwoRetryable
	}

	switch mysqlErr.Number {
	case types.ErrCodeXA_RBROLLBACK, types.ErrCodeXA_RBTIMEOUT, types.ErrCodeXA_RBDEADLOCK:
		return PhaseTwoAlreadyRolledBack
	case types.ErrCodeXAER_NOTA:
		if operation == PhaseTwoRollback {
			return PhaseTwoAlreadyRolledBack
		}
		return PhaseTwoRetryable
	case types.ErrCodeXAER_INVAL, types.ErrCodeXAER_OUTSIDE:
		return PhaseTwoUnretryable
	default:
		return PhaseTwoRetryable
	}
}

// MysqlXAConn implements XAResource for MySQL using native XA SQL statements.
type MysqlXAConn struct {
	driver.Conn
}

func (c *MysqlXAConn) Commit(ctx context.Context, xid string, onePhase bool) error {
	log.Infof("xa branch commit, xid %s", xid)

	var sb strings.Builder
	sb.WriteString("XA COMMIT ")
	sb.WriteString("'")
	sb.WriteString(xid)
	sb.WriteString("'")
	if onePhase {
		sb.WriteString(" ONE PHASE")
	}

	conn, _ := c.Conn.(driver.ExecerContext)
	_, err := conn.ExecContext(ctx, sb.String(), nil)
	if err != nil {
		log.Errorf("xa branch commit failed, xid %s, err %v", xid, err)
	}
	return err
}

func (c *MysqlXAConn) End(ctx context.Context, xid string, flags int) error {
	log.Infof("xa branch end, xid %s", xid)

	var sb strings.Builder
	sb.WriteString("XA END ")
	sb.WriteString("'")
	sb.WriteString(xid)
	sb.WriteString("'")

	switch flags {
	case TMSuccess:
		break
	case TMSuspend:
		sb.WriteString(" SUSPEND")
		break
	case TMFail:
		break
	default:
		return errors.New("invalid arguments")
	}

	conn, _ := c.Conn.(driver.ExecerContext)
	_, err := conn.ExecContext(ctx, sb.String(), nil)
	if err != nil {
		log.Errorf("xa branch end failed, xid %s, err %v", xid, err)
	}
	return err
}

func (c *MysqlXAConn) Forget(ctx context.Context, xid string) error {
	// mysql doesn't support this
	return errors.New("mysql doesn't support this")
}

func (c *MysqlXAConn) GetTransactionTimeout() time.Duration {
	return 0
}

// IsSameRM is called to determine if the resource manager instance represented by the target object
// is the same as the resource manager instance represented by the parameter xares.
func (c *MysqlXAConn) IsSameRM(ctx context.Context, xares XAResource) bool {
	// todo: the fn depends on the driver.Conn, but it doesn't support
	return false
}

func (c *MysqlXAConn) XAPrepare(ctx context.Context, xid string) error {
	log.Infof("xa branch prepare, xid %s", xid)

	var sb strings.Builder
	sb.WriteString("XA PREPARE ")
	sb.WriteString("'")
	sb.WriteString(xid)
	sb.WriteString("'")

	conn, _ := c.Conn.(driver.ExecerContext)
	_, err := conn.ExecContext(ctx, sb.String(), nil)
	if err != nil {
		log.Errorf("xa branch prepare failed, xid %s, err %v", xid, err)
	}
	return err
}

// Recover Obtains a list of prepared transaction branches from a resource manager.
// The transaction manager calls this method during recovery to obtain the list of transaction branches
// that are currently in prepared or heuristically completed states.
func (c *MysqlXAConn) Recover(ctx context.Context, flag int) (xids []string, err error) {
	startRscan := (flag & TMStartRScan) > 0
	endRscan := (flag & TMEndRScan) > 0

	if !startRscan && !endRscan && flag != TMNoFlags {
		return nil, errors.New("invalid arguments")
	}

	if !startRscan {
		return nil, nil
	}

	conn := c.Conn.(driver.QueryerContext)
	res, err := conn.QueryContext(ctx, "XA RECOVER", nil)
	if err != nil {
		return nil, err
	}
	defer res.Close()

	dest := make([]driver.Value, 4)
	for {
		if err = res.Next(dest); err != nil {
			if err == io.EOF {
				return xids, nil
			}
			return nil, err
		}

		// The driver reads a text-protocol result set with
		// readLengthEncodedString, so every column arrives as []byte; only a
		// mock hands back a string.
		switch v := dest[3].(type) {
		case string:
			xids = append(xids, v)
		case []byte:
			xids = append(xids, string(v))
		default:
			return nil, errors.New("the protocol of XA RECOVER statement is error")
		}
	}
}

func (c *MysqlXAConn) Rollback(ctx context.Context, xid string) error {
	log.Infof("xa branch rollback, xid %s", xid)

	var sb strings.Builder
	sb.WriteString("XA ROLLBACK ")
	sb.WriteString("'")
	sb.WriteString(xid)
	sb.WriteString("'")

	conn, _ := c.Conn.(driver.ExecerContext)
	_, err := conn.ExecContext(ctx, sb.String(), nil)
	if err != nil {
		log.Errorf("xa branch rollback failed, xid %s, err %v", xid, err)
	}
	return err
}

func (c *MysqlXAConn) SetTransactionTimeout(duration time.Duration) bool {
	return false
}

func (c *MysqlXAConn) Start(ctx context.Context, xid string, flags int) error {
	log.Infof("xa branch start, xid %s", xid)

	var sb strings.Builder
	sb.WriteString("XA START ")
	sb.WriteString("'")
	sb.WriteString(xid)
	sb.WriteString("'")

	switch flags {
	case TMJoin:
		sb.WriteString(" JOIN")
		break
	case TMResume:
		sb.WriteString(" RESUME")
		break
	case TMNoFlags:
		break
	default:
		return errors.New("invalid arguments")
	}

	conn, _ := c.Conn.(driver.ExecerContext)
	_, err := conn.ExecContext(ctx, sb.String(), nil)
	if err != nil {
		log.Errorf("xa branch start failed, xid %s, err %v", xid, err)
	}
	return err
}
