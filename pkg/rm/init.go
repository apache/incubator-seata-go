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

package rm

import "seata.apache.org/seata-go/v2/pkg/metrics"

var rmConfig RmConfig

type RmConfig struct {
	Config

	ApplicationID  string
	TxServiceGroup string
}

// InitRmClient init seata rm client
func InitRm(cfg RmConfig) {
	rmConfig = cfg
}

// InitRmWithMetrics initializes RM configuration, wraps remoting calls, and
// configures metrics for resource managers registered afterward.
func InitRmWithMetrics(cfg RmConfig, remoting RMRemoting, registry metrics.Registry) {
	InitRm(cfg)
	if remoting != nil {
		SetRMRemotingInstance(NewMetricsRMRemoting(remoting, registry))
	}
	GetRmCacheInstance().ConfigureMetrics(registry, cfg.ApplicationID, cfg.TxServiceGroup)
}

func GetRmConfig() RmConfig {
	return rmConfig
}

// GetRmAppAndGroup returns current RM applicationId and txServiceGroup
func GetRmAppAndGroup() (string, string) {
	return rmConfig.ApplicationID, rmConfig.TxServiceGroup
}
