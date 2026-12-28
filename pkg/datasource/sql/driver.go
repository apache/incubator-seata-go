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

package sql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	go_ora "github.com/sijms/go-ora/v2"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource"
	mysql2 "seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource/mysql"
	postgres2 "seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource/postgres"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/undo"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/util"
	"seata.apache.org/seata-go/v2/pkg/protocol/branch"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

var (
	oracleConnStrSIDPattern     = regexp.MustCompile(`(?i)\bSID\s*=\s*([^\s)]+)`)
	oracleConnStrServicePattern = regexp.MustCompile(`(?i)SERVICE[_[:space:]]*NAME\s*=\s*([^\s)]+)`)
	oracleConnStrHostPattern    = regexp.MustCompile(`(?i)\bHOST\s*=\s*([^\s)]+)`)
	oracleConnStrPortPattern    = regexp.MustCompile(`(?i)\bPORT\s*=\s*([^\s)]+)`)
	oracleJDBCServerPattern     = regexp.MustCompile(`(?i)@//([^/]+)`)
)

const (
	// SeataATMySQLDriver MySQL driver for AT mode
	SeataATMySQLDriver = "seata-at-mysql"
	// SeataATPostgresDriver PostgreSQL driver for AT mode
	SeataATPostgresDriver = "seata-at-postgres"
	// SeataXAMySQLDriver MySQL driver for XA mode
	SeataXAMySQLDriver = "seata-xa-mysql"
	// SeataXAPostgresDriver PostgreSQL driver for XA mode
	SeataXAPostgresDriver = "seata-xa-postgres"
	// SeataXAKingbaseDriver KingbaseES driver for XA mode
	SeataXAKingbaseDriver = "seata-xa-kingbase"
	// SeataXAOracleDriver Oracle driver for XA mode
	SeataXAOracleDriver = "seata-xa-oracle"
)

type driverDescriptor struct {
	dbType            types.DBType
	target            driver.Driver
	parseDBName       func(dsn string) (string, error)
	parseResourceID   func(dsn string) (string, error)
	newTableMetaCache func(db *sql.DB, dbName string) datasource.TableMetaCache
}

var (
	mySQLDriverDescriptor = driverDescriptor{
		dbType:      types.DBTypeMySQL,
		target:      mysql.MySQLDriver{},
		parseDBName: parseMySQLDBName,
		newTableMetaCache: func(db *sql.DB, dbName string) datasource.TableMetaCache {
			return mysql2.NewTableMetaInstance(db, &mysql.Config{DBName: dbName})
		},
	}
	postgresDriverDescriptor = driverDescriptor{
		dbType:      types.DBTypePostgreSQL,
		target:      stdlib.GetDefaultDriver(),
		parseDBName: parsePostgresDBName,
		newTableMetaCache: func(db *sql.DB, dbName string) datasource.TableMetaCache {
			return postgres2.NewTableMetaInstance(db, dbName)
		},
	}
	kingbaseDriverDescriptor = driverDescriptor{
		dbType:          types.DBTypeKingbase,
		target:          stdlib.GetDefaultDriver(),
		parseDBName:     parseKingbaseDBName,
		parseResourceID: parseKingbaseResourceID,
	}
	// Built-in AT dialects are fixed at initialization.
	atDialects = map[string]driverDescriptor{
		SeataATMySQLDriver:    mySQLDriverDescriptor,
		SeataATPostgresDriver: postgresDriverDescriptor,
	}
	oracleDriverDescriptor = driverDescriptor{
		dbType:      types.DBTypeOracle,
		target:      &go_ora.OracleDriver{},
		parseDBName: parseOracleDBName,
	}
)

func initDriver() {
	for name := range atDialects {
		sql.Register(name, &seataATDriver{name: name})
	}

	sql.Register(SeataXAMySQLDriver, &seataXADriver{
		seataDriver: &seataDriver{
			branchType: branch.BranchTypeXA,
			transType:  types.XAMode,
			descriptor: mySQLDriverDescriptor,
			target:     mysql.MySQLDriver{},
			targetName: "mysql",
		},
	})

	sql.Register(SeataXAPostgresDriver, &seataXADriver{
		seataDriver: &seataDriver{
			branchType: branch.BranchTypeXA,
			transType:  types.XAMode,
			descriptor: postgresDriverDescriptor,
			target:     stdlib.GetDefaultDriver(),
			targetName: "pgx",
		},
	})

	sql.Register(SeataXAKingbaseDriver, &seataXADriver{
		seataDriver: &seataDriver{
			branchType: branch.BranchTypeXA,
			transType:  types.XAMode,
			descriptor: kingbaseDriverDescriptor,
			target:     stdlib.GetDefaultDriver(),
			targetName: "pgx",
		},
	})

	sql.Register(SeataXAOracleDriver, &seataXADriver{
		seataDriver: &seataDriver{
			branchType: branch.BranchTypeXA,
			transType:  types.XAMode,
			descriptor: oracleDriverDescriptor,
			target:     &go_ora.OracleDriver{},
			targetName: "oracle",
		},
	})
}

type seataATDriver struct {
	name string
}

func (d *seataATDriver) Open(string) (driver.Conn, error) {
	return nil, errDriverOpenUnsupported
}

func (d *seataATDriver) OpenConnector(dsn string) (driver.Connector, error) {
	dialect, ok := atDialects[d.name]
	if !ok {
		return nil, fmt.Errorf("unknown AT driver %q", d.name)
	}

	baseDriver := &seataDriver{
		branchType: branch.BranchTypeAT,
		transType:  types.ATMode,
		descriptor: dialect,
	}
	connector, err := baseDriver.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}

	return &seataATConnector{
		seataConnector: connector.(*seataConnector),
		driverName:     d.name,
	}, nil
}

type seataXADriver struct {
	*seataDriver
}

func (d *seataXADriver) OpenConnector(name string) (c driver.Connector, err error) {
	connector, err := d.seataDriver.OpenConnector(name)
	if err != nil {
		return nil, err
	}

	_connector, _ := connector.(*seataConnector)
	_connector.transType = types.XAMode

	return &seataXAConnector{
		seataConnector: _connector,
	}, nil
}

type seataDriver struct {
	branchType branch.BranchType
	transType  types.TransactionMode
	descriptor driverDescriptor
	target     driver.Driver
	targetName string
}

var errDriverOpenUnsupported = errors.New("operation unsupport.")

// Open never be called, because seataDriver implemented dri.DriverContext interface.
// reference package: datasource/sql [https://cs.opensource.google/go/go/+/master:src/database/sql/sql.go;l=813]
// and maybe the sql.BD will be call Driver() method, but it obtain the Driver is fron Connector that is proxed by seataConnector.
func (d *seataDriver) Open(name string) (driver.Conn, error) {
	return nil, errDriverOpenUnsupported
}

func (d *seataDriver) OpenConnector(name string) (driver.Connector, error) {
	dbType := d.descriptor.dbType
	if d.descriptor.target == nil || dbType == types.DBTypeUnknown {
		return nil, fmt.Errorf("unsupport conn type %d", dbType)
	}
	var connector driver.Connector = &dsnConnector{dsn: name, driver: d.descriptor.target}
	if driverCtx, ok := d.descriptor.target.(driver.DriverContext); ok {
		target, err := driverCtx.OpenConnector(name)
		if err != nil {
			log.Errorf("open connector: %v", err)
			return nil, err
		}
		connector = target
	}

	return d.getOpenConnectorProxy(connector, dbType, sql.OpenDB(connector), name)
}

func (d *seataDriver) getOpenConnectorProxy(connector driver.Connector, dbType types.DBType,
	db *sql.DB, dataSourceName string) (_ driver.Connector, err error) {
	var metaCache datasource.TableMetaCache
	var undoMgr undo.UndoLogManager
	published := false
	if d.branchType == branch.BranchTypeAT {
		defer func() {
			if published {
				return
			}
			var cacheErr error
			if metaCache != nil {
				cacheErr = metaCache.Destroy()
			}
			var closeErr error
			if db != nil {
				closeErr = db.Close()
			}
			if err != nil && (cacheErr != nil || closeErr != nil) {
				err = errors.Join(err, cacheErr, closeErr)
			}
		}()
		undoMgr, err = undo.GetUndoLogManager(dbType)
		if err != nil {
			return nil, fmt.Errorf("resolve AT undo log manager for %s: %w", dbType, err)
		}
	}
	dbName, err := d.descriptor.parseDBName(dataSourceName)
	if err != nil {
		return nil, fmt.Errorf("parse db name: %w", err)
	}
	resourceID := parseResourceID(dataSourceName, dbType)
	if d.descriptor.parseResourceID != nil {
		resourceID, err = d.descriptor.parseResourceID(dataSourceName)
		if err != nil {
			return nil, fmt.Errorf("parse resource id: %w", err)
		}
	}
	options := []dbOption{
		withResourceID(resourceID),
		withTarget(db),
		withBranchType(d.branchType),
		withDBType(dbType),
		withDBName(dbName),
		withConnector(connector),
	}
	if d.descriptor.newTableMetaCache != nil {
		metaCache = d.descriptor.newTableMetaCache(db, dbName)
		options = append(options, withTableMetaCache(metaCache))
	}
	res, err := newResource(options...)
	if err != nil {
		log.Errorf("create new resource: %v", err)
		return nil, err
	}

	res.undoLogMgr = undoMgr
	if err = datasource.GetDataSourceManager(d.branchType).RegisterResource(res); err != nil {
		log.Errorf("register resource: %v", err)
		return nil, err
	}
	published = true
	return &seataConnector{
		transType:    d.transType,
		branchType:   d.branchType,
		res:          res,
		driver:       d,
		target:       connector,
		targetDriver: d.target,
		targetName:   d.targetName,
		dbType:       dbType,
		dbName:       dbName,
	}, nil
}

func parseMySQLDBName(dsn string) (string, error) {
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		return "", err
	}
	return cfg.DBName, nil
}

func parsePostgresDBName(dsn string) (string, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "", err
	}
	return cfg.Database, nil
}

func parseKingbaseDBName(dsn string) (string, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "", err
	}
	return cfg.Database, nil
}

func parseKingbaseResourceID(dsn string) (string, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "", err
	}

	resourceURL := url.URL{
		Scheme: "kingbase",
		Host:   net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port))),
		Path:   "/" + cfg.Database,
	}
	return resourceURL.String(), nil

}

func parseOracleDBName(dsn string) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil {
		return "", err
	}
	return oracleDatabaseName(u), nil
}

func (d *seataDriver) getTargetDriverName() string {
	return d.targetName
}

type dsnConnector struct {
	dsn    string
	driver driver.Driver
}

func (t *dsnConnector) Connect(_ context.Context) (driver.Conn, error) {
	return t.driver.Open(t.dsn)
}

func (t *dsnConnector) Driver() driver.Driver {
	return t.driver
}

func parseResourceID(dsn string, dbType types.DBType) string {
	if dbType == types.DBTypeOracle {
		if res := oracleResourceID(dsn); res != "" {
			return strings.ReplaceAll(res, ",", "|")
		}
	}
	i := strings.Index(dsn, "?")
	res := dsn
	if i > 0 {
		res = dsn[:i]
	}
	return strings.ReplaceAll(res, ",", "|")
}

func oracleResourceID(dsn string) string {
	u, err := url.Parse(dsn)
	if err != nil {
		return ""
	}
	if dbName := oracleDatabaseName(u); dbName != "" {
		if server := oracleServerName(u.Query()); server != "" {
			u.Host = server
		}
		u.Path = "/" + dbName
		u.RawQuery = ""
		return u.String()
	}
	return ""
}

func oracleDatabaseName(u *url.URL) string {
	if dbName := oracleQueryDatabaseName(u.Query()); dbName != "" {
		return dbName
	}
	if dbName := oracleConnStrDatabaseName(u.Query()); dbName != "" {
		return dbName
	}
	return strings.Trim(u.Path, "/")
}

func oracleQueryDatabaseName(query url.Values) string {
	return oracleQueryValue(query, "SID", "SERVICE NAME")
}

func oracleConnStrDatabaseName(query url.Values) string {
	for key, values := range query {
		if normalizeOracleQueryKey(key) != "CONNSTR" {
			continue
		}
		for _, value := range values {
			if dbName := oracleDatabaseNameFromConnStr(value); dbName != "" {
				return dbName
			}
		}
	}
	return ""
}

func oracleServerName(query url.Values) string {
	if server := oracleQueryValue(query, "SERVER"); server != "" {
		return server
	}
	for key, values := range query {
		if normalizeOracleQueryKey(key) != "CONNSTR" {
			continue
		}
		for _, value := range values {
			if server := oracleServerNameFromConnStr(value); server != "" {
				return server
			}
		}
	}
	return ""
}

func oracleServerNameFromConnStr(connStr string) string {
	if server := oracleConnStrPatternValue(oracleJDBCServerPattern, connStr); server != "" {
		return server
	}
	host := oracleConnStrPatternValue(oracleConnStrHostPattern, connStr)
	if host == "" {
		return ""
	}
	if port := oracleConnStrPatternValue(oracleConnStrPortPattern, connStr); port != "" {
		return host + ":" + port
	}
	return host
}

func oracleDatabaseNameFromConnStr(connStr string) string {
	connStr = strings.TrimSpace(connStr)
	if connStr == "" {
		return ""
	}
	if dbName := oracleConnStrPatternValue(oracleConnStrSIDPattern, connStr); dbName != "" {
		return dbName
	}
	if dbName := oracleConnStrPatternValue(oracleConnStrServicePattern, connStr); dbName != "" {
		return dbName
	}
	return oracleConnStrPathDatabaseName(connStr)
}

func oracleConnStrPatternValue(pattern *regexp.Regexp, connStr string) string {
	matches := pattern.FindStringSubmatch(connStr)
	if len(matches) < 2 {
		return ""
	}
	return oracleCleanDatabaseName(matches[1])
}

func oracleConnStrPathDatabaseName(connStr string) string {
	idx := strings.LastIndex(connStr, "/")
	if idx < 0 || idx == len(connStr)-1 {
		return ""
	}
	dbName := connStr[idx+1:]
	if end := strings.IndexAny(dbName, "?)"); end >= 0 {
		dbName = dbName[:end]
	}
	return oracleCleanDatabaseName(dbName)
}

func oracleCleanDatabaseName(dbName string) string {
	return strings.Trim(strings.TrimSpace(dbName), `"'`)
}

func oracleQueryValue(query url.Values, names ...string) string {
	for _, name := range names {
		for key, values := range query {
			if normalizeOracleQueryKey(key) != name {
				continue
			}
			for _, value := range values {
				if value = strings.TrimSpace(value); value != "" {
					return value
				}
			}
		}
	}
	return ""
}

func normalizeOracleQueryKey(key string) string {
	key = strings.ReplaceAll(key, "_", " ")
	return strings.ToUpper(strings.Join(strings.Fields(key), " "))
}

func selectDBVersion(ctx context.Context, conn driver.Conn) (string, error) {
	var rowsi driver.Rows
	var err error

	queryerCtx, ok := conn.(driver.QueryerContext)
	var queryer driver.Queryer
	if !ok {
		queryer, ok = conn.(driver.Queryer)
	}
	if ok {
		rowsi, err = util.CtxDriverQuery(ctx, queryerCtx, queryer, "SELECT VERSION()", nil)
		defer func() {
			if rowsi != nil {
				rowsi.Close()
			}
		}()
		if err != nil {
			log.Errorf("ctx driver query: %+v", err)
			return "", err
		}
	} else {
		log.Errorf("target conn should been driver.QueryerContext or driver.Queryer")
		return "", fmt.Errorf("invalid conn")
	}

	dest := make([]driver.Value, 1)
	var version string
	if err = rowsi.Next(dest); err != nil {
		if err == io.EOF {
			return version, nil
		}
		return "", err
	}
	if len(dest) != 1 {
		return "", errors.New("get db version is not column 1")
	}

	switch reflect.TypeOf(dest[0]).Kind() {
	case reflect.Slice, reflect.Array:
		val := reflect.ValueOf(dest[0]).Bytes()
		version = string(val)
	case reflect.String:
		version = reflect.ValueOf(dest[0]).String()
	default:
		return "", errors.New("get db version is not a string")
	}

	return version, nil
}
