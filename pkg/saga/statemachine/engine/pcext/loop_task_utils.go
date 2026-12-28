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

package pcext

import (
	"context"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/constant"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/process_ctrl"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/state"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

func GetLoopConfig(ctx context.Context, processContext process_ctrl.ProcessContext, currentState statelang.State) (state.Loop, error) {
	if !matchLoop(currentState) {
		return nil, nil
	}
	// Extract underlying AbstractTaskState pointer safely
	var task *state.AbstractTaskState
	switch s := currentState.(type) {
	case *state.ServiceTaskStateImpl:
		task = s.AbstractTaskState
	case *state.ScriptTaskStateImpl:
		task = s.AbstractTaskState
	case *state.SubStateMachineImpl:
		if s.ServiceTaskStateImpl != nil {
			task = s.ServiceTaskStateImpl.AbstractTaskState
		}
	default:
		return nil, nil
	}
	if task == nil || task.Loop() == nil {
		return nil, nil
	}

	loop := task.Loop()
	collectionName := loop.Collection()
	if collectionName == "" {
		return nil, nil
	}

	stateMachineInstance := processContext.GetVariable(constant.VarNameStateMachineInst).(statelang.StateMachineInstance)
	stateMachineConfig := processContext.GetVariable(constant.VarNameStateMachineConfig).(engine.StateMachineConfig)
	expression, err := CreateValueExpression(stateMachineConfig.ExpressionResolver(), collectionName)
	if err != nil {
		return nil, err
	}
	collection, err := GetValue(expression, stateMachineInstance.Context(), nil)
	if err != nil {
		return nil, err
	}
	if collection == nil {
		log.Warn("State [{}] loop collection param [{}] invalid", currentState.Name(), collectionName)
		return nil, nil
	}
	if collectionList, ok := collection.([]any); ok && len(collectionList) > 0 {
		current := GetCurrentLoopContextHolder(ctx, processContext, true)
		current.SetCollection(collection)
		return loop, nil
	}
	return nil, nil
}

func matchLoop(currentState statelang.State) bool {
	return currentState != nil && (constant.StateTypeServiceTask == currentState.Type() ||
		constant.StateTypeScriptTask == currentState.Type() || constant.StateTypeSubStateMachine == currentState.Type())
}
