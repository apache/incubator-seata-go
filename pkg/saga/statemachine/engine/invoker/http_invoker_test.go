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

package invoker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/state"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

func TestHTTPInvokerInvokeSucceedWithOutRetry(t *testing.T) {
	// create test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input []interface{}
		err := json.NewDecoder(r.Body).Decode(&input)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(input[0].(string)))
	}))
	defer server.Close()

	// create HTTP Invoker
	invoker := NewHTTPInvoker()
	client := NewHTTPClient("test", server.URL+"/", &http.Client{})
	invoker.RegisterClient("test", client)

	// invoke
	ctx := context.Background()
	values, err := invoker.Invoke(ctx, []any{"hello"}, newHTTPServiceTaskState())

	// verify
	assert.NoError(t, err)
	assert.NotNil(t, values)
	assert.Equal(t, "hello", values[0].Interface())
}

func TestHTTPInvokerInvokeWithRetry(t *testing.T) {
	attemptCount := 0
	// create test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attemptCount++
		if attemptCount < 2 {
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("fail"))
			return
		}
		var input []interface{}
		json.NewDecoder(r.Body).Decode(&input)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(input[0].(string)))
	}))
	defer server.Close()

	// create HTTP Invoker
	invoker := NewHTTPInvoker()
	client := NewHTTPClient("test", server.URL+"/", &http.Client{})
	invoker.RegisterClient("test", client)

	// invoker
	ctx := context.Background()
	values, err := invoker.Invoke(ctx, []any{"hello"}, newHTTPServiceTaskStateWithRetry())

	// verify
	assert.NoError(t, err)
	assert.NotNil(t, values)
	assert.Equal(t, "hello", values[0].Interface())
	assert.Equal(t, 2, attemptCount)
}

func TestHTTPInvokerInvokeFailedInRetry(t *testing.T) {
	// create test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("fail"))
	}))
	defer server.Close()

	// create HTTP Invoker
	invoker := NewHTTPInvoker()
	client := NewHTTPClient("test", server.URL+"/", &http.Client{})
	invoker.RegisterClient("test", client)

	// invoker
	ctx := context.Background()
	_, err := invoker.Invoke(ctx, []any{"hello"}, newHTTPServiceTaskStateWithRetry())

	// verify
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "not satisfy retry config")
		assert.NotContains(t, err.Error(), "interrupted by context")
	}
}

func TestHTTPInvokerAsyncInvoke(t *testing.T) {
	var called atomic.Bool
	// create test server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("success"))
	}))
	defer server.Close()

	// create HTTP Invoker
	invoker := NewHTTPInvoker()
	client := NewHTTPClient("test", server.URL+"/", &http.Client{})
	invoker.RegisterClient("test", client)

	// async invoke
	ctx := context.Background()
	taskState := newHTTPServiceTaskStateWithAsync()
	_, err := invoker.Invoke(ctx, []any{"hello"}, taskState)

	// verify
	assert.NoError(t, err)
	assert.Eventually(t, func() bool {
		return called.Load()
	}, 500*time.Millisecond, 10*time.Millisecond)
}

type retryRoundTripper func(*http.Request) (*http.Response, error)

func (f retryRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHTTPInvokerRetryCancellation(t *testing.T) {
	tests := []struct {
		name           string
		cancelBefore   bool
		deadline       bool
		transportError bool
		transportPanic bool
		contextError   bool
	}{
		{name: "already canceled", cancelBefore: true},
		{name: "cancel after HTTP failure"},
		{name: "cancel after transport failure", transportError: true},
		{name: "cancel after transport panic", transportPanic: true},
		{name: "transport returns cancellation", contextError: true},
		{name: "deadline during retry", deadline: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			baseContext, cancel := context.WithCancel(context.Background())
			defer cancel()
			var ctx context.Context = baseContext
			var deadlineContext *httpRetryDeadlineContext
			if tt.deadline {
				deadlineContext = &httpRetryDeadlineContext{
					Context: baseContext, waiting: make(chan struct{}),
				}
				ctx = deadlineContext
				captureHTTPRetryLogs(t, func() { deadlineContext.armed.Store(true) })
			}
			if tt.cancelBefore {
				cancel()
			}

			attempted := make(chan struct{})
			var attempts atomic.Int32
			transportErr := errors.New("fail")
			client := &http.Client{Transport: retryRoundTripper(func(req *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					close(attempted)
				}
				if tt.transportError {
					return nil, transportErr
				}
				if tt.contextError {
					cancel()
					return nil, ctx.Err()
				}
				if tt.transportPanic {
					panic("fail")
				}
				return &http.Response{
					StatusCode: http.StatusInternalServerError,
					Body:       io.NopCloser(strings.NewReader("fail")),
					Header:     make(http.Header),
				}, nil
			})}
			invoker := NewHTTPInvoker()
			invoker.RegisterClient("test", NewHTTPClient("test", "http://example.invalid/", client))
			task := newHTTPServiceTaskStateWithRetry()
			retry := task.Retry()[0].(*state.RetryImpl)
			retry.SetIntervalSecond(2)
			retry.SetMaxAttempt(1)
			done := make(chan error, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_, err := invoker.Invoke(ctx, nil, task)
				done <- err
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-finished:
				case <-time.After(3 * time.Second):
					t.Error("Invoke did not finish during cleanup")
				}
			})
			if tt.deadline {
				select {
				case <-deadlineContext.waiting:
					cancel()
				case <-time.After(time.Second):
					t.Fatal("HTTP retry did not reach its backoff wait")
				}
			} else if !tt.cancelBefore {
				select {
				case <-attempted:
					cancel()
				case <-time.After(time.Second):
					t.Fatal("HTTP request was not attempted")
				}
			}
			select {
			case err := <-done:
				if !errors.Is(err, ctx.Err()) {
					t.Fatalf("Invoke error = %v, want %v", err, ctx.Err())
				}
				if !strings.Contains(err.Error(), "invoke Service[test] interrupted by context:") {
					t.Errorf("Invoke error does not identify context interruption: %v", err)
				}
				if tt.transportError && !errors.Is(err, transportErr) {
					t.Errorf("Invoke error lost the transport failure: %v", err)
				}
				if !tt.cancelBefore && !tt.transportError && !tt.transportPanic && !tt.contextError {
					assert.Contains(t, err.Error(), "HTTP error: 500 - fail")
				}
				if tt.contextError {
					var requestError *url.Error
					if assert.ErrorAs(t, err, &requestError) {
						assert.Equal(t, "Post", requestError.Op)
						assert.Equal(t, "http://example.invalid/test", requestError.URL)
						assert.ErrorIs(t, requestError, context.Canceled)
					}
					assert.Equal(t, 1, strings.Count(err.Error(), ctx.Err().Error()))
				}
			case <-time.After(time.Second):
				cancel()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Error("Invoke did not finish after the retry interval")
				}
				t.Fatal("Invoke did not stop promptly when its context ended")
			}
			wantAttempts := int32(1)
			if tt.cancelBefore {
				wantAttempts = 0
			}
			if got := attempts.Load(); got != wantAttempts {
				t.Errorf("HTTP attempts = %d, want %d", got, wantAttempts)
			}
		})
	}
}

// The deadline is triggered by the test after the retry select reads Done.
type httpRetryDeadlineContext struct {
	context.Context
	armed   atomic.Bool
	waiting chan struct{}
	once    sync.Once
}

func (c *httpRetryDeadlineContext) Done() <-chan struct{} {
	if c.armed.Load() {
		c.once.Do(func() { close(c.waiting) })
	}
	return c.Context.Done()
}

func (c *httpRetryDeadlineContext) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

type httpRetryBoundaryContext struct {
	context.Context
	cancel context.CancelFunc
	armed  atomic.Bool
}

func (c *httpRetryBoundaryContext) Err() error {
	err := c.Context.Err()
	// Cancel after the post-backoff check has observed a live context.
	if c.armed.Swap(false) {
		c.cancel()
	}
	return err
}

func TestHTTPInvokerCancellationBetweenRetries(t *testing.T) {
	for _, transportFailure := range []bool{false, true} {
		name := "HTTP failure"
		if transportFailure {
			name = "transport failure"
		}
		t.Run(name, func(t *testing.T) {
			baseContext, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx := &httpRetryBoundaryContext{Context: baseContext, cancel: cancel}
			captureHTTPRetryLogs(t, func() { ctx.armed.Store(true) })
			var attempts atomic.Int32
			transportErr := errors.New("transport fail")
			client := NewHTTPClient("test", "http://example.invalid/", &http.Client{
				Transport: retryRoundTripper(func(*http.Request) (*http.Response, error) {
					attempts.Add(1)
					if transportFailure {
						return nil, transportErr
					}
					return &http.Response{
						StatusCode: http.StatusServiceUnavailable,
						Body:       io.NopCloser(strings.NewReader("fail")),
					}, nil
				}),
			})
			task := newHTTPServiceTaskStateWithRetry().(*state.ServiceTaskStateImpl)
			retry := task.Retry()[0].(*state.RetryImpl)
			retry.SetIntervalSecond(0)
			retry.SetMaxAttempt(1)
			_, err := client.Call(ctx, task, nil)
			assert.ErrorIs(t, err, context.Canceled)
			assert.Equal(t, int32(1), attempts.Load())
			if transportFailure {
				assert.ErrorIs(t, err, transportErr)
			} else if assert.Error(t, err) {
				assert.Contains(t, err.Error(), "HTTP error: 503 - fail")
			}
		})
	}
}

type httpRetryLogger struct {
	log.Logger
	afterWarn func()
}

func (l httpRetryLogger) Warnf(format string, args ...interface{}) {
	l.Logger.Warnf(format, args...)
	if l.afterWarn != nil {
		l.afterWarn()
	}
}

func captureHTTPRetryLogs(t *testing.T, afterWarn func()) *observer.ObservedLogs {
	t.Helper()
	core, entries := observer.New(zap.WarnLevel)
	previous := log.GetLogger()
	log.SetLogger(httpRetryLogger{Logger: zap.New(core).Sugar(), afterWarn: afterWarn})
	t.Cleanup(func() { log.SetLogger(previous) })
	return entries
}

func TestHTTPRetryAlreadyCanceled(t *testing.T) {
	entries := captureHTTPRetryLogs(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	client := NewHTTPClient("test", "http://example.invalid/", nil)
	task := newHTTPServiceTaskStateWithRetry().(*state.ServiceTaskStateImpl)
	retry := task.Retry()[0].(*state.RetryImpl)
	for _, interval := range []float64{0, -1, 1} {
		retry.SetIntervalSecond(interval)
		if client.needRetry(ctx, task, make(map[state.Retry]int), retry, errors.New("fail")) {
			t.Errorf("needRetry = true for canceled context with interval %v", interval)
		}
	}
	assert.Zero(t, entries.Len(), "a canceled retry must not announce another attempt")
}

func TestHTTPRetryLogsLastFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	entries := captureHTTPRetryLogs(t, cancel)
	client := NewHTTPClient("test", "http://example.invalid/", &http.Client{
		Transport: retryRoundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Body:       io.NopCloser(strings.NewReader("fail")),
			}, nil
		}),
	})
	task := newHTTPServiceTaskStateWithRetry().(*state.ServiceTaskStateImpl)
	task.Retry()[0].(*state.RetryImpl).SetIntervalSecond(0)
	_, err := client.Call(ctx, task, nil)
	assert.ErrorIs(t, err, context.Canceled)
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "HTTP error: 500 - fail")
	}
	if assert.Len(t, entries.All(), 1) {
		assert.Contains(t, entries.All()[0].Message, "HTTP error: 500 - fail")
		assert.NotContains(t, entries.All()[0].Message, "%!")
	}
}

func newHTTPServiceTaskState() state.ServiceTaskState {
	serviceTaskStateImpl := state.NewServiceTaskStateImpl()
	serviceTaskStateImpl.SetName("test")
	serviceTaskStateImpl.SetIsAsync(false)
	serviceTaskStateImpl.SetServiceName("test")
	serviceTaskStateImpl.SetServiceType("HTTP")
	serviceTaskStateImpl.SetServiceMethod("POST")
	return serviceTaskStateImpl
}

func newHTTPServiceTaskStateWithAsync() state.ServiceTaskState {
	serviceTaskStateImpl := state.NewServiceTaskStateImpl()
	serviceTaskStateImpl.SetName("test")
	serviceTaskStateImpl.SetIsAsync(true)
	serviceTaskStateImpl.SetServiceName("test")
	serviceTaskStateImpl.SetServiceType("HTTP")
	serviceTaskStateImpl.SetServiceMethod("POST")
	return serviceTaskStateImpl
}

func newHTTPServiceTaskStateWithRetry() state.ServiceTaskState {
	serviceTaskStateImpl := state.NewServiceTaskStateImpl()
	serviceTaskStateImpl.SetName("test")
	serviceTaskStateImpl.SetIsAsync(false)
	serviceTaskStateImpl.SetServiceName("test")
	serviceTaskStateImpl.SetServiceType("HTTP")
	serviceTaskStateImpl.SetServiceMethod("POST")

	retryImpl := &state.RetryImpl{}
	retryImpl.SetExceptions([]string{"fail"})
	retryImpl.SetIntervalSecond(1)
	retryImpl.SetMaxAttempt(3)
	retryImpl.SetBackoffRate(0.9)
	serviceTaskStateImpl.SetRetry([]state.Retry{retryImpl})
	return serviceTaskStateImpl
}
