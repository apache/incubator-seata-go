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
	"fmt"
	"strings"
	"sync"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/constant"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/expr"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/process_ctrl"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/state"
)

func CreateInputParams(processContext process_ctrl.ProcessContext, expressionResolver expr.ExpressionResolver,
	stateInstance *statelang.StateInstanceImpl, serviceTaskState *state.AbstractTaskState, variablesFrom any) ([]any, error) {
	inputAssignments := serviceTaskState.Input()
	if len(inputAssignments) == 0 {
		return inputAssignments, nil
	}

	inputExpressions := serviceTaskState.InputExpressions()
	if len(inputExpressions) == 0 {
		lock := processContext.GetVariable(constant.VarNameProcessContextMutexLock).(*sync.Mutex)
		lock.Lock()
		defer lock.Unlock()
		inputExpressions = serviceTaskState.InputExpressions()
		if len(inputExpressions) == 0 {
			inputExpressions = make([]any, 0, len(inputAssignments))

			for _, assignment := range inputAssignments {
				value, err := CreateValueExpression(expressionResolver, assignment)
				if err != nil {
					return nil, err
				}
				inputExpressions = append(inputExpressions, value)
			}
			serviceTaskState.SetInputExpressions(inputExpressions)
		}
	}
	inputValues := make([]any, 0, len(inputExpressions))
	for _, valueExpression := range inputExpressions {
		value, err := GetValue(valueExpression, variablesFrom, stateInstance)
		if err != nil {
			return nil, err
		}
		inputValues = append(inputValues, value)
	}

	return inputValues, nil
}

func CreateOutputParams(config engine.StateMachineConfig, expressionResolver expr.ExpressionResolver,
	serviceTaskState *state.AbstractTaskState, variablesFrom any) (map[string]any, error) {
	outputAssignments := serviceTaskState.Output()
	if len(outputAssignments) == 0 {
		return make(map[string]any, 0), nil
	}

	outputExpressions := serviceTaskState.OutputExpressions()
	if outputExpressions == nil {
		config.ComponentLock().Lock()
		defer config.ComponentLock().Unlock()
		outputExpressions = serviceTaskState.OutputExpressions()
		if outputExpressions == nil {
			outputExpressions = make(map[string]any, len(outputAssignments))
			for key, value := range outputAssignments {
				resolved, err := CreateValueExpression(expressionResolver, value)
				if err != nil {
					return nil, err
				}
				outputExpressions[key] = resolved
			}
			serviceTaskState.SetOutputExpressions(outputExpressions)
		}
	}
	outputValues := make(map[string]any, len(outputExpressions))
	for paramName := range outputExpressions {
		value, err := GetValue(outputExpressions[paramName], variablesFrom, nil)
		if err != nil {
			return nil, err
		}
		outputValues[paramName] = value
	}
	return outputValues, nil
}

func CreateValueExpression(expressionResolver expr.ExpressionResolver, paramAssignment any) (any, error) {
	switch v := paramAssignment.(type) {
	case expr.Expression:
		return v, nil
	case map[string]any:
		paramMap := make(map[string]any, len(v))
		for key, value := range v {
			resolved, err := CreateValueExpression(expressionResolver, value)
			if err != nil {
				return nil, err
			}
			paramMap[key] = resolved
		}
		return paramMap, nil
	case []any:
		paramList := make([]any, 0, len(v))
		for _, value := range v {
			resolved, err := CreateValueExpression(expressionResolver, value)
			if err != nil {
				return nil, err
			}
			paramList = append(paramList, resolved)
		}
		return paramList, nil
	case string:
		if !strings.HasPrefix(v, "$") {
			return v, nil
		}
		if resolver, ok := expressionResolver.(interface {
			ExpressionWithError(string) (expr.Expression, error)
		}); ok {
			return resolver.ExpressionWithError(v)
		}
		expression := expressionResolver.Expression(v)
		if expression == nil {
			return nil, fmt.Errorf("could not create expression %q", v)
		}
		return expression, nil
	default:
		return paramAssignment, nil
	}
}

func GetValue(valueExpression any, variablesFrom any, stateInstance statelang.StateInstance) (any, error) {
	switch v := valueExpression.(type) {
	case expr.Expression:
		value := v.Value(variablesFrom)
		if err, ok := value.(error); ok {
			return nil, err
		}
		if _, ok := v.(expr.SequenceExpression); value != nil && stateInstance != nil && stateInstance.BusinessKey() == "" && ok {
			stateInstance.SetBusinessKey(fmt.Sprintf("%v", value))
		}
		return value, nil
	case map[string]any:
		mapValue := make(map[string]any, len(v))
		for key, value := range v {
			resolved, err := GetValue(value, variablesFrom, stateInstance)
			if err != nil {
				return nil, err
			}
			if resolved != nil {
				mapValue[key] = resolved
			}
		}
		return mapValue, nil
	case []any:
		listValue := make([]any, 0, len(v))
		for i := range v {
			resolved, err := GetValue(v[i], variablesFrom, stateInstance)
			if err != nil {
				return nil, err
			}
			listValue = append(listValue, resolved)
		}
		return listValue, nil
	default:
		return valueExpression, nil
	}
}
