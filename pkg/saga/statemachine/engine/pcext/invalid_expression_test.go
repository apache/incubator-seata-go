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
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/pcext"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/process_ctrl"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	stateimpl "seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/state"
)

func TestCreateInputParams_InvalidCELExpression(t *testing.T) {
	cfg, err := config.NewDefaultStateMachineConfig()
	require.NoError(t, err)

	processContext := process_ctrl.NewProcessContextImpl()
	processContext.SetVariable(constant.VarNameProcessContextMutexLock, &sync.Mutex{})
	task := stateimpl.NewAbstractTaskState()
	task.SetInput([]any{"$el{elContext.a}", "$el{a}"})

	var params []any
	require.NotPanics(t, func() {
		params = pcext.CreateInputParams(processContext, cfg.ExpressionResolver(), statelang.NewStateInstanceImpl(),
			task, map[string]any{"a": "value"})
	})
	require.Len(t, params, 2)
	require.Equal(t, "value", params[0])
	paramErr, ok := params[1].(error)
	require.True(t, ok)
	require.ErrorContains(t, paramErr, "undeclared reference to 'a'")
}
