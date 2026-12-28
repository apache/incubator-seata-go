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

package process_ctrl

import (
	"context"
	"fmt"

	"github.com/pkg/errors"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/constant"
	"seata.apache.org/seata-go/v2/pkg/util/collection"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

type EventBus interface {
	Offer(ctx context.Context, event Event) (bool, error)

	EventConsumerList(event Event) []EventConsumer

	RegisterEventConsumer(consumer EventConsumer)
}

type BaseEventBus struct {
	eventConsumerList []EventConsumer
}

func (b *BaseEventBus) RegisterEventConsumer(consumer EventConsumer) {
	if b.eventConsumerList == nil {
		b.eventConsumerList = make([]EventConsumer, 0)
	}
	b.eventConsumerList = append(b.eventConsumerList, consumer)
}

func (b *BaseEventBus) EventConsumerList(event Event) []EventConsumer {
	var acceptedConsumerList = make([]EventConsumer, 0)
	for i := range b.eventConsumerList {
		eventConsumer := b.eventConsumerList[i]
		if eventConsumer.Accept(event) {
			acceptedConsumerList = append(acceptedConsumerList, eventConsumer)
		}
	}
	return acceptedConsumerList
}

type DirectEventBus struct {
	BaseEventBus
}

func (d DirectEventBus) Offer(ctx context.Context, event Event) (bool, error) {
	eventConsumerList := d.EventConsumerList(event)
	if len(eventConsumerList) == 0 {
		log.Debugf("cannot find event handler by type: %T", event)
		return false, nil
	}

	isFirstEvent := true
	processContext, ok := event.(ProcessContext)
	if !ok {
		log.Errorf("event %T is illegal, required process_ctrl.ProcessContext", event)
		return false, nil
	}

	// Get or initialize execution stack from process context
	var stack *collection.Stack
	if v := processContext.GetVariable(constant.VarNameSyncExeStack); v != nil {
		if s, ok := v.(*collection.Stack); ok {
			stack = s
			// Existing stack means we're in a nested offer; not the first event
			isFirstEvent = false
		}
	}
	if stack == nil {
		stack = collection.NewStack()
		processContext.SetVariable(constant.VarNameSyncExeStack, stack)
		isFirstEvent = true
	}

	stack.Push(processContext)
	if isFirstEvent {
		for stack.Len() > 0 {
			currentContext := stack.Pop().(ProcessContext)
			for _, eventConsumer := range eventConsumerList {
				err := eventConsumer.Process(ctx, currentContext)
				if err != nil {
					log.Errorf("process event %T error: %s", event, err.Error())
					return false, err
				}
			}
		}
	}

	return true, nil
}

type AsyncEventBus struct {
	BaseEventBus
}

func (a AsyncEventBus) Offer(ctx context.Context, event Event) (bool, error) {
	eventConsumerList := a.EventConsumerList(event)
	if len(eventConsumerList) == 0 {
		errStr := fmt.Sprintf("cannot find event handler by type: %T", event)
		log.Errorf(errStr)
		return false, errors.New(errStr)
	}

	processContext, ok := event.(ProcessContext)
	if !ok {
		errStr := fmt.Sprintf("event %T is illegal, required process_ctrl.ProcessContext", event)
		log.Errorf(errStr)
		return false, errors.New(errStr)
	}

	for _, eventConsumer := range eventConsumerList {
		consumer := eventConsumer
		go func() {
			err := consumer.Process(ctx, processContext)
			if err != nil {
				ReleaseActiveGauge(ctx, processContext)
				log.Errorf("process event %T error: %s", event, err.Error())
			}
		}()
	}

	return true, nil
}

func NewDirectEventBus() *DirectEventBus {
	return &DirectEventBus{
		BaseEventBus: BaseEventBus{
			eventConsumerList: make([]EventConsumer, 0),
		},
	}
}

func NewAsyncEventBus(ctx context.Context, queueSize int, workerCount int) *AsyncEventBus {
	return &AsyncEventBus{
		BaseEventBus: BaseEventBus{
			eventConsumerList: make([]EventConsumer, 0),
		},
	}
}
