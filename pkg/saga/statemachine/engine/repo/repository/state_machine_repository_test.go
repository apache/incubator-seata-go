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
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/engine/sequence"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/statelang/parser"
	"seata.apache.org/seata-go/v2/pkg/saga/statemachine/store/db"
)

func prepareDB(t *testing.T) *sql.DB {
	t.Helper()
	testdb, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, testdb.Close()) })
	initScript, err := readInitSQL()
	require.NoError(t, err)
	_, err = testdb.Exec(initScript)
	require.NoError(t, err)
	return testdb
}

func readInitSQL() (string, error) {
	return readTestFile("testdata/sql/saga/sqlite_init.sql")
}

func loadStateMachineByYaml() string {
	path, err := locateTestFile("testdata/saga/statelang/simple_statemachine.json")
	if err != nil {
		panic(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return string(data)
}

func readTestFile(rel string) (string, error) {
	path, err := locateTestFile(rel)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func locateTestFile(rel string) (string, error) {
	_, thisFile, _, _ := runtime.Caller(0)
	base := filepath.Dir(thisFile)
	candidates := []string{
		filepath.Join(base, rel),
		filepath.Join(base, "../../../../../", rel),
		filepath.Join(base, "../../../../../../", rel),
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("test file not found: %s (checked %v)", rel, candidates)
}

func TestStateMachineInMemory(t *testing.T) {
	const stateMachineId, stateMachineName, tenantId = "simpleStateMachine", "simpleStateMachine", "test"
	stateMachine := statelang.NewStateMachineImpl()
	stateMachine.SetID(stateMachineId)
	stateMachine.SetName(stateMachineName)
	stateMachine.SetTenantId(tenantId)
	stateMachine.SetComment("This is a test state machine")
	stateMachine.SetCreateTime(time.Now())

	repository := newStateMachineRepository()

	err := repository.RegistryStateMachine(stateMachine)
	assert.Nil(t, err)

	machineById, err := repository.GetStateMachineById(stateMachine.ID())
	assert.Nil(t, err)
	assert.Equal(t, stateMachine.Name(), machineById.Name())
	assert.Equal(t, stateMachine.TenantId(), machineById.TenantId())
	assert.Equal(t, stateMachine.Comment(), machineById.Comment())
	assert.Equal(t, stateMachine.CreateTime().UnixNano(), machineById.CreateTime().UnixNano())

	machineByNameAndTenantId, err := repository.GetLastVersionStateMachine(stateMachine.Name(), stateMachine.TenantId())
	assert.Nil(t, err)
	assert.Equal(t, stateMachine.ID(), machineByNameAndTenantId.ID())
	assert.Equal(t, stateMachine.Comment(), machineByNameAndTenantId.Comment())
	assert.Equal(t, stateMachine.CreateTime().UnixNano(), machineByNameAndTenantId.CreateTime().UnixNano())
}

func TestStateMachineInDb(t *testing.T) {
	langStore := db.NewStateLangStore(prepareDB(t), "seata_")

	const tenantId = "test"
	yaml := loadStateMachineByYaml()
	stateMachine, err := parser.NewJSONStateMachineParser().Parse(yaml)
	require.NoError(t, err)
	stateMachine.SetTenantId(tenantId)
	stateMachine.SetContent(yaml)

	repository := newStateMachineRepository()
	repository.SetStateLangStore(langStore)

	err = repository.RegistryStateMachine(stateMachine)
	require.NoError(t, err)

	repository = newStateMachineRepository()
	repository.SetStateLangStore(langStore)
	machineById, err := repository.GetStateMachineById(stateMachine.ID())
	require.NoError(t, err)
	require.NotNil(t, machineById)
	assert.Equal(t, stateMachine.StartState(), machineById.StartState())
	assert.Contains(t, machineById.States(), stateMachine.StartState())
	assert.Equal(t, stateMachine.Name(), machineById.Name())
	assert.Equal(t, stateMachine.TenantId(), machineById.TenantId())
	assert.Equal(t, stateMachine.Comment(), machineById.Comment())
	assert.Equal(t, stateMachine.CreateTime().UnixNano(), machineById.CreateTime().UnixNano())

	repository = newStateMachineRepository()
	repository.SetStateLangStore(langStore)
	machineByNameAndTenantId, err := repository.GetLastVersionStateMachine(stateMachine.Name(), stateMachine.TenantId())
	require.NoError(t, err)
	require.NotNil(t, machineByNameAndTenantId)
	assert.Equal(t, stateMachine.StartState(), machineByNameAndTenantId.StartState())
	assert.Contains(t, machineByNameAndTenantId.States(), stateMachine.StartState())
	assert.Equal(t, stateMachine.ID(), machineByNameAndTenantId.ID())
	assert.Equal(t, stateMachine.Comment(), machineByNameAndTenantId.Comment())
	assert.Equal(t, stateMachine.CreateTime().UnixNano(), machineByNameAndTenantId.CreateTime().UnixNano())
}

const testDefinition = `{"Name":"order","Version":"1","StartState":"done","States":{"done":{"Type":"Succeed"}}}`

func testMachine(id string) statelang.StateMachine {
	machine := statelang.NewStateMachineImpl()
	machine.SetID(id)
	machine.SetName("order")
	machine.SetTenantId("tenant")
	machine.SetVersion("1")
	machine.SetContent(testDefinition)
	return machine
}

type repositoryStore struct {
	idCalls     atomic.Int32
	latestCalls atomic.Int32
	writes      atomic.Int32
	byID        func(string) (statelang.StateMachine, error)
	latest      func(string, string) (statelang.StateMachine, error)
	writeErr    error
}

func (s *repositoryStore) GetStateMachineById(id string) (statelang.StateMachine, error) {
	s.idCalls.Add(1)
	if s.byID == nil {
		return nil, nil
	}
	return s.byID(id)
}

func (s *repositoryStore) GetLastVersionStateMachine(name, tenant string) (statelang.StateMachine, error) {
	s.latestCalls.Add(1)
	if s.latest == nil {
		return nil, nil
	}
	return s.latest(name, tenant)
}

func (s *repositoryStore) StoreStateMachine(statelang.StateMachine) error {
	s.writes.Add(1)
	return s.writeErr
}

func TestRepositorySingleton(t *testing.T) {
	const callers = 16
	start := make(chan struct{})
	results := make(chan *StateMachineRepositoryImpl, callers)
	for i := 0; i < callers; i++ {
		go func() {
			<-start
			results <- GetStateMachineRepositoryImpl()
		}()
	}
	close(start)
	first := <-results
	require.NotNil(t, first)
	for i := 1; i < callers; i++ {
		assert.Same(t, first, <-results)
	}
}

func TestRepositoryConcurrentAccess(t *testing.T) {
	const writers, iterations = 8, 32
	repository := newStateMachineRepository()
	langStore := &repositoryStore{
		latest: func(name, tenant string) (statelang.StateMachine, error) {
			if name == "order" && tenant == "tenant" {
				return testMachine("existing"), nil
			}
			return nil, nil
		},
	}
	repository.SetStateLangStore(langStore)
	repository.SetDefaultTenantId("tenant")
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < writers; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			for j := 0; j < iterations; j++ {
				repository.SetDefaultTenantId("tenant")
				repository.SetStateLangStore(langStore)
				repository.SetSeqGenerator(sequence.NewUUIDSeqGenerator())
				repository.SetCharset("UTF-8")
				repository.SetJsonParserName(DefaultJsonParser)
				assert.Equal(t, "tenant", repository.GetDefaultTenantId())
				assert.Equal(t, "UTF-8", repository.GetCharset())
				assert.Equal(t, DefaultJsonParser, repository.GetJsonParserName())

				// Use separate objects for the same-version and new registration paths.
				existing := testMachine("")
				existing.SetTenantId("")
				assert.NoError(t, repository.RegistryStateMachine(existing))
				assert.Equal(t, "existing", existing.ID())
				assert.Equal(t, "tenant", existing.TenantId())
				fresh := testMachine("")
				fresh.SetName("new")
				assert.NoError(t, repository.RegistryStateMachine(fresh))
				assert.NotEmpty(t, fresh.ID())
				byID, err := repository.GetStateMachineById(fresh.ID())
				assert.NoError(t, err)
				assert.Same(t, fresh, byID)
				latest, err := repository.GetLastVersionStateMachine("order", "tenant")
				assert.NoError(t, err)
				if assert.NotNil(t, latest) {
					assert.Equal(t, "existing", latest.ID())
				}
			}
		}()
	}
	close(start)
	workers.Wait()
	assert.EqualValues(t, writers*iterations, langStore.writes.Load())
	assert.EqualValues(t, 2*writers*iterations, langStore.latestCalls.Load())
	assert.Zero(t, langStore.idCalls.Load())
}

func TestRepositorySingleflight(t *testing.T) {
	for _, lookup := range []string{"id", "name"} {
		t.Run(lookup, func(t *testing.T) {
			repository := newStateMachineRepository()
			const readers = 32
			var started, finished sync.WaitGroup
			started.Add(readers)
			finished.Add(readers)
			load := func() (statelang.StateMachine, error) {
				// Hold the first read until all goroutines have started their lookup.
				started.Wait()
				return testMachine("id"), nil
			}
			langStore := &repositoryStore{
				byID:   func(string) (statelang.StateMachine, error) { return load() },
				latest: func(string, string) (statelang.StateMachine, error) { return load() },
			}
			repository.SetStateLangStore(langStore)
			for i := 0; i < readers; i++ {
				go func() {
					defer finished.Done()
					started.Done()
					var machine statelang.StateMachine
					var err error
					if lookup == "id" {
						machine, err = repository.GetStateMachineById("id")
					} else {
						machine, err = repository.GetLastVersionStateMachine("order", "tenant")
					}
					assert.NoError(t, err)
					if assert.NotNil(t, machine) {
						assert.Equal(t, "done", machine.StartState())
						assert.Contains(t, machine.States(), "done")
					}
				}()
			}
			finished.Wait()
			byID, err := repository.GetStateMachineById("id")
			require.NoError(t, err)
			require.NotNil(t, byID)
			if lookup == "id" {
				assert.EqualValues(t, 1, langStore.idCalls.Load())
				assert.Zero(t, langStore.latestCalls.Load())
			} else {
				assert.Zero(t, langStore.idCalls.Load())
			}

			// Only a latest-version lookup can warm both indexes.
			byName, err := repository.GetStateMachineByNameAndTenantId("order", "tenant")
			require.NoError(t, err)
			require.NotNil(t, byName)
			assert.Equal(t, byID.ID(), byName.ID())
			assert.EqualValues(t, 1, langStore.latestCalls.Load())
			if lookup == "name" {
				assert.Same(t, byID, byName)
			}
		})
	}
}

func TestRepositoryNameLookupIgnoresCollidingID(t *testing.T) {
	repository := newStateMachineRepository()
	unrelated := testMachine("order_tenant")
	unrelated.SetName("other")
	require.NoError(t, repository.RegistryStateMachine(unrelated))
	langStore := &repositoryStore{
		latest: func(string, string) (statelang.StateMachine, error) {
			return testMachine("correct"), nil
		},
	}
	repository.SetStateLangStore(langStore)
	machine, err := repository.GetLastVersionStateMachine("order", "tenant")
	require.NoError(t, err)
	require.NotNil(t, machine)
	assert.Equal(t, "correct", machine.ID())
	assert.EqualValues(t, 1, langStore.latestCalls.Load())
	byID, err := repository.GetStateMachineById("order_tenant")
	require.NoError(t, err)
	assert.Same(t, unrelated, byID)
}

func awaitResult[T any](t *testing.T, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for repository operation")
		var zero T
		return zero
	}
}

func TestRepositoryIndependentLookups(t *testing.T) {
	repository := newStateMachineRepository()
	cached := testMachine("cached")
	cached.SetName("cached")
	require.NoError(t, repository.RegistryStateMachine(cached))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	repository.SetStateLangStore(&repositoryStore{
		byID: func(id string) (statelang.StateMachine, error) {
			close(entered)
			<-release
			machine := testMachine(id)
			machine.SetName("other")
			return machine, nil
		},
		latest: func(string, string) (statelang.StateMachine, error) {
			return testMachine("correct"), nil
		},
	})
	slow := make(chan statelang.StateMachine, 1)
	go func() {
		machine, err := repository.GetStateMachineById("order_tenant")
		assert.NoError(t, err)
		slow <- machine
	}()
	awaitResult(t, entered)
	fast := make(chan statelang.StateMachine, 1)
	go func() {
		machine, err := repository.GetStateMachineById("cached")
		assert.NoError(t, err)
		assert.Same(t, cached, machine)
		// Same raw key as the blocked ID, but in a different index.
		machine, err = repository.GetLastVersionStateMachine("order", "tenant")
		assert.NoError(t, err)
		fast <- machine
	}()
	machine := awaitResult(t, fast)
	require.NotNil(t, machine)
	assert.Equal(t, "correct", machine.ID())
	unblock()
	require.NotNil(t, awaitResult(t, slow))
}

type lookupResult struct {
	machine statelang.StateMachine
	err     error
}

func lookupAsync(lookup func() (statelang.StateMachine, error)) <-chan lookupResult {
	result := make(chan lookupResult, 1)
	go func() {
		machine, err := lookup()
		result <- lookupResult{machine, err}
	}()
	return result
}

func TestRepositorySharedStoreDefinition(t *testing.T) {
	repository := newStateMachineRepository()
	shared := testMachine("shared")
	shared.SetAppName("checkout")
	shared.SetComment("stored metadata")
	shared.SetStatus(statelang.Inactive)
	shared.SetRecoverStrategy(statelang.Forward)
	shared.SetPersist(true)
	shared.SetRetryPersistModeUpdate(true)
	shared.SetCompensatePersistModeUpdate(true)
	shared.SetCreateTime(time.Now())

	// Force both cold lookups to fetch the same object before either can publish.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	load := func() (statelang.StateMachine, error) {
		entered <- struct{}{}
		<-release
		return shared, nil
	}
	repository.SetStateLangStore(&repositoryStore{
		byID:   func(string) (statelang.StateMachine, error) { return load() },
		latest: func(string, string) (statelang.StateMachine, error) { return load() },
	})
	byID := lookupAsync(func() (statelang.StateMachine, error) {
		return repository.GetStateMachineById("shared")
	})
	latest := lookupAsync(func() (statelang.StateMachine, error) {
		return repository.GetLastVersionStateMachine("order", "tenant")
	})
	awaitResult(t, entered)
	awaitResult(t, entered)
	close(release)
	for _, result := range []lookupResult{awaitResult(t, byID), awaitResult(t, latest)} {
		require.NoError(t, result.err)
		machine := result.machine
		require.NotNil(t, machine)
		assert.NotSame(t, shared, machine)
		assert.Equal(t, "done", machine.StartState())
		require.Contains(t, machine.States(), "done")
		assert.Same(t, machine, machine.State("done").StateMachine())
		assert.Equal(t, shared.ID(), machine.ID())
		assert.Equal(t, shared.TenantId(), machine.TenantId())
		assert.Equal(t, shared.AppName(), machine.AppName())
		assert.Equal(t, shared.Comment(), machine.Comment())
		assert.Equal(t, shared.Status(), machine.Status())
		assert.Equal(t, shared.RecoverStrategy(), machine.RecoverStrategy())
		assert.Equal(t, shared.IsPersist(), machine.IsPersist())
		assert.Equal(t, shared.IsRetryPersistModeUpdate(), machine.IsRetryPersistModeUpdate())
		assert.Equal(t, shared.IsCompensatePersistModeUpdate(), machine.IsCompensatePersistModeUpdate())
		assert.Equal(t, shared.CreateTime(), machine.CreateTime())
		assert.Equal(t, shared.Content(), machine.Content())
	}
	assert.Empty(t, shared.StartState())
	assert.Empty(t, shared.States())
}

func TestRepositoryStoreSwitchIsolatesFlights(t *testing.T) {
	repository := newStateMachineRepository()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	failure := errors.New("old store unavailable")
	repository.SetStateLangStore(&repositoryStore{
		latest: func(string, string) (statelang.StateMachine, error) {
			close(entered)
			<-release
			return nil, failure
		},
	})
	lookup := func() (statelang.StateMachine, error) {
		return repository.GetLastVersionStateMachine("order", "tenant")
	}
	oldResult := lookupAsync(lookup)
	awaitResult(t, entered)

	newStore := &repositoryStore{
		latest: func(string, string) (statelang.StateMachine, error) { return testMachine("new"), nil },
	}
	repository.SetStateLangStore(newStore)
	result := awaitResult(t, lookupAsync(lookup))
	require.NoError(t, result.err)
	require.NotNil(t, result.machine)
	assert.Equal(t, "new", result.machine.ID())
	assert.EqualValues(t, 1, newStore.latestCalls.Load())
	unblock()
	require.ErrorIs(t, awaitResult(t, oldResult).err, failure)
}

func TestRepositoryStoreSwitchDiscardsLateLoads(t *testing.T) {
	for _, lookup := range []string{"id", "name"} {
		t.Run(lookup, func(t *testing.T) {
			repository := newStateMachineRepository()
			entered, release := make(chan struct{}), make(chan struct{})
			load := func() (statelang.StateMachine, error) {
				close(entered)
				<-release
				return testMachine("old"), nil
			}
			repository.SetStateLangStore(&repositoryStore{
				byID:   func(string) (statelang.StateMachine, error) { return load() },
				latest: func(string, string) (statelang.StateMachine, error) { return load() },
			})
			result := lookupAsync(func() (statelang.StateMachine, error) {
				if lookup == "id" {
					return repository.GetStateMachineById("old")
				}
				return repository.GetLastVersionStateMachine("order", "tenant")
			})
			awaitResult(t, entered)
			newStore := &repositoryStore{
				latest: func(string, string) (statelang.StateMachine, error) { return testMachine("new"), nil },
			}
			repository.SetStateLangStore(newStore)
			close(release)
			original := awaitResult(t, result)
			require.NoError(t, original.err)
			require.NotNil(t, original.machine)
			assert.Equal(t, "old", original.machine.ID())

			missing, err := repository.GetStateMachineById("old")
			require.NoError(t, err)
			assert.Nil(t, missing)
			latest, err := repository.GetLastVersionStateMachine("order", "tenant")
			require.NoError(t, err)
			require.NotNil(t, latest)
			assert.Equal(t, "new", latest.ID())
			assert.EqualValues(t, 1, newStore.idCalls.Load())
			assert.EqualValues(t, 1, newStore.latestCalls.Load())
		})
	}
}

func TestRepositoryHistoricalIDDuringLatestLookup(t *testing.T) {
	repository := newStateMachineRepository()
	historical := testMachine("old")
	current := testMachine("new")
	current.SetVersion("2")
	current.SetContent(strings.Replace(testDefinition, `"Version":"1"`, `"Version":"2"`, 1))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	langStore := &repositoryStore{
		byID: func(string) (statelang.StateMachine, error) { return historical, nil },
	}
	langStore.latest = func(string, string) (statelang.StateMachine, error) {
		if langStore.latestCalls.Load() == 1 {
			close(entered)
			<-release
		}
		return current, nil
	}
	repository.SetStateLangStore(langStore)
	result := make(chan statelang.StateMachine, 1)
	go func() {
		machine, err := repository.GetLastVersionStateMachine("order", "tenant")
		assert.NoError(t, err)
		result <- machine
	}()
	awaitResult(t, entered)
	resumed := make(chan statelang.StateMachine, 1)
	go func() {
		machine, err := repository.GetStateMachineById(historical.ID())
		assert.NoError(t, err)
		resumed <- machine
	}()
	resumedMachine := awaitResult(t, resumed)
	require.NotNil(t, resumedMachine)
	require.Equal(t, historical.ID(), resumedMachine.ID())
	unblock()
	loaded := awaitResult(t, result)
	require.NotNil(t, loaded)
	require.Equal(t, current.ID(), loaded.ID())
	require.Equal(t, current.Version(), loaded.Version())

	latest, err := repository.GetLastVersionStateMachine("order", "tenant")
	require.NoError(t, err)
	assert.Same(t, loaded, latest)
	byID, err := repository.GetStateMachineById(historical.ID())
	require.NoError(t, err)
	assert.Same(t, resumedMachine, byID)
	assert.EqualValues(t, 1, langStore.latestCalls.Load())
	assert.EqualValues(t, 1, langStore.idCalls.Load())
}

func TestRepositorySlowLoadPreservesRegistration(t *testing.T) {
	for _, lookup := range []string{"historical ID", "same ID", "latest"} {
		t.Run(lookup, func(t *testing.T) {
			repository := newStateMachineRepository()
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			previous := testMachine("old")
			blocked := func() (statelang.StateMachine, error) {
				close(entered)
				<-release
				return previous, nil
			}
			langStore := &repositoryStore{byID: func(string) (statelang.StateMachine, error) { return blocked() }}
			langStore.latest = func(string, string) (statelang.StateMachine, error) {
				if lookup == "latest" && langStore.latestCalls.Load() == 1 {
					return blocked()
				}
				return nil, nil
			}
			repository.SetStateLangStore(langStore)
			result := make(chan statelang.StateMachine, 1)
			go func() {
				var machine statelang.StateMachine
				var err error
				if lookup == "latest" {
					machine, err = repository.GetLastVersionStateMachine("order", "tenant")
				} else {
					machine, err = repository.GetStateMachineById("old")
				}
				assert.NoError(t, err)
				result <- machine
			}()
			awaitResult(t, entered)
			current := testMachine("new")
			if lookup == "same ID" {
				current.SetID("old")
			}
			current.SetVersion("2")
			registered := make(chan error, 1)
			go func() { registered <- repository.RegistryStateMachine(current) }()
			require.NoError(t, awaitResult(t, registered))
			unblock()
			loaded := awaitResult(t, result)
			if lookup == "historical ID" {
				require.NotNil(t, loaded)
				assert.Equal(t, previous.ID(), loaded.ID())
				assert.Equal(t, previous.Version(), loaded.Version())
			} else {
				assert.Same(t, current, loaded)
			}
			latest, err := repository.GetLastVersionStateMachine("order", "tenant")
			require.NoError(t, err)
			assert.Same(t, current, latest)
			byID, err := repository.GetStateMachineById(current.ID())
			require.NoError(t, err)
			assert.Same(t, current, byID)
		})
	}
}

func TestRepositoryReaderRegistration(t *testing.T) {
	repository := newStateMachineRepository()
	repository.SetDefaultTenantId("tenant")
	original := testMachine("existing")
	original.SetCreateTime(time.Now())
	langStore := &repositoryStore{
		latest: func(string, string) (statelang.StateMachine, error) { return original, nil },
	}
	repository.SetStateLangStore(langStore)
	require.NoError(t, repository.RegistryStateMachineByReader(strings.NewReader(testDefinition)))
	byName, err := repository.GetLastVersionStateMachine("order", "tenant")
	require.NoError(t, err)
	require.NotNil(t, byName)
	assert.Equal(t, original.ID(), byName.ID())
	assert.Equal(t, original.CreateTime(), byName.CreateTime())
	assert.Equal(t, testDefinition, byName.Content())
	byID, err := repository.GetStateMachineById(original.ID())
	require.NoError(t, err)
	assert.Same(t, byName, byID)
	assert.Zero(t, langStore.writes.Load())
	assert.Zero(t, langStore.idCalls.Load())
	assert.EqualValues(t, 1, langStore.latestCalls.Load())
}

func TestRepositoryReaderErrors(t *testing.T) {
	failure := errors.New("store unavailable")
	for _, stage := range []string{"lookup", "write"} {
		t.Run(stage, func(t *testing.T) {
			repository := newStateMachineRepository()
			langStore := &repositoryStore{writeErr: failure}
			if stage == "lookup" {
				langStore.latest = func(string, string) (statelang.StateMachine, error) { return nil, failure }
			}
			repository.SetStateLangStore(langStore)
			require.ErrorIs(t, repository.RegistryStateMachineByReader(iotest.ErrReader(failure)), failure)
			require.Error(t, repository.RegistryStateMachineByReader(strings.NewReader("{")))
			assert.Zero(t, langStore.latestCalls.Load())

			err := repository.RegistryStateMachineByReader(strings.NewReader(testDefinition))
			require.ErrorIs(t, err, failure)
			assert.EqualValues(t, 1, langStore.latestCalls.Load())
			if stage == "lookup" {
				assert.Zero(t, langStore.writes.Load())
			} else {
				assert.EqualValues(t, 1, langStore.writes.Load())
			}
			repository.mutex.RLock()
			defer repository.mutex.RUnlock()
			assert.Empty(t, repository.stateMachineMapById)
			assert.Empty(t, repository.stateMachineMapByNameAndTenant)
		})
	}
}

func TestRepositoryLoadRetries(t *testing.T) {
	repository := newStateMachineRepository()
	failure := errors.New("read failed")
	invalid := testMachine("id")
	invalid.SetContent("{")
	langStore := &repositoryStore{}
	langStore.latest = func(string, string) (statelang.StateMachine, error) {
		switch langStore.latestCalls.Load() {
		case 1:
			return nil, failure
		case 2, 3:
			return nil, nil
		case 4:
			return invalid, nil
		default:
			return testMachine("id"), nil
		}
	}
	repository.SetStateLangStore(langStore)
	_, err := repository.GetLastVersionStateMachine("order", "tenant")
	require.ErrorIs(t, err, failure)
	missing, err := repository.GetLastVersionStateMachine("order", "tenant")
	require.NoError(t, err)
	assert.Nil(t, missing)
	_, err = repository.GetStateMachineByNameAndTenantId("order", "tenant")
	require.ErrorContains(t, err, "not found")
	machine, err := repository.GetLastVersionStateMachine("order", "tenant")
	require.Error(t, err)
	assert.Same(t, invalid, machine)
	machine, err = repository.GetLastVersionStateMachine("order", "tenant")
	require.NoError(t, err)
	require.NotNil(t, machine)
	assert.Equal(t, "done", machine.StartState())
	assert.EqualValues(t, 5, langStore.latestCalls.Load())
}
