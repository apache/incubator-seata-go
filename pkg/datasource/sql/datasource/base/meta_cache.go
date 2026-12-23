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

package base

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
)

type (
	// trigger
	trigger interface {
		LoadOne(ctx context.Context, key types.TableMetaKey, conn *sql.Conn) (*types.TableMeta, error)

		LoadAll(ctx context.Context, conn *sql.Conn, keys ...types.TableMetaKey) (map[types.TableMetaKey]types.TableMeta, error)
	}

	entry struct {
		value      types.TableMeta
		lastAccess time.Time
	}
)

// BaseTableMetaCache
type BaseTableMetaCache struct {
	lock            sync.RWMutex
	expireDuration  time.Duration
	refreshInterval time.Duration
	capity          int32
	size            int32
	cache           map[types.TableMetaKey]*entry
	trigger         trigger
	db              *sql.DB
	dbName          string
	workerMu        sync.Mutex
	stopWorkers     context.CancelFunc
	workers         sync.WaitGroup
}

// NewBaseCache
func NewBaseCache(ctx context.Context, capity int32, expireDuration time.Duration, trigger trigger, db *sql.DB, dbName string) *BaseTableMetaCache {
	c := &BaseTableMetaCache{
		lock:            sync.RWMutex{},
		capity:          capity,
		size:            0,
		expireDuration:  expireDuration,
		refreshInterval: time.Minute,
		cache:           map[types.TableMetaKey]*entry{},
		trigger:         trigger,
		dbName:          dbName,
		db:              db,
	}

	c.Init(ctx)

	return c
}

// Init
func (c *BaseTableMetaCache) Init(ctx context.Context) error {
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if c.db == nil || c.stopWorkers != nil {
		return nil
	}

	ctx, c.stopWorkers = context.WithCancel(ctx)
	c.workers.Add(2)
	go func() {
		defer c.workers.Done()
		c.refresh(ctx)
	}()
	go func() {
		defer c.workers.Done()
		c.scanExpire(ctx)
	}()
	return nil
}

// refresh
func (c *BaseTableMetaCache) refresh(ctx context.Context) {
	f := func() {
		// Get cached identities with read lock
		c.lock.RLock()
		if c.db == nil || c.cache == nil || len(c.cache) == 0 {
			c.lock.RUnlock()
			return
		}

		keys := make([]types.TableMetaKey, 0, len(c.cache))
		for key := range c.cache {
			keys = append(keys, key)
		}
		c.lock.RUnlock()

		// Load metadata without lock (I/O operation)
		conn, err := c.db.Conn(ctx)
		if err != nil {
			return
		}
		defer conn.Close()
		refreshed, err := c.trigger.LoadAll(ctx, conn, keys...)
		if err != nil {
			return
		}

		// Update cache with write lock
		c.lock.Lock()
		defer c.lock.Unlock()

		for key, meta := range refreshed {
			if cached, ok := c.cache[key]; ok {
				cached.value = meta
			}
		}
	}

	f()

	ticker := time.NewTicker(c.refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			f()
		case <-ctx.Done():
			return
		}
	}
}

// scanExpire
func (c *BaseTableMetaCache) scanExpire(ctx context.Context) {
	ticker := time.NewTicker(c.expireDuration)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			f := func() {
				c.lock.Lock()
				defer c.lock.Unlock()

				cur := time.Now()
				for k := range c.cache {
					entry := c.cache[k]

					if cur.Sub(entry.lastAccess) > c.expireDuration {
						delete(c.cache, k)
					}
				}
			}

			f()
		case <-ctx.Done():
			return
		}
	}
}

// GetTableMeta
func (c *BaseTableMetaCache) GetTableMeta(ctx context.Context, key types.TableMetaKey, conn *sql.Conn) (types.TableMeta, error) {
	c.lock.Lock()
	defer c.lock.Unlock()

	defer conn.Close()
	v, ok := c.cache[key]
	if !ok {
		meta, err := c.trigger.LoadOne(ctx, key, conn)
		if err != nil {
			return types.TableMeta{}, err
		}

		if meta != nil && !meta.IsEmpty() {
			c.cache[key] = &entry{
				value:      *meta,
				lastAccess: time.Now(),
			}

			return *meta, nil
		}

		return types.TableMeta{}, fmt.Errorf("not found table metadata")
	}

	v.lastAccess = time.Now()
	c.cache[key] = v

	return v.value, nil
}

// Destroy stops the cache workers and waits for them to release their connections.
func (c *BaseTableMetaCache) Destroy() error {
	if c == nil {
		return nil
	}
	c.workerMu.Lock()
	defer c.workerMu.Unlock()
	if c.stopWorkers != nil {
		c.stopWorkers()
		c.workers.Wait()
		c.stopWorkers = nil
	}
	return nil
}
