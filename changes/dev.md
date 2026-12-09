<!--
 Licensed to the Apache Software Foundation (ASF) under one or more
 contributor license agreements.  See the NOTICE file distributed with
 this work for additional information regarding copyright ownership.
 The ASF licenses this file to You under the Apache License, Version 2.0
 (the "License"); you may not use this file except in compliance with
 the License.  You may obtain a copy of the License at

     http://www.apache.org/licenses/LICENSE-2.0

 Unless required by applicable law or agreed to in writing, software
 distributed under the License is distributed on an "AS IS" BASIS,
 WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 See the License for the specific language governing permissions and
 limitations under the License.
 -->

### Development notes

### dev version

  Seata-go is an easy-to-use, high-performance, open source distributed transaction solution.

  The version is updated as follows:	

### feature：

  - [[#123](https://github.com/apache/incubator-seata-go/pull/123)] add two phase and dubbo
  - support XA branch enrollment for autoCommit statements in a global transaction: each autoCommit statement is registered and prepared as its own complete XA branch (note: N autoCommit statements create N branches at the TC); parameterized statements (which the default go-sql-driver DSN answers with `driver.ErrSkip`) are executed via an in-branch Prepare+Exec fallback so they stay inside the branch
  - support PostgreSQL XA via pgx driver
  - [[#1116](https://github.com/apache/incubator-seata-go/issues/1116)] first-stage Oracle XA support via DBMS_XA (`seata-xa-oracle` driver, go-ora); XA recover not supported yet — in-doubt branches must be resolved manually via DBA_XA_TRANSACTIONS
  - [[#1116](https://github.com/apache/incubator-seata-go/issues/1116)] define lossless Oracle XA XID mapping and lifecycle tracing (`formatID=0x53474F`, direct layout for <=64-byte branch XIDs and compact split layout for full-form IPv6 XIDs up to 118-byte global XIDs, with pre-registration validation) and detach Oracle phase-1 connections after `XA_PREPARE` so phase-2 commit/rollback runs on fresh sessions without holding connections across phases
  - [[#1130](https://github.com/apache/incubator-seata-go/issues/1130)] support MySQL multi-value INSERT in AT mode for composite and mixed primary keys
  - [[#1231](https://github.com/apache/incubator-seata-go/pull/1231)] add a standard-library-only metrics abstraction, a concurrent compact registry, and a no-op registry for opt-in seata-go instrumentation

### bugfix：

  - honor `BackoffRate` in Saga retry definitions while accepting the legacy `BackoffInterval` field
  - prevent a panic when a Saga local service receives a null integer argument
  - upgrade pgx, gRPC, protobuf, WebSocket, logrus, and x/crypto dependencies to address security advisories while preserving Go 1.20 support
  - [[#1198](https://github.com/apache/incubator-seata-go/issues/1198)] isolate each registry service client lifetime; separately retain the public GetInstance singleton and recreate it after Close for direct callers
  - route transactions to their IPv6 coordinator when the transaction ID and connection use different IPv6 address formats
  - [[#1197](https://github.com/apache/incubator-seata-go/pull/1197)] prevent XA rollback errors from panicking after branch cleanup, discard connections after failed rollback, and reset rollback state when a pooled connection starts a new branch
  - [[#128](https://github.com/apache/incubator-seata-go/issues/128)] re-register cached RM resources after remoting sessions reconnect
  - [[#1203](https://github.com/apache/incubator-seata-go/issues/1203)] send TM and RM registration through the reconnected Getty session or gRPC channel in multi-TC clusters
  - [[#1156](https://github.com/apache/incubator-seata-go/issues/1156)] send RM branch failure responses to TC and align their message encoding with the Java wire format
  - [[#1190](https://github.com/apache/incubator-seata-go/issues/1190)] fix UPDATE JOIN after-image queries to use primary keys from before images and correctly handle unmatched outer-join targets
  - [[#1207](https://github.com/apache/incubator-seata-go/pull/1207)] fix metadata cache overwrites across multiple data sources of the same database type and retain schema-qualified PostgreSQL table identities.
  - [[#1201](https://github.com/apache/incubator-seata-go/issues/1201)] report a retryable TCC branch failure when a phase-two action returns false
  - [[#1175](https://github.com/apache/incubator-seata-go/issues/1175)] replace runtime method patching in gRPC and Getty global transaction tests with injected remoting clients, and run the transaction regression tests on the minimum, oldstable, and stable Go toolchains
  - [[#1169](https://github.com/apache/incubator-seata-go/issues/1169)] align gRPC protobuf message types with the Seata protocol
  - [[#1165](https://github.com/apache/incubator-seata-go/issues/1165)] fix incorrect gRPC global commit request message type
  - [[#904](https://github.com/apache/incubator-seata-go/issues/904)] fix "busy buffer" / "driver: bad connection" when a `SELECT ... FOR UPDATE` is followed by another statement under XA autoCommit, by deferring the branch commit (XA END + XA PREPARE) until the query rows are closed
  - [[#130](https://github.com/apache/incubator-seata-go/pull/130)] getty session auto close bug
  - [[#991](https://github.com/apache/incubator-seata-go/issues/991)] fix connection leaks and prevent nil pointer panic in async worker
  - [[#887](https://github.com/apache/incubator-seata-go/issues/887)] make DayValue serialization timezone-stable
  - [[#1157](https://github.com/apache/incubator-seata-go/issues/1157)] prevent TCC RM panic on malformed applicationData during branch commit and rollback
  - [[#1159](https://github.com/apache/incubator-seata-go/issues/1159)] stop leaking message futures when a synchronous request times out or when a message is sent with nobody waiting for a reply, and stop a duplicate response from blocking the transport receive loop
  - [[#1153](https://github.com/apache/incubator-seata-go/issues/1153)] fix a done context making the global transaction second phase report a commit that never reached the TC as success, and panic on rollback
  - [[#1143](https://github.com/apache/incubator-seata-go/issues/1143)] read the xid of `XA RECOVER` as the `[]byte` the MySQL driver actually returns, and close the result set
  - dispatch `ConsistentHashLoadBalance` and `LeastActiveLoadBalance` in `loadbalance.Select()`: both strategies were already implemented and accepted as config values, but missing from the dispatch `switch`, so they silently fell back to random load balancing
  - [[#1073](https://github.com/apache/incubator-seata-go/issues/1073)] fix what the two newly reachable load balancing strategies got wrong: the selection key was read from the whole `RpcMessage` instead of its body, so consistent hashing pinned every request to one TC; `rpc.Status.GetActive` / `GetTotal` read the in-flight counters without `sync/atomic`; the hash circle stayed empty when the first selection saw no session and did not wrap around past the last virtual node
  - [[#1161](https://github.com/apache/incubator-seata-go/pull/1161)] fix context isolation in nested transaction to restore outer launcher commit
  - [[#1251](https://github.com/apache/incubator-seata-go/issues/1251)] regenerate the DBType stringer so DBTypeMARIADB has a name and correct its test expectation

### optimize：

  - preallocate Getty write buffers using the encoded frame size to reduce allocations
  - [[#125](https://github.com/apache/incubator-seata-go/pull/125)] optimize named for the resource manager api and tcc resource

### test:

  - [[#1245](https://github.com/apache/incubator-seata-go/issues/1245)] use an ASF-approved Docker Buildx action for integration tests

  - [[#958](https://github.com/apache/incubator-seata-go/issues/958)] improve test coverage for pkg/rm/tcc/fence/store/db/sql (100%)
  - [[#957](https://github.com/apache/incubator-seata-go/issues/957)] improve test coverage for pkg/rm/tcc/fence/handler (84.5%)
  - [[#955](https://github.com/apache/incubator-seata-go/issues/955)] improve test coverage for pkg/rm/tcc/fence (95.1%)
  - [[#947](https://github.com/apache/incubator-seata-go/issues/947)] improve test coverage for pkg/discovery/mock
  - [[#948](https://github.com/apache/incubator-seata-go/issues/948)] improve test coverage for pkg/integration	

### docs：

  - [[#1243](https://github.com/apache/incubator-seata-go/issues/1243)] retain the upstream GitHub license for the CodeQL starter workflow

  - correct Go-derived source attribution, restore license checks for GitHub configuration, propagate dependency-license check failures, and direct users to approved releases
  - [[#1248](https://github.com/apache/incubator-seata-go/pull/1248)] identify the incubating project in the repository introduction
  - [[#1179](https://github.com/apache/incubator-seata-go/issues/1179)] fix README install command to use the `/v2` module path (`go get seata.apache.org/seata-go/v2@latest`) and correct broken release/issue/PR-template links
  - [[#1250](https://github.com/apache/incubator-seata-go/pull/1250)] correct the contribution branch and document private vulnerability reporting

### contributors:

Thanks to these contributors for their code commits. Please report an unintended omission.  

- [slievrly](https://github.com/slievrly)

Also, we receive many valuable issues, questions and advices from our community. Thanks for you all.	
