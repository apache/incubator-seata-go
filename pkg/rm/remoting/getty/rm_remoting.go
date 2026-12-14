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
	"fmt"
	"reflect"

	dubbogetty "github.com/apache/dubbo-getty"
	"seata.apache.org/seata-go/v2/pkg/protocol/connection"
	"seata.apache.org/seata-go/v2/pkg/protocol/message"
	"seata.apache.org/seata-go/v2/pkg/remoting/getty"
	"seata.apache.org/seata-go/v2/pkg/rm"
	"seata.apache.org/seata-go/v2/pkg/util/log"

	"github.com/pkg/errors"
)

var ErrBranchReportResponseFault = errors.New("branch report response fault")

type GettyRMRemoting struct {
	send func(interface{}) (interface{}, error)
}

// NewGettyRMRemoting allows a custom sender for requests on the default
// connection. The zero value uses the shared Getty client.
func NewGettyRMRemoting(send func(interface{}) (interface{}, error)) *GettyRMRemoting {
	return &GettyRMRemoting{send: send}
}

func (r *GettyRMRemoting) sendRequest(req interface{}) (interface{}, error) {
	if r.send != nil {
		return r.send(req)
	}
	return getty.GetGettyRemotingClient().SendSyncRequest(req)
}

// BranchRegister  Register branch of global transaction
func (r *GettyRMRemoting) BranchRegister(param rm.BranchRegisterParam) (int64, error) {
	request := message.BranchRegisterRequest{
		Xid:             param.Xid,
		LockKey:         param.LockKeys,
		ResourceId:      param.ResourceId,
		BranchType:      param.BranchType,
		ApplicationData: []byte(param.ApplicationData),
	}
	resp, err := r.sendRequest(request)
	if err != nil || resp == nil {
		log.Errorf("BranchRegister error: %v, res %v", err.Error(), resp)
		return 0, err
	}
	branchResp := resp.(message.BranchRegisterResponse)
	if branchResp.ResultCode == message.ResultCodeFailed {
		return 0, fmt.Errorf("Response %s", branchResp.Msg)
	}
	return branchResp.BranchId, nil
}

// BranchReport Report status of transaction branch
func (r *GettyRMRemoting) BranchReport(param rm.BranchReportParam) error {
	request := message.BranchReportRequest{
		Xid:             param.Xid,
		BranchId:        param.BranchId,
		Status:          param.Status,
		ApplicationData: []byte(param.ApplicationData),
		BranchType:      param.BranchType,
	}

	resp, err := r.sendRequest(request)
	if err != nil {
		log.Errorf("branch report request error: %+v", err)
		return err
	}

	if err = isReportSuccess(resp); err != nil {
		log.Errorf("BranchReport response error: %v, res %v", err.Error(), resp)
		return err
	}

	return nil
}

// LockQuery Query lock status of transaction branch
func (r *GettyRMRemoting) LockQuery(param rm.LockQueryParam) (bool, error) {
	req := message.GlobalLockQueryRequest{
		BranchRegisterRequest: message.BranchRegisterRequest{
			Xid:        param.Xid,
			LockKey:    param.LockKeys,
			ResourceId: param.ResourceId,
			BranchType: param.BranchType,
		},
	}
	res, err := r.sendRequest(req)
	if err != nil {
		log.Errorf("send lock query request error: {%#v}", err.Error())
		return false, err
	}

	if isQueryLockSuccess(res) {
		log.Infof("lock is lockable, lock %s", param.LockKeys)
		return true, nil
	}
	log.Infof("lock is unlockable, lock %s", param.LockKeys)
	return false, nil
}

func (r *GettyRMRemoting) RegisterResource(resource rm.Resource) error {
	return r.registerResource(resource, nil)
}

// RegisterResourceOnConnection registers a resource through the reconnected Getty session.
func (r *GettyRMRemoting) RegisterResourceOnConnection(resource rm.Resource, conn connection.Connection) error {
	if conn == nil {
		return fmt.Errorf("unexpected Getty connection type %T", conn)
	}
	session, ok := conn.(dubbogetty.Session)
	if !ok {
		return fmt.Errorf("unexpected Getty connection type %T", conn)
	}
	if isNilSession(session) || session.IsClosed() {
		return fmt.Errorf("Getty session for resource registration is closed")
	}
	return r.registerResource(resource, session)
}

func isNilSession(session dubbogetty.Session) bool {
	if session == nil {
		return true
	}

	value := reflect.ValueOf(session)
	switch value.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Ptr, reflect.Slice:
		return value.IsNil()
	default:
		return false
	}
}

func (r *GettyRMRemoting) registerResource(resource rm.Resource, session dubbogetty.Session) error {
	req := message.RegisterRMRequest{
		AbstractIdentifyRequest: message.AbstractIdentifyRequest{
			Version:                 "1.5.2",
			ApplicationId:           rm.GetRmConfig().ApplicationID,
			TransactionServiceGroup: rm.GetRmConfig().TxServiceGroup,
		},
		ResourceIds: resource.GetResourceId(),
	}
	res, err := r.sendSyncRequest(req, session)
	if err != nil {
		log.Errorf("RegisterResourceManager error: {%#v}", err.Error())
		return err
	}

	if isRegisterSuccess(res) {
		r.onRegisterRMSuccess(res.(message.RegisterRMResponse))
	} else {
		r.onRegisterRMFailure(res.(message.RegisterRMResponse))
	}
	return nil
}

func (r *GettyRMRemoting) sendSyncRequest(req message.RegisterRMRequest, session dubbogetty.Session) (interface{}, error) {
	if session == nil {
		return r.sendRequest(req)
	}
	return getty.GetGettyRemotingClient().SendSyncRequestOnSession(req, session)
}

func isQueryLockSuccess(response interface{}) bool {
	if res, ok := response.(message.GlobalLockQueryResponse); ok {
		return res.Lockable
	}
	return false
}

func isRegisterSuccess(response interface{}) bool {
	if res, ok := response.(message.RegisterRMResponse); ok {
		return res.Identified
	}
	return false
}

func isReportSuccess(response interface{}) error {
	if res, ok := response.(message.BranchReportResponse); ok {
		if res.ResultCode == message.ResultCodeFailed {
			return errors.New(res.Msg)
		}
	} else {
		return ErrBranchReportResponseFault
	}

	return nil
}

func (r *GettyRMRemoting) onRegisterRMSuccess(response message.RegisterRMResponse) {
	log.Infof("register RM success. response: %#v", response)
}

func (r *GettyRMRemoting) onRegisterRMFailure(response message.RegisterRMResponse) {
	log.Infof("register RM failure. response: %#v", response)
}

func (r *GettyRMRemoting) onRegisterTMSuccess(response message.RegisterTMResponse) {
	log.Infof("register TM success. response: %#v", response)
}

func (r *GettyRMRemoting) onRegisterTMFailure(response message.RegisterTMResponse) {
	log.Infof("register TM failure. response: %#v", response)
}
