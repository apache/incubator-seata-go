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

package tcc

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/agiledragon/gomonkey/v2"

	gostnet "github.com/dubbogo/gost/net"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/constant"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"

	"seata.apache.org/seata-go/v2/pkg/rm"
	"seata.apache.org/seata-go/v2/pkg/rm/remoting/getty"
	"seata.apache.org/seata-go/v2/pkg/tm"
	"seata.apache.org/seata-go/v2/pkg/util/log"

	//"github.com/apache/seata-go/sample/tcc/dubbo/client/service"
	testdata2 "seata.apache.org/seata-go/v2/testdata"
)

var (
	testTccServiceProxy *TCCServiceProxy
	testBranchID        = int64(121324345353)
	names               []interface{}
	values              = make([]reflect.Value, 0, 2)
)

type UserProvider struct {
	Prepare       func(ctx context.Context, params ...interface{}) (bool, error)                           `seataTwoPhaseAction:"prepare" seataTwoPhaseServiceName:"TwoPhaseDemoService"`
	Commit        func(ctx context.Context, businessActionContext *tm.BusinessActionContext) (bool, error) `seataTwoPhaseAction:"commit"`
	Rollback      func(ctx context.Context, businessActionContext *tm.BusinessActionContext) (bool, error) `seataTwoPhaseAction:"rollback"`
	GetActionName func() string
}

func InitMock() {
	log.Init()
	var (
		registerResource = func(_ *TCCServiceProxy) error {
			return nil
		}
		prepare = func(_ *TCCServiceProxy, ctx context.Context, params interface{}) (interface{}, error) {
			return nil, nil
		}
	)
	log.Infof("run init mock")
	gomonkey.ApplyMethod(reflect.TypeOf(testTccServiceProxy), "RegisterResource", registerResource)
	gomonkey.ApplyMethod(reflect.TypeOf(testTccServiceProxy), "Prepare", prepare)
	testTccServiceProxy, _ = NewTCCServiceProxy(GetTestTwoPhaseService())
}

func TestMain(m *testing.M) {
	rm.SetRMRemotingInstance(&getty.GettyRMRemoting{})
	InitMock()
	code := m.Run()
	os.Exit(code)
}

func TestInitActionContext(t *testing.T) {
	param := struct {
		name  string `tccParam:"name"`
		Age   int64  `tccParam:""`
		Addr  string `tccParam:"addr"`
		Job   string `tccParam:"-"`
		Class string
		Other []int8 `tccParam:"Other"`
	}{
		name:  "Jack",
		Age:   20,
		Addr:  "Earth",
		Job:   "Dor",
		Class: "1-2",
		Other: []int8{1, 2, 3},
	}

	now := time.Now()
	p := gomonkey.ApplyFunc(time.Now, func() time.Time {
		return now
	})
	defer p.Reset()
	result := testTccServiceProxy.initActionContext(param)
	localIp, _ := gostnet.GetLocalIP()
	assert.Equal(t, map[string]interface{}{
		"addr":                   "Earth",
		"Other":                  []int8{1, 2, 3},
		constant.ActionStartTime: now.UnixNano() / 1e6,
		constant.PrepareMethod:   "Prepare",
		constant.CommitMethod:    "Commit",
		constant.RollbackMethod:  "Rollback",
		constant.ActionName:      testdata2.ActionName,
		constant.HostName:        localIp,
	}, result)
}

func TestGetActionContextParameters(t *testing.T) {
	param := struct {
		name  string `tccParam:"name"`
		Age   int64  `tccParam:""`
		Addr  string `tccParam:"addr"`
		Job   string `tccParam:"-"`
		Class string
		Other []int8 `tccParam:"Other"`
	}{
		name:  "Jack",
		Age:   20,
		Addr:  "Earth",
		Job:   "Dor",
		Class: "1-2",
		Other: []int8{1, 2, 3},
	}

	result := testTccServiceProxy.getActionContextParameters(param)
	assert.Equal(t, map[string]interface{}{
		"addr":  "Earth",
		"Other": []int8{1, 2, 3},
	}, result)
}

func TestTCCParameterTypes(t *testing.T) {
	type order struct {
		ID int `tccParam:"orderId"`
	}
	value := order{ID: 42}
	ptr := &value
	tests := []struct {
		name       string
		param      interface{}
		wantStruct bool
	}{
		{"nil", nil, false},
		{"typed nil", (*order)(nil), false},
		{"int pointer", new(int), false},
		{"nil int pointer", (*int)(nil), false},
		{"double pointer", &ptr, false},
		{"nil inner pointer", new(*order), false},
		{"nil outer pointer", (**order)(nil), false},
		{"struct", value, true},
		{"struct pointer", ptr, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok, _, _ := obtainStructValueType(tt.param)
			assert.Equal(t, tt.wantStruct, ok)

			want := map[string]interface{}{}
			if tt.wantStruct {
				want["orderId"] = value.ID
			}
			assert.Equal(t, want, testTccServiceProxy.getActionContextParameters(tt.param))
			assert.Equal(t, &tm.BusinessActionContext{}, testTccServiceProxy.getOrCreateBusinessActionContext(tt.param))
		})
	}
}

func TestGetOrCreateBusinessActionContext(t *testing.T) {
	tests := []struct {
		param interface{}
		want  tm.BusinessActionContext
	}{
		{
			param: nil,
			want:  tm.BusinessActionContext{},
		},
		{
			param: (*tm.BusinessActionContext)(nil),
			want:  tm.BusinessActionContext{},
		},
		{
			param: struct{ Context *tm.BusinessActionContext }{},
			want:  tm.BusinessActionContext{},
		},
		{
			param: struct{ context *tm.BusinessActionContext }{
				context: &tm.BusinessActionContext{Xid: "private"},
			},
			want: tm.BusinessActionContext{},
		},
		{
			param: tm.BusinessActionContext{
				ActionContext: map[string]interface{}{
					"name": "Jack",
					"age":  12,
				},
			},
			want: tm.BusinessActionContext{
				ActionContext: map[string]interface{}{
					"name": "Jack",
					"age":  12,
				},
			},
		},
		{
			param: &tm.BusinessActionContext{
				ActionContext: map[string]interface{}{
					"name": "Jack",
					"age":  13,
				},
			},
			want: tm.BusinessActionContext{
				ActionContext: map[string]interface{}{
					"name": "Jack",
					"age":  13,
				},
			},
		},
		{
			param: struct {
				Context *tm.BusinessActionContext
			}{
				Context: &tm.BusinessActionContext{
					ActionContext: map[string]interface{}{
						"name": "Jack",
						"age":  14,
					},
				},
			},
			want: tm.BusinessActionContext{
				ActionContext: map[string]interface{}{
					"name": "Jack",
					"age":  14,
				},
			},
		},
		{
			param: struct {
				Context tm.BusinessActionContext
			}{
				Context: tm.BusinessActionContext{
					ActionContext: map[string]interface{}{
						"name": "Jack",
						"age":  12,
					},
				},
			},
			want: tm.BusinessActionContext{
				ActionContext: map[string]interface{}{
					"name": "Jack",
					"age":  12,
				},
			},
		},
		{
			param: struct {
				context tm.BusinessActionContext
			}{
				context: tm.BusinessActionContext{
					ActionContext: map[string]interface{}{
						"name": "Jack",
						"age":  12,
					},
				},
			},
			want: tm.BusinessActionContext{},
		},
	}

	for _, tt := range tests {
		result := testTccServiceProxy.getOrCreateBusinessActionContext(tt.param)
		assert.Equal(t, &tt.want, result)
	}
}

func TestRegisteBranch(t *testing.T) {
	type order struct {
		Context *tm.BusinessActionContext
		Backup  *tm.BusinessActionContext
		ID      int `tccParam:"orderId"`
	}
	existing := &tm.BusinessActionContext{
		ActionContext: map[string]interface{}{"reservationId": "res-123", "orderId": 1},
	}
	tests := []struct {
		name             string
		param            interface{}
		wantOrderID      interface{}
		wantContext      *tm.BusinessActionContext
		wantMarshalError bool
	}{
		{name: "nil"},
		{name: "typed nil", param: (*order)(nil)},
		{name: "int pointer", param: new(int)},
		{name: "double pointer", param: new(*order)},
		{name: "nil context", param: &order{ID: 42}, wantOrderID: 42},
		{
			name:        "nil context before valid context",
			param:       &order{Backup: existing, ID: 42},
			wantOrderID: 42,
			wantContext: existing,
		},
		{
			name: "unserializable backup context",
			param: &order{Backup: &tm.BusinessActionContext{
				ActionContext: map[string]interface{}{"invalid": make(chan int)},
			}},
			wantMarshalError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var requests []rm.BranchRegisterParam
			branchRegister := func(_ *getty.GettyRMRemoting, param rm.BranchRegisterParam) (int64, error) {
				requests = append(requests, param)
				return testBranchID, nil
			}
			patches := gomonkey.ApplyMethod(reflect.TypeOf(rm.GetRMRemotingInstance()), "BranchRegister", branchRegister)
			defer patches.Reset()

			ctx := testdata2.GetTestContext()
			// TestMain replaces Prepare, so exercise the branch registration path directly.
			err := testTccServiceProxy.registeBranch(ctx, tt.param)
			if tt.wantMarshalError {
				var marshalErr *json.UnsupportedTypeError
				assert.ErrorAs(t, err, &marshalErr)
				assert.Empty(t, requests)
				assert.Nil(t, tm.GetBusinessActionContext(ctx))
				return
			}
			require.NoError(t, err)
			require.Len(t, requests, 1)
			bac := tm.GetBusinessActionContext(ctx)
			require.NotNil(t, bac)
			assert.Equal(t, testdata2.TestXid, bac.Xid)
			assert.Equal(t, testBranchID, bac.BranchId)
			assert.Equal(t, testdata2.ActionName, bac.ActionName)
			assert.Equal(t, testdata2.ActionName, bac.ActionContext[constant.ActionName])
			assert.Equal(t, tt.wantOrderID, bac.ActionContext["orderId"])
			if tt.wantContext != nil {
				assert.Same(t, tt.wantContext, bac)
				req := requests[0]
				manager := &TCCResourceManager{}
				restored, err := manager.getBusinessActionContext(req.Xid, testBranchID, req.ResourceId, []byte(req.ApplicationData))
				require.NoError(t, err)
				assert.Equal(t, "res-123", restored.ActionContext["reservationId"])
				assert.EqualValues(t, tt.wantOrderID, restored.ActionContext["orderId"])
			}
		})
	}
}

func TestNewTCCServiceProxy(t *testing.T) {
	type args struct {
		service interface{}
	}

	userProvider := &UserProvider{}
	args1 := args{service: userProvider}
	args2 := args{service: userProvider}

	twoPhaseAction1, _ := rm.ParseTwoPhaseAction(userProvider)
	twoPhaseAction2, _ := rm.ParseTwoPhaseAction(userProvider)

	tests := []struct {
		name    string
		args    args
		want    *TCCServiceProxy
		wantErr assert.ErrorAssertionFunc
	}{
		{
			"test1", args1, &TCCServiceProxy{
				TCCResource: &TCCResource{
					ResourceGroupId: "DEFAULT",
					AppName:         "seata-go-mock-app-name",
					TwoPhaseAction:  twoPhaseAction1,
				},
			}, assert.NoError,
		},
		{
			"test2", args2, &TCCServiceProxy{
				TCCResource: &TCCResource{
					ResourceGroupId: "DEFAULT",
					AppName:         "seata-go-mock-app-name",
					TwoPhaseAction:  twoPhaseAction2,
				},
			}, assert.NoError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewTCCServiceProxy(tt.args.service)
			if !tt.wantErr(t, err, fmt.Sprintf("NewTCCServiceProxy(%v)", tt.args.service)) {
				return
			}
			assert.Equalf(t, tt.want, got, "NewTCCServiceProxy(%v)", tt.args.service)
		})
	}
}

func TestTCCGetTransactionInfo(t1 *testing.T) {
	type fields struct {
		referenceName        string
		registerResourceOnce sync.Once
		TCCResource          *TCCResource
	}

	userProvider := &UserProvider{}
	twoPhaseAction1, _ := rm.ParseTwoPhaseAction(userProvider)

	tests := struct {
		name   string
		fields fields
		want   tm.GtxConfig
	}{
		"test1",
		fields{
			referenceName:        "test1",
			registerResourceOnce: sync.Once{},
			TCCResource: &TCCResource{
				ResourceGroupId: "default1",
				AppName:         "app1",
				TwoPhaseAction:  twoPhaseAction1,
			},
		},
		tm.GtxConfig{Name: "TwoPhaseDemoService", Timeout: time.Second * 10, Propagation: 0, LockRetryInternal: 0, LockRetryTimes: 0},
	}

	t1.Run(tests.name, func(t1 *testing.T) {
		t := &TCCServiceProxy{
			referenceName:        tests.fields.referenceName,
			registerResourceOnce: sync.Once{},
			TCCResource:          tests.fields.TCCResource,
		}
		assert.Equalf(t1, tests.want, t.GetTransactionInfo(), "GetTransactionInfo()")
	})
}

func GetTestTwoPhaseService() rm.TwoPhaseInterface {
	return &testdata2.TestTwoPhaseService{}
}

func TestReportActionContext(t *testing.T) {
	var capturedParam rm.BranchReportParam
	patches := gomonkey.ApplyMethod(reflect.TypeOf(rm.GetRMRemotingInstance()), "BranchReport", func(_ *getty.GettyRMRemoting, param rm.BranchReportParam) error {
		capturedParam = param
		return nil
	})
	defer patches.Reset()

	bac := &tm.BusinessActionContext{
		Xid:      "xid-report-1",
		BranchId: 1001,
		ActionContext: map[string]interface{}{
			"msgId": "msg-001",
			"topic": "test-topic",
		},
	}

	err := testTccServiceProxy.reportActionContext(context.Background(), bac)
	require.NoError(t, err)
	assert.Equal(t, "xid-report-1", capturedParam.Xid)
	assert.Equal(t, int64(1001), capturedParam.BranchId)
	assert.Equal(t, branch.BranchTypeTCC, capturedParam.BranchType)
	assert.EqualValues(t, branch.BranchStatusRegistered, capturedParam.Status)

	var appData map[string]interface{}
	err = json.Unmarshal([]byte(capturedParam.ApplicationData), &appData)
	require.NoError(t, err)
	actionCtx, ok := appData["actionContext"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "msg-001", actionCtx["msgId"])
	assert.Equal(t, "test-topic", actionCtx["topic"])
}

func TestReportActionContext_BranchReportFails(t *testing.T) {
	patches := gomonkey.ApplyMethod(reflect.TypeOf(rm.GetRMRemotingInstance()), "BranchReport", func(_ *getty.GettyRMRemoting, param rm.BranchReportParam) error {
		return fmt.Errorf("network error")
	})
	defer patches.Reset()

	bac := &tm.BusinessActionContext{
		Xid:      "xid-report-2",
		BranchId: 1002,
		ActionContext: map[string]interface{}{
			"key": "value",
		},
	}

	err := testTccServiceProxy.reportActionContext(context.Background(), bac)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "report updated ActionContext failed")
}
