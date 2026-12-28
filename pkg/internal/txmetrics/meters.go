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

// Package txmetrics resolves and caches transaction meters for TM and RM.
package txmetrics

import (
	"sync"

	"seata.apache.org/seata-go/v2/pkg/metrics"
)

// Observe isolates registry and meter panics from the transaction, including
// when recording a failed attempt during panic unwinding.
func Observe(record func()) {
	defer func() { _ = recover() }()
	record()
}

// Cache belongs to one manager or remoting instance. Use stable names, since
// each distinct name creates new time series for the lifetime of the registry.
type Cache struct {
	registry                   metrics.Registry
	applicationID, group, role string
	meters                     sync.Map // map[key]*entry
}

type Labels struct {
	Name, BranchType, Operation, Status string
}

type key struct {
	Labels
	meter string
}

type entry struct {
	mu    sync.Mutex
	meter any
}

func New(registry metrics.Registry, applicationID, group, role string) *Cache {
	return &Cache{registry: registry, applicationID: applicationID, group: group, role: role}
}

func (c *Cache) resolve(labels Labels, meter string) any {
	k := key{labels, meter}
	cached, ok := c.meters.Load(k)
	if !ok {
		cached, _ = c.meters.LoadOrStore(k, &entry{})
	}
	e := cached.(*entry)
	// A registry panic must leave this entry available for another attempt.
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.meter == nil {
		tags := []metrics.Tag{
			{Key: metrics.TagKeyApplicationID, Value: c.applicationID},
			{Key: metrics.TagKeyGroup, Value: c.group},
			{Key: metrics.TagKeyRole, Value: c.role},
			{Key: metrics.TagKeyMeter, Value: meter},
			{Key: metrics.TagKeyStatus, Value: labels.Status},
		}
		if labels.Name != "" {
			tags = append(tags, metrics.Tag{Key: metrics.TagKeyName, Value: labels.Name})
		}
		if labels.BranchType != "" {
			tags = append(tags, metrics.Tag{Key: metrics.TagKeyBranchType, Value: labels.BranchType})
		}
		if labels.Operation != "" {
			tags = append(tags, metrics.Tag{Key: metrics.TagKeyOperation, Value: labels.Operation})
		}
		id := metrics.Id{Name: metrics.MeterNameTransaction, Tags: tags}
		switch meter {
		case metrics.MeterValueGauge:
			if gauge := c.registry.Gauge(id); gauge != nil {
				e.meter = &ActiveGauge{gauge}
			}
		case metrics.MeterValueCounter:
			e.meter = c.registry.Counter(id)
		case metrics.MeterValueTimer:
			e.meter = c.registry.Timer(id)
		}
	}
	return e.meter
}

// ActiveGauge is shared by launcher contexts with the same transaction name.
type ActiveGauge struct{ metrics.Gauge }

func (c *Cache) Active(name string) *ActiveGauge {
	return c.resolve(Labels{Name: name, Status: metrics.StatusValueActive}, metrics.MeterValueGauge).(*ActiveGauge)
}

func (c *Cache) Counter(labels Labels) metrics.Counter {
	return c.resolve(labels, metrics.MeterValueCounter).(metrics.Counter)
}

func (c *Cache) Timer(labels Labels) metrics.Timer {
	return c.resolve(labels, metrics.MeterValueTimer).(metrics.Timer)
}
