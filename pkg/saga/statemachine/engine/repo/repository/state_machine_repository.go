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

type StateMachineRepositoryImpl struct {
	mutex                          sync.RWMutex
	loads                          singleflight.Group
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
	return s.getOrLoad(s.stateMachineMapById, stateMachineId, "id:", func(langStore store.StateLangStore) (statelang.StateMachine, error) {
		machine, err := langStore.GetStateMachineById(stateMachineId)
		if err != nil || machine == nil {
			return machine, err
		}
		if err := parseStoredMachine(machine); err != nil {
			return machine, err
		}

		nameKey := machine.Name() + "_" + machine.TenantId()
		s.mutex.Lock()
		defer s.mutex.Unlock()
		if cached := s.stateMachineMapById[stateMachineId]; cached != nil {
			return cached, nil
		}
		s.stateMachineMapById[stateMachineId] = machine
		// A historical ID must not replace an already cached latest version.
		if s.stateMachineMapByNameAndTenant[nameKey] == nil {
			s.stateMachineMapByNameAndTenant[nameKey] = machine
		}
		return machine, nil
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
	return s.getOrLoad(s.stateMachineMapByNameAndTenant, key, "name:", func(langStore store.StateLangStore) (statelang.StateMachine, error) {
		machine, err := langStore.GetLastVersionStateMachine(stateMachineName, tenantId)
		if err != nil || machine == nil {
			return machine, err
		}
		if err := parseStoredMachine(machine); err != nil {
			return machine, err
		}

		id := machine.ID()
		s.mutex.Lock()
		defer s.mutex.Unlock()
		if cached := s.stateMachineMapByNameAndTenant[key]; cached != nil {
			return cached, nil
		}
		s.stateMachineMapById[id] = machine
		s.stateMachineMapByNameAndTenant[key] = machine
		return machine, nil
	})
}

func (s *StateMachineRepositoryImpl) getOrLoad(index map[string]statelang.StateMachine, key, prefix string,
	load func(store.StateLangStore) (statelang.StateMachine, error)) (statelang.StateMachine, error) {
	s.mutex.RLock()
	machine := index[key]
	langStore := s.stateLangStore
	s.mutex.RUnlock()
	if machine != nil || langStore == nil {
		return machine, nil
	}

	result, err, _ := s.loads.Do(prefix+key, func() (any, error) {
		// A previous load may have finished between the first miss and Do.
		s.mutex.RLock()
		cached := index[key]
		s.mutex.RUnlock()
		if cached != nil {
			return cached, nil
		}
		return load(langStore)
	})
	if result == nil {
		return nil, err
	}
	return result.(statelang.StateMachine), err
}

func parseStoredMachine(machine statelang.StateMachine) error {
	parsed, err := parser.NewJSONStateMachineParser().Parse(machine.Content())
	if err != nil {
		return err
	}
	machine.SetStartState(parsed.StartState())
	for key, state := range parsed.States() {
		machine.States()[key] = state
	}
	return nil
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
