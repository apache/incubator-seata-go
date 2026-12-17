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

package client

import (
	"sync"

	"seata.apache.org/seata-go/v2/pkg/datasource"
	at "seata.apache.org/seata-go/v2/pkg/datasource/sql"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/exec/config"
	"seata.apache.org/seata-go/v2/pkg/discovery"
	"seata.apache.org/seata-go/v2/pkg/integration"
	"seata.apache.org/seata-go/v2/pkg/metrics"
	"seata.apache.org/seata-go/v2/pkg/protocol"
	"seata.apache.org/seata-go/v2/pkg/remoting"
	remoteConfig "seata.apache.org/seata-go/v2/pkg/remoting/config"
	"seata.apache.org/seata-go/v2/pkg/remoting/getty"
	"seata.apache.org/seata-go/v2/pkg/remoting/grpc"
	"seata.apache.org/seata-go/v2/pkg/remoting/loadbalance"
	"seata.apache.org/seata-go/v2/pkg/remoting/processor/client"
	"seata.apache.org/seata-go/v2/pkg/rm"
	gettyRM "seata.apache.org/seata-go/v2/pkg/rm/remoting/getty"
	grpcRM "seata.apache.org/seata-go/v2/pkg/rm/remoting/grpc"
	"seata.apache.org/seata-go/v2/pkg/rm/tcc"
	saga "seata.apache.org/seata-go/v2/pkg/saga/rm"
	"seata.apache.org/seata-go/v2/pkg/tm"
	gettyTM "seata.apache.org/seata-go/v2/pkg/tm/transaction/getty"
	grpcTM "seata.apache.org/seata-go/v2/pkg/tm/transaction/grpc"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

// Init seata client
func Init() {
	InitPath("")
}

// InitPath init client with config path
func InitPath(configFilePath string) {
	cfg := LoadPath(configFilePath)
	initRegistry(cfg)
	initRmClient(cfg)
	initTmClient(cfg)
	initDatasource()
}

var (
	onceInitTmClient   sync.Once
	onceInitRmClient   sync.Once
	onceInitDatasource sync.Once
	onceInitRegistry   sync.Once
)

// InitTmClient init client tm client
func initTmClient(cfg *Config) {
	initTmClientWithMetrics(cfg, metrics.NoopRegistry)
}

func initTmClientWithMetrics(cfg *Config, registry metrics.Registry) {
	onceInitTmClient.Do(func() {
		var manager tm.GlobalTransactionManager
		switch protocol.Protocol(remoteConfig.GetTransportConfig().Protocol) {
		case protocol.ProtocolGRPC:
			manager = &grpcTM.GrpcGlobalTransactionManager{}
		default:
			manager = &gettyTM.GettyGlobalTransactionManager{}
		}
		tm.InitTmWithMetrics(cfg.ClientConfig.TmConfig, manager, registry, cfg.ApplicationID, cfg.TxServiceGroup)
	})
}

// initRemoting init remoting
func initRemoting(cfg *Config) {
	seataConfig := remoteConfig.SeataConfig{
		ApplicationID:        cfg.ApplicationID,
		TxServiceGroup:       cfg.TxServiceGroup,
		ServiceVgroupMapping: cfg.ServiceConfig.VgroupMapping,
		ServiceGrouplist:     cfg.ServiceConfig.Grouplist,
	}

	remoteConfig.InitTransportConfig(&cfg.TransportConfig)
	remoteConfig.InitSeataConfig(&seataConfig)
	switch protocol.Protocol(remoteConfig.GetTransportConfig().Protocol) {
	case protocol.ProtocolGRPC:
		grpc.InitGrpc(&cfg.RemotingConfig)
	default:
		getty.InitGetty(&cfg.RemotingConfig, &seataConfig)
	}
}

// InitRmClient init client rm client
func initRmClient(cfg *Config) {
	initRmClientWithMetrics(cfg, metrics.NoopRegistry)
}

func initRmClientWithMetrics(cfg *Config, registry metrics.Registry) {
	onceInitRmClient.Do(func() {
		log.Init()
		loadbalance.InitLoadBalanceConfig(cfg.ClientConfig.LoadBalanceConfig)
		initRemoting(cfg)
		rmConfig := rm.RmConfig{
			Config:         cfg.ClientConfig.RmConfig,
			ApplicationID:  cfg.ApplicationID,
			TxServiceGroup: cfg.TxServiceGroup,
		}
		config.Init(cfg.ClientConfig.RmConfig.LockConfig)
		var rmRemoting rm.RMRemoting
		switch protocol.Protocol(remoteConfig.GetTransportConfig().Protocol) {
		case protocol.ProtocolGRPC:
			rmRemoting = &grpcRM.GrpcRMRemoting{}
		default:
			rmRemoting = &gettyRM.GettyRMRemoting{}
		}
		rm.InitRmWithMetrics(rmConfig, rmRemoting, registry)
		remoting.RegisterSessionOpenHook(rm.GetRmCacheInstance().RegisterCachedResources)
		client.RegisterProcessor()
		integration.Init()
		tcc.InitTCCWithMetrics(cfg.TCCConfig.FenceConfig, registry)
		saga.InitSaga()
		at.InitATWithMetrics(cfg.ClientConfig.UndoConfig, cfg.AsyncWorkerConfig, registry)
		at.InitXA(cfg.ClientConfig.XaConfig)
	})
}

func initDatasource() {
	onceInitDatasource.Do(func() {
		datasource.Init()
	})
}

func initRegistry(cfg *Config) {
	onceInitRegistry.Do(func() {
		discovery.InitRegistry(&cfg.ServiceConfig, &cfg.RegistryConfig)
	})
}
