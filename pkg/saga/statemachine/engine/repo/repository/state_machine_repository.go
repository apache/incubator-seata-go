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

package repository

import (
	"fmt"
	"io"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/constant"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/sequence"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/parser"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/store"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

const (
	DefaultJsonParser = "fastjson"
)

var (
	stateMachineRepositoryImpl     *StateMachineRepositoryImpl
	onceStateMachineRepositoryImpl sync.Once
)

type lookupKind string

const (
	lookupByID   lookupKind = "id:"
	lookupLatest lookupKind = "name:"
)

type StateMachineRepositoryImpl struct {
	mutex                          sync.RWMutex
	loads                          *singleflight.Group
	stateMachineMapById            map[string]statelang.StateMachine
	stateMachineMapByNameAndTenant map[string]statelang.StateMachine

	stateLangStore  store.StateLangStore
	seqGenerator    sequence.SeqGenerator
	defaultTenantId string
	jsonParserName  string
	charset         string
}

func newStateMachineRepository() *StateMachineRepositoryImpl {
	return &StateMachineRepositoryImpl{
		stateMachineMapById:            make(map[string]statelang.StateMachine),
		stateMachineMapByNameAndTenant: make(map[string]statelang.StateMachine),
		seqGenerator:                   sequence.NewUUIDSeqGenerator(),
		jsonParserName:                 DefaultJsonParser,
		charset:                        "UTF-8",
	}
}

func GetStateMachineRepositoryImpl() *StateMachineRepositoryImpl {
	onceStateMachineRepositoryImpl.Do(func() {
		stateMachineRepositoryImpl = newStateMachineRepository()
	})
	return stateMachineRepositoryImpl
}

func (s *StateMachineRepositoryImpl) SetDefaultTenantId(tenantId string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.defaultTenantId = tenantId
}

func (s *StateMachineRepositoryImpl) GetDefaultTenantId() string {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.defaultTenantId
}

func (s *StateMachineRepositoryImpl) GetStateMachineById(stateMachineId string) (statelang.StateMachine, error) {
	return s.getOrLoad(lookupByID, stateMachineId, func(langStore store.StateLangStore) (statelang.StateMachine, error) {
		return langStore.GetStateMachineById(stateMachineId)
	})
}

func (s *StateMachineRepositoryImpl) GetStateMachineByNameAndTenantId(stateMachineName string, tenantId string) (statelang.StateMachine, error) {
	sm, err := s.GetLastVersionStateMachine(stateMachineName, tenantId)
	if err != nil {
		return nil, err
	}
	if sm == nil {
		return nil, fmt.Errorf("state machine %s (tenant %s) not found", stateMachineName, tenantId)
	}
	return sm, nil
}

func (s *StateMachineRepositoryImpl) GetLastVersionStateMachine(stateMachineName string, tenantId string) (statelang.StateMachine, error) {
	key := stateMachineName + "_" + tenantId
	return s.getOrLoad(lookupLatest, key, func(langStore store.StateLangStore) (statelang.StateMachine, error) {
		return langStore.GetLastVersionStateMachine(stateMachineName, tenantId)
	})
}

func (s *StateMachineRepositoryImpl) getOrLoad(kind lookupKind, key string,
	load func(store.StateLangStore) (statelang.StateMachine, error)) (statelang.StateMachine, error) {
	s.mutex.RLock()
	index := s.stateMachineMapById
	if kind == lookupLatest {
		index = s.stateMachineMapByNameAndTenant
	}
	machine := index[key]
	langStore, loads := s.stateLangStore, s.loads
	s.mutex.RUnlock()
	if machine != nil || langStore == nil {
		return machine, nil
	}

	result, err, _ := loads.Do(string(kind)+key, func() (any, error) {
		// A previous load may have finished between the first miss and Do.
		s.mutex.RLock()
		cached := index[key]
		s.mutex.RUnlock()
		if cached != nil {
			return cached, nil
		}
		stored, err := load(langStore)
		if err != nil || stored == nil {
			return stored, err
		}
		parsed, err := parseStoredMachine(stored)
		if err != nil {
			return stored, err
		}

		s.mutex.Lock()
		defer s.mutex.Unlock()
		// A previous store's in-flight read may finish after a store switch.
		if s.loads != loads {
			return parsed, nil
		}
		if cached := index[key]; cached != nil {
			return cached, nil
		}
		index[key] = parsed
		// Only a latest-version lookup can populate both indexes.
		if kind == lookupLatest {
			s.stateMachineMapById[parsed.ID()] = parsed
		}
		return parsed, nil
	})
	if result == nil {
		return nil, err
	}
	return result.(statelang.StateMachine), err
}

func parseStoredMachine(stored statelang.StateMachine) (statelang.StateMachine, error) {
	content := stored.Content()
	parsed, err := parser.NewJSONStateMachineParser().Parse(content)
	if err != nil {
		return nil, err
	}
	// Stores may share a definition across lookups. Keep the parser's private
	// state graph and copy the persisted metadata onto its root.
	parsed.SetID(stored.ID())
	parsed.SetName(stored.Name())
	parsed.SetTenantId(stored.TenantId())
	parsed.SetAppName(stored.AppName())
	parsed.SetVersion(stored.Version())
	parsed.SetType(stored.Type())
	parsed.SetComment(stored.Comment())
	parsed.SetStatus(stored.Status())
	parsed.SetRecoverStrategy(stored.RecoverStrategy())
	parsed.SetPersist(stored.IsPersist())
	parsed.SetRetryPersistModeUpdate(stored.IsRetryPersistModeUpdate())
	parsed.SetCompensatePersistModeUpdate(stored.IsCompensatePersistModeUpdate())
	parsed.SetCreateTime(stored.CreateTime())
	parsed.SetContent(content)
	return parsed, nil
}

func (s *StateMachineRepositoryImpl) RegistryStateMachine(machine statelang.StateMachine) error {
	s.mutex.RLock()
	defaultTenantId, langStore, seqGenerator := s.defaultTenantId, s.stateLangStore, s.seqGenerator
	s.mutex.RUnlock()

	if machine.TenantId() == "" && defaultTenantId != "" {
		machine.SetTenantId(defaultTenantId)
	}

	if langStore != nil {
		old, err := langStore.GetLastVersionStateMachine(machine.Name(), machine.TenantId())
		if err != nil {
			return err
		}
		if old != nil && old.Content() == machine.Content() && machine.Version() != "" && machine.Version() == old.Version() {
			log.Debugf("StateMachine[%s] is already exist a same version", machine.Name())
			machine.SetID(old.ID())
			machine.SetCreateTime(old.CreateTime())
			s.cacheRegisteredMachine(machine)
			return nil
		}
	}

	if machine.ID() == "" {
		machine.SetID(seqGenerator.GenerateId(constant.SeqEntityStateMachine, ""))
	}
	if langStore != nil {
		machine.SetCreateTime(time.Now())
		if err := langStore.StoreStateMachine(machine); err != nil {
			return err
		}
	}

	s.cacheRegisteredMachine(machine)
	return nil
}

func (s *StateMachineRepositoryImpl) cacheRegisteredMachine(machine statelang.StateMachine) {
	id := machine.ID()
	key := machine.Name() + "_" + machine.TenantId()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.stateMachineMapById[id] = machine
	s.stateMachineMapByNameAndTenant[key] = machine
}

func (s *StateMachineRepositoryImpl) RegistryStateMachineByReader(reader io.Reader) error {
	jsonByte, err := io.ReadAll(reader)
	if err != nil {
		return err
	}

	json := string(jsonByte)
	parseStatMachine, err := parser.NewJSONStateMachineParser().Parse(json)
	if err != nil {
		return err
	}

	if parseStatMachine == nil {
		return nil
	}

	parseStatMachine.SetContent(json)
	if err := s.RegistryStateMachine(parseStatMachine); err != nil {
		return err
	}

	log.Debugf("===== StateMachine Loaded: %s", json)

	return nil
}

func (s *StateMachineRepositoryImpl) SetStateLangStore(stateLangStore store.StateLangStore) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.stateLangStore = stateLangStore
	// Each store generation has its own flights. Existing cache hits remain valid.
	s.loads = new(singleflight.Group)
}

func (s *StateMachineRepositoryImpl) SetSeqGenerator(seqGenerator sequence.SeqGenerator) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.seqGenerator = seqGenerator
}

func (s *StateMachineRepositoryImpl) SetCharset(charset string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.charset = charset
}

func (s *StateMachineRepositoryImpl) GetCharset() string {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.charset
}

func (s *StateMachineRepositoryImpl) SetJsonParserName(jsonParserName string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.jsonParserName = jsonParserName
}

func (s *StateMachineRepositoryImpl) GetJsonParserName() string {
	s.mutex.RLock()
	defer s.mutex.RUnlock()
	return s.jsonParserName
}
