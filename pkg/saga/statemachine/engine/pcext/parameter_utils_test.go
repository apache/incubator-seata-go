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

package pcext_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/constant"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/config"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/expr"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/pcext"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/process_ctrl"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	stateimpl "seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/state"
)

func TestCreateInputParams_MissingClosingBrace(t *testing.T) {
	cfg, err := config.NewDefaultStateMachineConfig()
	require.NoError(t, err)

	processContext := process_ctrl.NewProcessContextImpl()
	processContext.SetVariable(constant.VarNameProcessContextMutexLock, &sync.Mutex{})
	task := stateimpl.NewAbstractTaskState()
	task.SetInput([]any{"$el{elContext.a}", "$el{elContext.a"})

	var params []any
	var inputErr error
	require.NotPanics(t, func() {
		params, inputErr = pcext.CreateInputParams(processContext, cfg.ExpressionResolver(), statelang.NewStateInstanceImpl(),
			task, map[string]any{"a": "value"})
	})
	require.ErrorContains(t, inputErr, "missing closing brace")
	require.Nil(t, params)
	require.Empty(t, task.InputExpressions())

	task.SetInput([]any{"$el{elContext.a}"})
	params, inputErr = pcext.CreateInputParams(processContext, cfg.ExpressionResolver(), statelang.NewStateInstanceImpl(),
		task, map[string]any{"a": "value"})
	require.NoError(t, inputErr)
	require.Equal(t, []any{"value"}, params)
}

func TestCreateInputParams_NestedExpressionError(t *testing.T) {
	cfg, err := config.NewDefaultStateMachineConfig()
	require.NoError(t, err)
	processContext := process_ctrl.NewProcessContextImpl()
	processContext.SetVariable(constant.VarNameProcessContextMutexLock, &sync.Mutex{})
	for _, expression := range []string{"$el{elContext.a", "$el{1 / 0}"} {
		task := stateimpl.NewAbstractTaskState()
		task.SetInput([]any{map[string]any{"items": []any{expression}}})
		values, inputErr := pcext.CreateInputParams(processContext, cfg.ExpressionResolver(), statelang.NewStateInstanceImpl(),
			task, map[string]any{"a": "value"})
		require.Error(t, inputErr)
		require.Nil(t, values)
	}
}

func TestCreateInputParams_ValidNilResult(t *testing.T) {
	cfg, err := config.NewDefaultStateMachineConfig()
	require.NoError(t, err)
	processContext := process_ctrl.NewProcessContextImpl()
	processContext.SetVariable(constant.VarNameProcessContextMutexLock, &sync.Mutex{})
	task := stateimpl.NewAbstractTaskState()
	task.SetInput([]any{nilResultExpression{}})
	values, err := pcext.CreateInputParams(processContext, cfg.ExpressionResolver(), statelang.NewStateInstanceImpl(),
		task, nil)
	require.NoError(t, err)
	require.Equal(t, []any{nil}, values)
}

type nilResultExpression struct{}

var _ expr.Expression = nilResultExpression{}

func (nilResultExpression) Value(any) any            { return nil }
func (nilResultExpression) SetValue(any, any)        {}
func (nilResultExpression) ExpressionString() string { return "nil" }

func TestCreateOutputParams_MissingClosingBrace(t *testing.T) {
	cfg, err := config.NewDefaultStateMachineConfig()
	require.NoError(t, err)
	for _, assignment := range []any{
		"$el{elContext.a",
		map[string]any{"items": []any{"$el{elContext.a"}},
	} {
		task := stateimpl.NewAbstractTaskState()
		task.SetOutput(map[string]any{"existing": assignment})
		values, err := pcext.CreateOutputParams(cfg, cfg.ExpressionResolver(), task, map[string]any{"a": "replacement"})
		require.ErrorContains(t, err, "missing closing brace")
		require.Nil(t, values)
		require.Empty(t, task.OutputExpressions())

		task.SetOutput(map[string]any{"existing": "$el{elContext.a}"})
		values, err = pcext.CreateOutputParams(cfg, cfg.ExpressionResolver(), task, map[string]any{"a": "replacement"})
		require.NoError(t, err)
		require.Equal(t, map[string]any{"existing": "replacement"}, values)
	}
}
