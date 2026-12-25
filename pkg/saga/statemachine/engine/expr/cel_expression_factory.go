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
	"fmt"
)

type CELExpressionFactory struct{}

// This is used to make sure that CELExpressionFactory implements ExpressionFactory
var _ ExpressionFactory = (*CELExpressionFactory)(nil)

// NewCELExpressionFactory creates a new instance of CELExpressionFactory
func NewCELExpressionFactory() *CELExpressionFactory {
	return &CELExpressionFactory{}
}

// CreateExpression creates a new instance of CELExpression.
// If the expression does not compile, it returns an ErrorExpression.
func (f *CELExpressionFactory) CreateExpression(expression string) Expression {
	celExpression, err := NewCELExpression(expression)
	if err != nil {
		return &ErrorExpression{
			err:           fmt.Errorf("invalid CEL expression %q: %w", expression, err),
			expressionStr: expression,
		}
	}
	return celExpression
}
