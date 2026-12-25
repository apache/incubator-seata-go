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

package expr

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCelExpressionFactory(t *testing.T) {
	factory := NewCELExpressionFactory()
	expression := factory.CreateExpression("'Hello' + ' World!'")
	value := expression.Value(nil)
	assert.Equal(t, "Hello World!", value, "Expected 'Hello World!'")
}

func TestCelExpressionFactory_InvalidExpression(t *testing.T) {
	// "a" is not declared, only "elContext" is.
	for _, content := range []string{"a", "elContext.", ""} {
		t.Run(content, func(t *testing.T) {
			expression := NewCELExpressionFactory().CreateExpression(content)
			assert.IsType(t, &ErrorExpression{}, expression)
			assert.NotPanics(t, func() {
				assert.Equal(t, content, expression.ExpressionString())
				assert.Error(t, expression.Value(nil).(error))
			})
		})
	}
}

func TestCelExpressionFactory_Concurrent(t *testing.T) {
	factory := NewCELExpressionFactory()
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		content := strconv.Itoa(i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.Equal(t, content, factory.CreateExpression(content).ExpressionString())
		}()
	}
	wg.Wait()
}
