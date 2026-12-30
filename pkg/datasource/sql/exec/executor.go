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

package exec

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/parser"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

var (
	atExecutors = make(map[types.DBType]func() SQLExecutor)
	// ErrATExecutorBuilderNotRegistered indicates the db type has no AT executor root registered.
	ErrATExecutorBuilderNotRegistered = errors.New("at executor builder not registered")
)

// RegisterATExecutor AT executor
func RegisterATExecutor(dt types.DBType, builder func() SQLExecutor) {
	atExecutors[dt] = builder
}

type (
	CallbackWithNamedValue func(ctx context.Context, query string, args []driver.NamedValue) (types.ExecResult, error)

	CallbackWithValue func(ctx context.Context, query string, args []driver.Value) (types.ExecResult, error)

	SQLExecutor interface {
		Interceptors(interceptors []SQLHook)
		ExecWithNamedValue(ctx context.Context, execCtx *types.ExecContext, f CallbackWithNamedValue) (types.ExecResult, error)
		ExecWithValue(ctx context.Context, execCtx *types.ExecContext, f CallbackWithNamedValue) (types.ExecResult, error)
	}
)

// BuildExecutor use db type and transaction type to build an executor. the executor can
// add custom hook, and intercept the user's business sql to generate the undo log.
func BuildExecutor(dbType types.DBType, transactionMode types.TransactionMode, query string) (SQLExecutor, error) {
	// DM is XA-only in Seata-Go. In Local mode, legacy Query and prepared
	// statement paths still pass through BuildExecutor; route those calls directly
	// to the driver instead of requiring a nonexistent DM AT executor.
	if dbType == types.DBTypeDM && transactionMode == types.Local {
		return newXAExecutor(commonHook), nil
	}

	// Hook selection only needs the statement type. Table identities are bound
	// by the AT execution path before it reads metadata or builds images.
	parseContext, err := parser.ParseSQLForDB(query, dbType)
	if err != nil {
		// XA mode uses a pass-through executor and never needs the parsed statement:
		// two-phase commit is managed by the TC and no undo log is generated, so SQL
		// the shared parser cannot understand must still execute as-is instead of
		// erroring or falling back to an AT executor. This check must come before the
		// PostgreSQL fallback so XA mode is never routed to an AT executor.
		if transactionMode == types.XAMode {
			return newXAExecutor(commonHook), nil
		}
		if transactionMode == types.Local {
			// The executor has the context needed to decide whether global-lock
			// handling is required. Ordinary local SQL can execute unchanged.
			return newATExecutor(dbType, commonHook)
		}
		if dbType == types.DBTypePostgreSQL {
			// PostgreSQL local execution must remain pass-through even when the
			// shared parser cannot understand PostgreSQL-only syntax yet.
			return newATExecutor(dbType, nil)
		}
		return nil, err
	}

	hooks := make([]SQLHook, 0, 4)
	hooks = append(hooks, commonHook...)
	hooks = append(hooks, hookSolts[parseContext.SQLType]...)

	// For XA mode, use a plain executor without AT-specific hooks: XA transactions
	// don't need undo logs, they rely on the two-phase commit protocol managed by TC.
	if transactionMode == types.XAMode {
		return newXAExecutor(hooks), nil
	}

	return newATExecutor(dbType, hooks)
}

// newXAExecutor builds a pass-through executor for XA mode. It applies the given
// hooks but never wraps an AT executor, so no undo log is generated.
func newXAExecutor(hooks []SQLHook) SQLExecutor {
	e := &BaseExecutor{}
	e.Interceptors(hooks)
	return e
}

func newATExecutor(dbType types.DBType, hooks []SQLHook) (SQLExecutor, error) {
	builder, ok := atExecutors[dbType]
	if !ok || builder == nil {
		return nil, fmt.Errorf("%w: dbType=%d", ErrATExecutorBuilderNotRegistered, dbType)
	}

	e := builder()
	if e == nil {
		return nil, fmt.Errorf("%w: dbType=%d", ErrATExecutorBuilderNotRegistered, dbType)
	}
	e.Interceptors(hooks)
	return e, nil
}

type BaseExecutor struct {
	hooks []SQLHook
	ex    SQLExecutor
}

func (e *BaseExecutor) Interceptors(interceptors []SQLHook) {
	e.hooks = interceptors
}

func (e *BaseExecutor) ExecWithNamedValue(ctx context.Context, execCtx *types.ExecContext, f CallbackWithNamedValue) (types.ExecResult, error) {
	for i := range e.hooks {
		e.hooks[i].Before(ctx, execCtx)
	}

	defer func() {
		for i := range e.hooks {
			e.hooks[i].After(ctx, execCtx)
		}
	}()

	if e.ex != nil {
		return e.ex.ExecWithNamedValue(ctx, execCtx, f)
	}

	return f(ctx, execCtx.Query, execCtx.NamedValues)
}

// ExecWithValue
func (e *BaseExecutor) ExecWithValue(ctx context.Context, execCtx *types.ExecContext, f CallbackWithNamedValue) (types.ExecResult, error) {
	for i := range e.hooks {
		e.hooks[i].Before(ctx, execCtx)
	}

	defer func() {
		for i := range e.hooks {
			e.hooks[i].After(ctx, execCtx)
		}
	}()

	if e.ex != nil {
		return e.ex.ExecWithValue(ctx, execCtx, f)
	}

	nvargs := make([]driver.NamedValue, 0, len(execCtx.Values))
	for i, value := range execCtx.Values {
		nvargs = append(nvargs, driver.NamedValue{
			Value:   value,
			Ordinal: i,
		})
	}

	return f(ctx, execCtx.Query, nvargs)
}
