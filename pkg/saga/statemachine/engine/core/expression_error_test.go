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

package core

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/config"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/invoker"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/parser"
)

type expressionErrorService struct {
	mu         sync.Mutex
	runCalls   int
	catchCalls int
}

func (s *expressionErrorService) Run(_ int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runCalls++
	return "called"
}

func (s *expressionErrorService) Catch() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.catchCalls++
	return "caught"
}

func (s *expressionErrorService) Calls() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.runCalls, s.catchCalls
}

func newExpressionErrorEngine(t *testing.T, definition string, opts ...config.Option) (*ProcessCtrlStateMachineEngine, *expressionErrorService) {
	t.Helper()
	cfg, err := config.NewDefaultStateMachineConfig(append([]config.Option{
		config.WithEnableAsync(false), config.WithStateMachineResources(nil),
	}, opts...)...)
	require.NoError(t, err)
	machine, err := parser.NewJSONStateMachineParser().Parse(definition)
	require.NoError(t, err)
	machine.SetTenantId(cfg.GetDefaultTenantId())
	machine.SetContent(definition)
	require.NoError(t, cfg.StateMachineRepository().RegistryStateMachine(machine))
	local, ok := cfg.ServiceInvokerManager().ServiceInvoker("local").(*invoker.LocalServiceInvoker)
	require.True(t, ok)
	service := &expressionErrorService{}
	local.RegisterService("expressionErrorService", service)
	return &ProcessCtrlStateMachineEngine{StateMachineConfig: cfg}, service
}

func TestMalformedInputRoutesCatchWithoutCallingService(t *testing.T) {
	const definition = `{
	  "Name": "MalformedInputCatch", "StartState": "Task",
	  "States": {
	    "Task": {"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Run", "Input":["$el{elContext.a"],
	      "Catch":[{"Exceptions":["missing closing brace"], "Next":"Caught"}], "Next":"Unexpected"},
	    "Caught": {"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Catch", "Next":"Done"},
	    "Unexpected": {"Type":"Succeed"}, "Done": {"Type":"Succeed"}
	  }
	}`
	engine, service := newExpressionErrorEngine(t, definition)
	instance, err := engine.Start(context.Background(), "MalformedInputCatch", "", map[string]any{"a": 3})
	require.NoError(t, err)
	runCalls, catchCalls := service.Calls()
	require.Zero(t, runCalls)
	require.Equal(t, 1, catchCalls)
	var taskStatus statelang.ExecutionStatus
	for _, state := range instance.StateList() {
		if state.Name() == "Task" {
			taskStatus = state.Status()
		}
	}
	require.Equal(t, statelang.FA, taskStatus)
}

func TestMalformedLoopStopsBeforeService(t *testing.T) {
	const definition = `{
	  "Name":"MalformedLoop", "StartState":"Begin",
	  "States": {
	    "Begin":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Catch", "Next":"Task"},
	    "Task":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Run", "Input":[1], "Loop":{"Collection":"$el{elContext.items"}, "Next":"Done"},
	    "Done":{"Type":"Succeed"}
	  }
	}`
	engine, service := newExpressionErrorEngine(t, definition)
	_, err := engine.Start(context.Background(), "MalformedLoop", "", map[string]any{"items": []any{1}})
	runCalls, _ := service.Calls()
	require.ErrorContains(t, err, "missing closing brace")
	require.Zero(t, runCalls)
}

func TestRouteErrorEndsStateMachine(t *testing.T) {
	const definition = `{
	  "Name":"RouteError", "StartState":"Begin",
	  "States": {
	    "Begin":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Catch", "Next":"Task"},
	    "Task":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Run", "Input":[1], "Loop":{"Collection":"$el{elContext.items"}, "Next":"Done"},
	    "Done":{"Type":"Succeed"}
	  }
	}`
	engine, service := newExpressionErrorEngine(t, definition, config.WithEnableAsync(true))
	callback := newAsyncTestCallback()
	_, err := engine.StartAsync(context.Background(), "RouteError", "", nil, callback)
	require.NoError(t, err)

	select {
	case <-callback.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("the state machine did not end after the route error")
	}
	require.ErrorContains(t, callback.Err(), "missing closing brace")
	require.Equal(t, statelang.FA, callback.Instance().Status())
	require.False(t, callback.Instance().IsRunning())
	runCalls, _ := service.Calls()
	require.Zero(t, runCalls)
}

func TestEmptyLoopCollectionKeepsNormalTask(t *testing.T) {
	for _, collection := range []string{"$el{null}", "$el{[]}"} {
		t.Run(collection, func(t *testing.T) {
			definition := fmt.Sprintf(`{
			  "Name":"EmptyLoop", "StartState":"Begin",
			  "States": {
			    "Begin":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
			      "ServiceMethod":"Catch", "Next":"Task"},
			    "Task":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
			      "ServiceMethod":"Run", "Input":[1], "Loop":{"Collection":%q}, "Next":"Done"},
			    "Done":{"Type":"Succeed"}
			  }
			}`, collection)
			engine, service := newExpressionErrorEngine(t, definition)
			_, err := engine.Start(context.Background(), "EmptyLoop", "", nil)
			require.NoError(t, err)
			runCalls, _ := service.Calls()
			require.Equal(t, 1, runCalls)
		})
	}
}

func TestMalformedOutputDoesNotReplayOverExistingVariable(t *testing.T) {
	const definition = `{
	  "Name":"MalformedOutput", "StartState":"Task",
	  "States": {
	    "Task":{"Type":"ServiceTask", "ServiceType":"local", "ServiceName":"expressionErrorService",
	      "ServiceMethod":"Run", "Output":{"existing":"$el{elContext.a"}, "Next":"Done"},
	    "Done":{"Type":"Succeed"}
	  }
	}`
	engine, _ := newExpressionErrorEngine(t, definition)
	machine, err := parser.NewJSONStateMachineParser().Parse(definition)
	require.NoError(t, err)
	instance := statelang.NewStateMachineInstanceImpl()
	instance.SetStateMachine(machine)
	instance.SetStartParams(map[string]any{"existing": "sentinel"})
	state := statelang.NewStateInstanceImpl()
	state.SetName("Task")
	state.SetOutputParams(map[string]any{"a": "replacement"})
	instance.PutState("task", state)

	values, err := engine.replayContextVariables(context.Background(), instance)
	require.Error(t, err)
	require.Nil(t, values)
	require.Equal(t, "sentinel", instance.StartParams()["existing"])
}
