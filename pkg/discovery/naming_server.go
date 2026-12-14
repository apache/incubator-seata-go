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

package discovery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	gostnet "github.com/dubbogo/gost/net"
	"go.uber.org/zap"

	"seata.apache.org/seata-go/v2/pkg/util/rand"
)

const (
	httpPrefix               = "http://"
	healthCheckThreshold     = 3
	longPollTimeoutPeriod    = 28 * time.Second
	authorizationHeader      = "Authorization"
	contentTypeJSON          = "application/json"
	namingAddrCacheTTL       = 30 * time.Second
	failureRecoveryThreshold = 3
	maxRetryAttempts         = 3
	retryDelayMs             = 1000
)

type MetaResponse struct {
	Term        int64     `json:"term"`
	ClusterList []Cluster `json:"clusterList"`
}

type Cluster struct {
	ClusterName string `json:"clusterName"`
	ClusterType string `json:"clusterType"`
	UnitData    []Unit `json:"unitData"`
}

type Unit struct {
	UnitName           string             `json:"unitName"`
	NamingInstanceList []NamingServerNode `json:"namingInstanceList"`
}

type NamingServerNode struct {
	Role        ClusterRole            `json:"role"`
	Term        int64                  `json:"term"`
	Transaction Endpoint               `json:"transaction"`
	Control     Endpoint               `json:"control"`
	Internal    Endpoint               `json:"internal"`
	Group       string                 `json:"group"`
	Version     string                 `json:"version"`
	Metadata    map[string]interface{} `json:"metadata"`
	TimeStamp   int64                  `json:"timeStamp"`
	Weight      float64                `json:"weight"`
	Healthy     bool                   `json:"healthy"`
	Unit        string                 `json:"unit"`
}

type Endpoint struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
}

type ExternalEndpoint struct {
	Host            string `json:"host"`
	ControlPort     int    `json:"controlPort"`
	TransactionPort int    `json:"transactionPort"`
}

type ClusterRole string

const (
	ClusterRoleLeader ClusterRole = "LEADER"
	ClusterRoleMember ClusterRole = "MEMBER"
)

type NamingServerClient struct {
	config                   *NamingServerConfig
	logger                   *zap.Logger
	mu                       sync.Mutex
	instance                 *NamingServerClient
	term                     int64
	tokenTimeStamp           int64
	namingAddrCache          string
	namingAddrCacheTimestamp int64

	availableNamingMap sync.Map
	vgroupAddressMap   sync.Map
	listenerServiceMap sync.Map
	subscribedVGroups  sync.Map
	nextListenerID     uint64

	tokenMu  sync.RWMutex
	jwtToken string

	healthCheckTicker *time.Ticker
	closeChan         chan struct{}
	closeOnce         sync.Once
	wg                sync.WaitGroup

	httpClient     *http.Client
	longPollClient *http.Client
}

type NamingListener interface {
	OnEvent(vGroup string) error
}

type namingListenerEntry struct {
	id       uint64
	listener NamingListener
}

type namingWatchState struct {
	stopCh    chan struct{}
	listeners int
	permanent bool
}

type NamingServerRegistryService struct {
	client          *NamingServerClient
	closeOnce       sync.Once
	subscriptionsMu sync.Mutex
	subscriptions   map[*registryChangeSubscription]struct{}
	closed          bool
}

var _ NamingServerRegistry = (*NamingServerRegistryService)(nil)
var _ RegistrySubscriber = (*NamingServerRegistryService)(nil)

func buildNamingServerURL(addr string, elem ...string) (string, error) {
	baseURL := strings.TrimSpace(addr)
	if baseURL == "" {
		return "", fmt.Errorf("naming server address is empty")
	}
	if !strings.Contains(baseURL, "://") {
		baseURL = httpPrefix + baseURL
	}
	return url.JoinPath(baseURL, elem...)
}

func (n *NamingServerRegistryService) Lookup(key string) ([]*ServiceInstance, error) {
	return n.client.Lookup(key)
}

// Subscribe reports NamingServer registry snapshots for a transaction service group.
func (n *NamingServerRegistryService) Subscribe(key string, listener RegistryChangeListener) (RegistrySubscription, error) {
	if listener == nil {
		return nil, fmt.Errorf("registry change listener is nil")
	}
	if n == nil || n.client == nil {
		return nil, fmt.Errorf("naming server client is nil")
	}
	if n.isClosed() {
		return nil, fmt.Errorf("registry service is closed")
	}

	subscription := newRegistryChangeSubscription(listener)
	unsubscribe, err := n.client.subscribe(key, &namingRegistryChangeListener{
		key:          key,
		client:       n.client,
		subscription: subscription,
	}, false)
	if err != nil {
		return nil, err
	}

	instances, err := n.client.lookupInstances(key)
	if err != nil {
		unsubscribe()
		return nil, err
	}
	subscription.initialize(RegistryChangeEvent{Key: key, Instances: instances}, func() {
		unsubscribe()
		n.removeSubscription(subscription)
	})

	n.subscriptionsMu.Lock()
	if n.closed {
		n.subscriptionsMu.Unlock()
		subscription.Unsubscribe()
		return nil, fmt.Errorf("registry service is closed")
	}
	if n.subscriptions == nil {
		n.subscriptions = make(map[*registryChangeSubscription]struct{})
	}
	n.subscriptions[subscription] = struct{}{}
	n.subscriptionsMu.Unlock()

	subscription.start()
	return subscription, nil
}

func (n *NamingServerRegistryService) Close() {
	n.closeOnce.Do(func() {
		n.subscriptionsMu.Lock()
		n.closed = true
		subscriptions := make([]*registryChangeSubscription, 0, len(n.subscriptions))
		for subscription := range n.subscriptions {
			subscriptions = append(subscriptions, subscription)
		}
		n.subscriptions = nil
		n.subscriptionsMu.Unlock()

		for _, subscription := range subscriptions {
			subscription.Unsubscribe()
		}
		n.client.Close()
	})
}

func (n *NamingServerRegistryService) removeSubscription(subscription *registryChangeSubscription) {
	n.subscriptionsMu.Lock()
	delete(n.subscriptions, subscription)
	n.subscriptionsMu.Unlock()
}

func (n *NamingServerRegistryService) isClosed() bool {
	n.subscriptionsMu.Lock()
	defer n.subscriptionsMu.Unlock()
	return n.closed
}

func newNamingServerRegistryService(_ *ServiceConfig, cfg *NamingServerConfig) RegistryService {
	return &NamingServerRegistryService{
		client: newNamingServerClient(cfg),
	}
}

var (
	namingServerInstance *NamingServerClient
	namingServerMu       sync.Mutex
)

// GetInstance returns the process-wide NamingServer client for direct callers.
// It is retained for API compatibility; registry initialization does not use this
// singleton. Each NamingServerRegistryService owns and closes a separate client.
// An active singleton is reused (including its original configuration). After it
// is closed, the next call creates a client using the supplied configuration.
// Callers sharing this client must coordinate Close with all other users.
func GetInstance(config *NamingServerConfig) *NamingServerClient {
	namingServerMu.Lock()
	defer namingServerMu.Unlock()
	if namingServerInstance != nil {
		select {
		case <-namingServerInstance.closeChan:
		default:
			return namingServerInstance
		}
	}
	namingServerInstance = newNamingServerClient(config)
	return namingServerInstance
}

func newNamingServerClient(config *NamingServerConfig) *NamingServerClient {
	client := &NamingServerClient{
		config:            config,
		logger:            zap.L().Named("naming-server-client"),
		closeChan:         make(chan struct{}),
		healthCheckTicker: time.NewTicker(time.Duration(config.HeartbeatPeriod) * time.Millisecond),
		httpClient:        &http.Client{Timeout: 3 * time.Second},
		longPollClient:    &http.Client{Timeout: 30 * time.Second},
	}
	client.initNamingAddrs()
	client.initHealthCheck()
	return client
}

// resetInstance resets only the direct-call singleton for tests. It does not
// close registry-owned clients or clear their address caches.
func resetInstance() {
	namingServerMu.Lock()
	client := namingServerInstance
	namingServerInstance = nil
	namingServerMu.Unlock()
	if client != nil {
		client.Close()
		client.mu.Lock()
		client.clearNamingAddrCache()
		client.mu.Unlock()
	}
}

func (c *NamingServerClient) initNamingAddrs() {
	addrs := c.getNamingAddrs()
	for _, addr := range addrs {
		c.availableNamingMap.Store(addr, int32(0))
	}
}

func (c *NamingServerClient) initHealthCheck() {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		for {
			select {
			case <-c.healthCheckTicker.C:
				urlList := c.getNamingAddrs()
				c.checkAvailableNamingAddr(urlList)
			case <-c.closeChan:
				return
			}
		}
	}()
}

func (c *NamingServerClient) checkAvailableNamingAddr(urlList []string) {
	for _, addr := range urlList {
		isHealthy := c.doHealthCheck(addr)

		val, _ := c.availableNamingMap.LoadOrStore(addr, int32(0))
		failCount := val.(int32)

		if !isHealthy {
			newFailCount := atomic.AddInt32(&failCount, 1)
			c.availableNamingMap.Store(addr, newFailCount)
			if newFailCount == 1 {
				c.logger.Warn("naming server check failed", zap.String("addr", addr), zap.Int32("failCount", newFailCount))
			} else if newFailCount >= healthCheckThreshold {
				c.logger.Error("naming server offline", zap.String("addr", addr), zap.Int32("failCount", newFailCount))
				c.mu.Lock()
				if c.namingAddrCache == addr {
					c.clearNamingAddrCache()
				}
				c.mu.Unlock()
			}
		} else {
			if failCount > 0 {
				c.availableNamingMap.Store(addr, int32(0))
				c.logger.Info("naming server recovered", zap.String("addr", addr), zap.Int32("previousFailCount", failCount))
			}
		}
	}
}

func (c *NamingServerClient) doHealthCheck(addr string) bool {
	checkURL, err := buildNamingServerURL(addr, "naming", "v1", "health")
	if err != nil {
		c.logger.Error("build health check url failed", zap.String("addr", addr), zap.Error(err))
		return false
	}

	req, err := http.NewRequest(http.MethodGet, checkURL, nil)
	if err != nil {
		c.logger.Error("create health check request failed", zap.Error(err))
		return false
	}
	req.Header.Set("Content-Type", contentTypeJSON)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		c.logger.Error("health check failed", zap.String("addr", addr), zap.Error(err))
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func (c *NamingServerClient) getNamingAddrs() []string {
	parts := strings.Split(c.config.ServerAddr, ",")
	addrs := make([]string, 0, len(parts))
	for _, part := range parts {
		addr := strings.TrimSpace(part)
		if addr == "" {
			continue
		}
		addrs = append(addrs, addr)
	}
	return addrs
}

func (c *NamingServerClient) Lookup(vGroup string) ([]*ServiceInstance, error) {
	if err := c.Subscribe(vGroup, nil); err != nil {
		return nil, fmt.Errorf("subscribe failed: %w", err)
	}

	return c.lookupInstances(vGroup)
}

func (c *NamingServerClient) lookupInstances(vGroup string) ([]*ServiceInstance, error) {
	val, ok := c.vgroupAddressMap.Load(vGroup)
	if !ok {
		if err := c.RefreshGroup(vGroup); err != nil {
			return nil, fmt.Errorf("refresh group failed: %w", err)
		}
		val, ok = c.vgroupAddressMap.Load(vGroup)
		if !ok {
			return nil, errors.New("no nodes found for vgroup")
		}
	}

	nodes := val.([]NamingServerNode)

	var instances []*ServiceInstance
	for _, node := range nodes {
		if !node.Healthy {
			continue
		}

		if node.Transaction.Host == "" || node.Transaction.Port <= 0 || node.Transaction.Port > 65535 {
			c.logger.Warn("invalid node address", zap.String("host", node.Transaction.Host), zap.Int("port", node.Transaction.Port))
			continue
		}

		instances = append(instances, &ServiceInstance{
			Addr: node.Transaction.Host,
			Port: node.Transaction.Port,
		})
	}
	return instances, nil
}

func (c *NamingServerClient) RefreshGroup(vGroup string) error {
	namingAddr, err := c.getNamingAddr()
	if err != nil {
		return err
	}

	if c.isTokenExpired() {
		if err := c.RefreshToken(namingAddr); err != nil {
			return err
		}
	}

	params := url.Values{}
	params.Add("vGroup", vGroup)
	params.Add("namespace", c.config.Namespace)

	discoveryURL, err := buildNamingServerURL(namingAddr, "naming", "v1", "discovery")
	if err != nil {
		return err
	}
	discoveryReqURL, err := url.Parse(discoveryURL)
	if err != nil {
		return fmt.Errorf("parse discovery url failed: %w", err)
	}
	discoveryReqURL.RawQuery = params.Encode()

	req, err := http.NewRequest(http.MethodGet, discoveryReqURL.String(), nil)
	if err != nil {
		return err
	}
	if jwtToken := c.getJWTToken(); jwtToken != "" {
		req.Header.Set(authorizationHeader, jwtToken)
	}
	req.Header.Set("Content-Type", contentTypeJSON)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("discovery request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized {
			return fmt.Errorf("discovery failed: unauthorized (401), authentication required. please configure username and password in the naming server config")
		}
		return fmt.Errorf("discovery failed, status: %d", resp.StatusCode)
	}

	var metaResp MetaResponse
	if err := json.NewDecoder(resp.Body).Decode(&metaResp); err != nil {
		return fmt.Errorf("decode meta response failed: %w", err)
	}

	return c.handleMetadata(&metaResp, vGroup)
}

func (c *NamingServerClient) getNamingAddr() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now().UnixMilli()

	if c.namingAddrCache != "" &&
		now-c.namingAddrCacheTimestamp < namingAddrCacheTTL.Milliseconds() {

		if val, ok := c.availableNamingMap.Load(c.namingAddrCache); ok {
			failCount := val.(int32)
			if failCount < healthCheckThreshold {
				return c.namingAddrCache, nil
			}
		}

		c.clearNamingAddrCache()
	}

	var availableAddrs []string
	c.availableNamingMap.Range(func(key, value interface{}) bool {
		addr := key.(string)
		failCount := value.(int32)
		if failCount < healthCheckThreshold {
			availableAddrs = append(availableAddrs, addr)
		}
		return true
	})

	if len(availableAddrs) == 0 {
		return "", errors.New("no available naming server")
	}

	addr := availableAddrs[rand.RandIntn(len(availableAddrs))]
	c.namingAddrCache = addr
	c.namingAddrCacheTimestamp = now
	return addr, nil
}

func (c *NamingServerClient) clearNamingAddrCache() {
	c.namingAddrCache = ""
	c.namingAddrCacheTimestamp = 0
}

func (c *NamingServerClient) getJWTToken() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.jwtToken
}

func (c *NamingServerClient) setJWTToken(token string) {
	c.tokenMu.Lock()
	c.jwtToken = token
	c.tokenMu.Unlock()
}

func (c *NamingServerClient) isTokenExpired() bool {
	if c.config.Username == "" || c.config.Password == "" {
		return false
	}

	ts := atomic.LoadInt64(&c.tokenTimeStamp)
	if ts == 0 {
		return true
	}

	return time.Now().UnixMilli() >= ts+c.config.TokenValidityInMilliseconds
}

func (c *NamingServerClient) RefreshToken(addr string) error {
	if c.config.Username == "" || c.config.Password == "" {
		return nil
	}

	var lastErr error
	for attempt := 1; attempt <= maxRetryAttempts; attempt++ {
		err := c.doRefreshToken(addr)
		if err == nil {
			return nil
		}

		lastErr = err
		if attempt < maxRetryAttempts {
			c.logger.Warn("token refresh failed, retrying",
				zap.String("addr", addr),
				zap.Int("attempt", attempt),
				zap.Error(err))
			time.Sleep(time.Duration(retryDelayMs*attempt) * time.Millisecond)
		}
	}

	c.logger.Error("token refresh failed after all retries",
		zap.String("addr", addr),
		zap.Int("maxAttempts", maxRetryAttempts),
		zap.Error(lastErr))
	return fmt.Errorf("token refresh failed after %d attempts: %w", maxRetryAttempts, lastErr)
}

func (c *NamingServerClient) doRefreshToken(addr string) error {
	loginURL, err := buildNamingServerURL(addr, "api", "v1", "auth", "login")
	if err != nil {
		return err
	}

	loginReq := struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{
		Username: c.config.Username,
		Password: c.config.Password,
	}

	body, err := json.Marshal(loginReq)
	if err != nil {
		return fmt.Errorf("marshal login request failed: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, loginURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", contentTypeJSON)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("login request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		c.logger.Error("login request failed",
			zap.String("addr", addr),
			zap.Int("statusCode", resp.StatusCode),
			zap.String("username", c.config.Username))
		return fmt.Errorf("authentication failed: status %d", resp.StatusCode)
	}

	var loginResp struct {
		Success bool        `json:"success"`
		Data    string      `json:"data"`
		Code    interface{} `json:"code"`
		Msg     string      `json:"msg"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&loginResp); err != nil {
		return fmt.Errorf("decode login response failed: %w", err)
	}

	c.logger.Debug("login response received",
		zap.Bool("success", loginResp.Success),
		zap.String("code", fmt.Sprint(loginResp.Code)),
		zap.String("msg", loginResp.Msg),
		zap.Bool("tokenPresent", loginResp.Data != ""),
		zap.Int("tokenLength", len(loginResp.Data)))

	if !loginResp.Success {
		errMsg := fmt.Sprintf("authentication failed: success=false, msg=%s", loginResp.Msg)
		c.logger.Error(errMsg)
		return fmt.Errorf("authentication failed: success=false, msg=%s", loginResp.Msg)
	}
	if loginResp.Data == "" {
		return fmt.Errorf("authentication failed: token is empty")
	}

	c.setJWTToken(loginResp.Data)
	atomic.StoreInt64(&c.tokenTimeStamp, time.Now().UnixMilli())
	c.logger.Info("token refreshed successfully", zap.String("addr", addr))
	return nil
}

func (c *NamingServerClient) handleMetadata(metaResp *MetaResponse, vGroup string) error {
	if metaResp.Term > 0 {
		atomic.StoreInt64(&c.term, metaResp.Term)
	}

	var newNodes []NamingServerNode
	for _, cluster := range metaResp.ClusterList {
		for _, unit := range cluster.UnitData {
			for _, node := range unit.NamingInstanceList {
				if (node.Role == ClusterRoleLeader && node.Term >= atomic.LoadInt64(&c.term)) ||
					node.Role == ClusterRoleMember {
					newNodes = append(newNodes, node)
				}
			}
		}
	}

	c.vgroupAddressMap.Store(vGroup, newNodes)
	return nil
}

func (c *NamingServerClient) Subscribe(vGroup string, listener NamingListener) error {
	_, err := c.subscribe(vGroup, listener, true)
	return err
}

func (c *NamingServerClient) subscribe(vGroup string, listener NamingListener, permanent bool) (func(), error) {
	var listenerID uint64
	var state *namingWatchState
	startWatch := false

	c.mu.Lock()
	if listener != nil {
		listenerID = atomic.AddUint64(&c.nextListenerID, 1)
		var listeners []namingListenerEntry
		if val, ok := c.listenerServiceMap.Load(vGroup); ok {
			listeners = append(listeners, val.([]namingListenerEntry)...)
		}
		listeners = append(listeners, namingListenerEntry{id: listenerID, listener: listener})
		c.listenerServiceMap.Store(vGroup, listeners)
	}
	if val, ok := c.subscribedVGroups.Load(vGroup); ok {
		state = val.(*namingWatchState)
	} else {
		state = &namingWatchState{stopCh: make(chan struct{})}
		c.subscribedVGroups.Store(vGroup, state)
		startWatch = true
	}
	if listenerID != 0 {
		state.listeners++
	}
	if permanent {
		state.permanent = true
	}
	c.mu.Unlock()

	if startWatch {
		c.wg.Add(1)
		go c.watchLoop(vGroup, state.stopCh)
	}

	return func() {
		if listenerID != 0 {
			c.unsubscribe(vGroup, listenerID)
		}
	}, nil
}

func (c *NamingServerClient) unsubscribe(vGroup string, listenerID uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	val, ok := c.listenerServiceMap.Load(vGroup)
	if !ok {
		return
	}
	listeners := val.([]namingListenerEntry)
	next := make([]namingListenerEntry, 0, len(listeners))
	for _, entry := range listeners {
		if entry.id != listenerID {
			next = append(next, entry)
		}
	}
	if len(next) == 0 {
		c.listenerServiceMap.Delete(vGroup)
	} else {
		c.listenerServiceMap.Store(vGroup, next)
	}

	val, ok = c.subscribedVGroups.Load(vGroup)
	if !ok {
		return
	}
	state := val.(*namingWatchState)
	if state.listeners > 0 {
		state.listeners--
	}
	if state.listeners == 0 && !state.permanent {
		c.subscribedVGroups.Delete(vGroup)
		close(state.stopCh)
	}
}

func (c *NamingServerClient) watchLoop(vGroup string, stopCh <-chan struct{}) {
	defer c.wg.Done()
	var retryCount int

	for {
		select {
		case <-c.closeChan:
			return
		case <-stopCh:
			return
		default:
		}

		changed, err := c.Watch(vGroup)
		if err != nil {
			retryCount++
			if retryCount > failureRecoveryThreshold {
				c.logger.Error("watch failed continuously, will retry",
					zap.Error(err), zap.Int("retryCount", retryCount))
				select {
				case <-time.After(time.Duration(retryDelayMs) * time.Millisecond):
				case <-c.closeChan:
					return
				case <-stopCh:
					return
				}
			} else {
				c.logger.Warn("watch error, will retry immediately", zap.Error(err))
			}
			continue
		}

		retryCount = 0

		if changed {
			if err := c.RefreshGroup(vGroup); err != nil {
				c.logger.Error("refresh group failed in watch", zap.Error(err))
				continue
			}
			val, ok := c.listenerServiceMap.Load(vGroup)
			if !ok {
				continue
			}
			for _, entry := range val.([]namingListenerEntry) {
				if err := entry.listener.OnEvent(vGroup); err != nil {
					c.logger.Warn("listener callback failed", zap.Error(err))
				}
			}
		}
	}
}

func (c *NamingServerClient) Watch(vGroup string) (bool, error) {
	namingAddr, err := c.getNamingAddr()
	if err != nil {
		return false, err
	}

	if c.isTokenExpired() {
		if err := c.RefreshToken(namingAddr); err != nil {
			return false, err
		}
	}

	clientIP, err := gostnet.GetLocalIP()
	if err != nil {
		return false, fmt.Errorf("failed to get local IP: %w", err)
	}

	params := url.Values{}
	params.Add("vGroup", vGroup)
	params.Add("clientTerm", strconv.FormatInt(atomic.LoadInt64(&c.term), 10))
	params.Add("timeout", strconv.FormatInt(longPollTimeoutPeriod.Milliseconds(), 10))
	params.Add("clientAddr", clientIP)

	watchURL, err := buildNamingServerURL(namingAddr, "naming", "v1", "watch")
	if err != nil {
		return false, err
	}
	watchReqURL, err := url.Parse(watchURL)
	if err != nil {
		return false, fmt.Errorf("parse watch url failed: %w", err)
	}
	watchReqURL.RawQuery = params.Encode()

	req, err := http.NewRequest(http.MethodPost, watchReqURL.String(), nil)
	if err != nil {
		return false, err
	}
	if jwtToken := c.getJWTToken(); jwtToken != "" {
		req.Header.Set(authorizationHeader, jwtToken)
	}
	req.Header.Set("Content-Type", contentTypeJSON)

	resp, err := c.longPollClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("watch request failed: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotModified:
		return false, nil
	case http.StatusUnauthorized:
		return false, fmt.Errorf("watch failed: unauthorized (401), token may have expired or authentication is required")
	default:
		return false, fmt.Errorf("watch request failed with status code: %d", resp.StatusCode)
	}
}

func (c *NamingServerClient) Close() {
	c.closeOnce.Do(func() {
		if c.closeChan != nil {
			close(c.closeChan)
		}
		if c.healthCheckTicker != nil {
			c.healthCheckTicker.Stop()
		}
		c.wg.Wait()
		if c.logger != nil {
			c.logger.Info("naming server client closed")
		}
	})
}

func (n *NamingServerRegistryService) Register(instance *ServiceInstance) error {
	return errors.New("register is not supported by NamingServerRegistryService")
}

func (n *NamingServerRegistryService) Deregister(instance *ServiceInstance) error {
	return errors.New("deregister is not supported by NamingServerRegistryService")
}

func (n *NamingServerRegistryService) doHealthCheck(addr string) bool {
	return n.client.doHealthCheck(addr)
}

func (n *NamingServerRegistryService) RefreshToken(addr string) error {
	return n.client.RefreshToken(addr)
}

func (n *NamingServerRegistryService) RefreshGroup(vGroup string) error {
	return n.client.RefreshGroup(vGroup)
}

func (n *NamingServerRegistryService) Watch(vGroup string) (bool, error) {
	return n.client.Watch(vGroup)
}

type namingRegistryChangeListener struct {
	key          string
	client       *NamingServerClient
	subscription *registryChangeSubscription
}

func (l *namingRegistryChangeListener) OnEvent(vGroup string) error {
	instances, err := l.client.lookupInstances(vGroup)
	if err != nil {
		return err
	}
	l.subscription.publish(RegistryChangeEvent{Key: l.key, Instances: instances})
	return nil
}
