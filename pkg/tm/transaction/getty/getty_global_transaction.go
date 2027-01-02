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

package getty

import (
	"context"
	"fmt"
	"time"

	"seata.apache.org/seata-go/v2/pkg/protocol/message"
	remotinggetty "seata.apache.org/seata-go/v2/pkg/remoting/getty"
	"seata.apache.org/seata-go/v2/pkg/tm"
	"seata.apache.org/seata-go/v2/pkg/tm/transaction/endphase"
	"seata.apache.org/seata-go/v2/pkg/util/backoff"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

// RemotingClient is the part of the Getty remoting client used by the global
// transaction manager.
type RemotingClient interface {
	SendSyncRequest(msg interface{}) (interface{}, error)
}

type GettyGlobalTransactionManager struct {
	remotingClient RemotingClient
}

// NewGettyGlobalTransactionManager creates a manager backed by remotingClient.
// A nil client retains the zero-value manager's production behavior.
func NewGettyGlobalTransactionManager(remotingClient RemotingClient) *GettyGlobalTransactionManager {
	return &GettyGlobalTransactionManager{remotingClient: remotingClient}
}

func (g *GettyGlobalTransactionManager) client() RemotingClient {
	if g.remotingClient != nil {
		return g.remotingClient
	}
	return remotinggetty.GetGettyRemotingClient()
}

// Begin a global transaction with given timeout and given name.
func (g *GettyGlobalTransactionManager) Begin(ctx context.Context, timeout time.Duration) error {
	req := message.GlobalBeginRequest{
		TransactionName: tm.GetTxName(ctx),
		Timeout:         timeout,
	}
	res, err := g.client().SendSyncRequest(req)
	if err != nil {
		log.Errorf("GlobalBeginRequest  error %v", err)
		return err
	}
	if res == nil || res.(message.GlobalBeginResponse).ResultCode == message.ResultCodeFailed {
		log.Errorf("GlobalBeginRequest result is empty or result code is failed, res %v", res)
		return fmt.Errorf("GlobalBeginRequest result is empty or result code is failed.")
	}
	log.Infof("GlobalBeginRequest success, res %v", res)

	tm.SetXID(ctx, res.(message.GlobalBeginResponse).Xid)
	return nil
}

// Commit the global transaction.
func (g *GettyGlobalTransactionManager) Commit(ctx context.Context, gtr *tm.GlobalTransaction) error {
	if tm.IsTimeout(ctx) {
		log.Infof("Rollback: tm detected timeout in global gtr %s", gtr.Xid)
		rollbackManager := tm.GetGlobalTransactionManager()
		if g.remotingClient != nil {
			rollbackManager = g
		}
		if err := rollbackManager.Rollback(ctx, gtr); err != nil {
			log.Errorf("Rollback transaction failed, error: %v in global gtr % s", err, gtr.Xid)
			return err
		}
		return nil
	}
	if gtr.TxRole != tm.Launcher {
		log.Infof("Ignore Commit(): just involved in global gtr %s", gtr.Xid)
		return nil
	}
	if gtr.Xid == "" {
		return fmt.Errorf("Commit xid should not be empty")
	}

	bf := backoff.New(ctx, backoff.Config{
		MaxRetries: tm.GetTmConfig().CommitRetryCount,
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 200 * time.Millisecond,
	})

	req := message.GlobalCommitRequest{
		AbstractGlobalEndRequest: message.AbstractGlobalEndRequest{Xid: gtr.Xid},
	}
	var res interface{}
	var err error
	for bf.Ongoing() {
		if res, err = g.client().SendSyncRequest(req); err == nil {
			break
		}
		log.Warnf("send global commit request failed, xid %s, error %v", gtr.Xid, err)
		bf.Wait()
	}

	if endErr := endphase.Err(ctx, err, bf.Err(), res); endErr != nil {
		log.Warnf("send global commit request failed, xid %s, error %v", gtr.Xid, endErr)
		return endErr
	}

	resp, ok := res.(message.GlobalCommitResponse)
	if !ok {
		endErr := endphase.UnexpectedResponse("global commit", res)
		log.Warnf("send global commit request failed, xid %s, error %v", gtr.Xid, endErr)
		return endErr
	}

	if resp.ResultCode != message.ResultCodeSuccess {
		endErr := endphase.RejectedResponse("global commit", resp.Msg)
		log.Warnf("send global commit request failed, xid %s, error %v", gtr.Xid, endErr)
		return endErr
	}

	log.Infof("send global commit request success, xid %s", gtr.Xid)
	gtr.TxStatus = resp.GlobalStatus

	return nil
}

// Rollback the global transaction.
func (g *GettyGlobalTransactionManager) Rollback(ctx context.Context, gtr *tm.GlobalTransaction) error {
	if gtr.TxRole != tm.Launcher {
		log.Infof("Ignore Rollback(): just involved in global gtr %s", gtr.Xid)
		return nil
	}
	if gtr.Xid == "" {
		return fmt.Errorf("Rollback xid should not be empty")
	}

	bf := backoff.New(ctx, backoff.Config{
		MaxRetries: tm.GetTmConfig().RollbackRetryCount,
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 200 * time.Millisecond,
	})

	var res interface{}
	req := message.GlobalRollbackRequest{
		AbstractGlobalEndRequest: message.AbstractGlobalEndRequest{Xid: gtr.Xid},
	}

	var err error
	for bf.Ongoing() {
		if res, err = g.client().SendSyncRequest(req); err == nil {
			break
		}
		log.Errorf("GlobalRollbackRequest rollback failed, xid %s, error %v", gtr.Xid, err)
		bf.Wait()
	}

	if endErr := endphase.Err(ctx, err, bf.Err(), res); endErr != nil {
		log.Errorf("GlobalRollbackRequest rollback failed, xid %s, error %v", gtr.Xid, endErr)
		return endErr
	}

	resp, ok := res.(message.GlobalRollbackResponse)
	if !ok {
		endErr := endphase.UnexpectedResponse("global rollback", res)
		log.Errorf("GlobalRollbackRequest rollback failed, xid %s, error %v", gtr.Xid, endErr)
		return endErr
	}

	if resp.ResultCode != message.ResultCodeSuccess {
		endErr := endphase.RejectedResponse("global rollback", resp.Msg)
		log.Errorf("GlobalRollbackRequest rollback failed, xid %s, error %v", gtr.Xid, endErr)
		return endErr
	}

	log.Infof("GlobalRollbackRequest rollback success, xid %s,", gtr.Xid)
	gtr.TxStatus = resp.GlobalStatus

	return nil
}

// GlobalReport reports the final status of the global transaction to the TC.
func (g *GettyGlobalTransactionManager) GlobalReport(ctx context.Context, gtr *tm.GlobalTransaction) (interface{}, error) {
	if gtr == nil || gtr.Xid == "" {
		return nil, fmt.Errorf("GlobalReport xid should not be empty")
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	req := message.GlobalReportRequest{
		AbstractGlobalEndRequest: message.AbstractGlobalEndRequest{Xid: gtr.Xid},
		GlobalStatus:             gtr.TxStatus,
	}

	res, err := g.client().SendSyncRequest(req)
	if endErr := endphase.Err(ctx, err, nil, res); endErr != nil {
		log.Warnf("send global report request failed, xid %s, error %v", gtr.Xid, endErr)
		return nil, endErr
	}

	resp, ok := res.(message.GlobalReportResponse)
	if !ok {
		endErr := endphase.UnexpectedResponse("global report", res)
		log.Warnf("send global report request failed, xid %s, error %v", gtr.Xid, endErr)
		return nil, endErr
	}

	if resp.ResultCode != message.ResultCodeSuccess {
		endErr := endphase.RejectedResponse("global report", resp.Msg)
		log.Warnf("send global report request failed, xid %s, error %v", gtr.Xid, endErr)
		return nil, endErr
	}

	log.Infof("send global report request success, xid %s, status %v", gtr.Xid, gtr.TxStatus)
	return resp, nil
}
