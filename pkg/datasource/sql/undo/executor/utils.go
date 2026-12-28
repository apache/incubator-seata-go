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

package executor

import (
	"fmt"
	"strings"
	"time"

	"seata.apache.org/seata-go/v2/pkg/datasource/sql/datasource"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/types"
	"seata.apache.org/seata-go/v2/pkg/datasource/sql/util"
	"seata.apache.org/seata-go/v2/pkg/util/log"
)

// IsRecordsEquals check before record and after record if equal
func IsRecordsEquals(beforeImage *types.RecordImage, afterImage *types.RecordImage) (bool, error) {
	return isRecordsEqualsForDB(beforeImage, afterImage, types.DBTypeMySQL)
}

func isRecordsEqualsForDB(beforeImage *types.RecordImage, afterImage *types.RecordImage, dbType types.DBType) (bool, error) {
	if beforeImage == nil && afterImage == nil {
		return true, nil
	}
	if beforeImage == nil || afterImage == nil {
		return false, nil
	}

	if !strings.EqualFold(beforeImage.TableName, afterImage.TableName) || len(beforeImage.Rows) != len(afterImage.Rows) {
		return false, nil
	}
	if len(beforeImage.Rows) == 0 {
		return true, nil
	}

	return compareRows(*beforeImage.TableMeta, beforeImage.Rows, afterImage.Rows, dbType)
}

func compareRows(tableMeta types.TableMeta, oldRows []types.RowImage, newRows []types.RowImage, dbType types.DBType) (bool, error) {
	oldRowMap, err := rowListToMap(oldRows, tableMeta.GetPrimaryKeyOnlyName(), dbType)
	if err != nil {
		return false, err
	}
	newRowMap, err := rowListToMap(newRows, tableMeta.GetPrimaryKeyOnlyName(), dbType)
	if err != nil {
		return false, err
	}

	for key, oldRow := range oldRowMap {
		newRow := newRowMap[key]
		if newRow == nil {
			log.Infof("compare row failed, rowKey %s, reason new field is null", key)
			return false, nil
		}
		for fieldName, oldValue := range oldRow {
			newValue := newRow[fieldName]
			if !datasource.DeepEqual(newValue, oldValue) {
				log.Infof("compare row failed, rowKey %s, fieldName %s, oldValue %v, newValud %v", key, fieldName, oldValue, newValue)
				return false, nil
			}
		}
	}
	return true, nil
}

func comparisonColumnName(name string, dbType types.DBType) string {
	if dbType == types.DBTypePostgreSQL {
		return util.DelEscape(name, dbType)
	}
	return strings.ToLower(util.DelEscape(name, types.DBTypeMySQL))
}

func rowListToMap(rows []types.RowImage, primaryKeyList []string, dbType types.DBType) (map[string]map[string]interface{}, error) {
	if dbType != types.DBTypePostgreSQL {
		dbType = types.DBTypeMySQL
	}
	if len(primaryKeyList) == 0 {
		return nil, fmt.Errorf("primary key list is empty")
	}
	rowMap := make(map[string]map[string]interface{}, 0)
	for _, row := range rows {
		fieldMap := make(map[string]interface{}, 0)
		columnMap := make(map[string]*types.ColumnImage, len(row.Columns))

		for i, column := range row.Columns {
			cleanName := util.DelEscape(column.ColumnName, dbType)
			name := comparisonColumnName(column.ColumnName, dbType)
			if _, ok := columnMap[name]; ok {
				return nil, fmt.Errorf("column %q found more than once in row image", cleanName)
			}
			columnMap[name] = &row.Columns[i]
			fieldName := cleanName
			if dbType != types.DBTypePostgreSQL {
				fieldName = strings.ToUpper(cleanName)
			}
			fieldMap[fieldName] = column.Value
		}

		var rowKey strings.Builder
		for _, primaryKey := range primaryKeyList {
			column, ok := columnMap[comparisonColumnName(primaryKey, dbType)]
			if !ok {
				return nil, fmt.Errorf("primary key %q not found in row image", primaryKey)
			}
			value := column.GetActualValue()
			if value == nil {
				rowKey.WriteByte('n')
				continue
			}
			if t, ok := value.(time.Time); ok {
				// The same instant must give the same key whatever its location is.
				value = t.UTC()
			}
			keyPart := fmt.Sprintf("%v", value)
			fmt.Fprintf(&rowKey, "v%d:%s", len(keyPart), keyPart)
		}
		key := rowKey.String()
		if _, ok := rowMap[key]; ok {
			return nil, fmt.Errorf("primary key %q found more than once in row image", key)
		}
		rowMap[key] = fieldMap
	}
	return rowMap, nil
}

// buildWhereConditionByPKs build where condition by primary keys
// each pk is a condition.the result will like :" (id,userCode) in ((?,?),(?,?)) or (id,userCode) in ((?,?),(?,?) ) or (id,userCode) in ((?,?))"
func buildWhereConditionByPKs(pkNameList []string, rowSize int, dbType types.DBType, maxInSize int) string {
	var (
		whereStr  = &strings.Builder{}
		batchSize = rowSize/maxInSize + 1
	)

	if rowSize%maxInSize == 0 {
		batchSize = rowSize / maxInSize
	}

	for batch := 0; batch < batchSize; batch++ {
		if batch > 0 {
			whereStr.WriteString(" OR ")
		}
		whereStr.WriteString("(")

		for i := 0; i < len(pkNameList); i++ {
			if i > 0 {
				whereStr.WriteString(",")
			}
			if dbType == types.DBTypePostgreSQL {
				whereStr.WriteString(util.AddEscape(pkNameList[i], dbType))
				continue
			}
			whereStr.WriteString(fmt.Sprintf("`%s`", pkNameList[i]))
		}
		whereStr.WriteString(") IN (")

		var eachSize int

		if batch == batchSize-1 {
			if rowSize%maxInSize == 0 {
				eachSize = maxInSize
			} else {
				eachSize = rowSize % maxInSize
			}
		} else {
			eachSize = maxInSize
		}

		for i := 0; i < eachSize; i++ {
			if i > 0 {
				whereStr.WriteString(",")
			}
			whereStr.WriteString("(")
			for j := 0; j < len(pkNameList); j++ {
				if j > 0 {
					whereStr.WriteString(",")
				}
				whereStr.WriteString("?")
			}
			whereStr.WriteString(")")
		}
		whereStr.WriteString(")")
	}
	return util.RewritePlaceholders(whereStr.String(), dbType)
}

func buildPKParams(rows []types.RowImage, pkNameList []string, dbType types.DBType) []interface{} {
	params := make([]interface{}, 0)
	for _, row := range rows {
		coumnMap := row.GetColumnMap()
		// Build a normalized map with escaped characters removed
		normalizedMap := make(map[string]*types.ColumnImage, len(coumnMap))
		for k, v := range coumnMap {
			normalizedMap[util.DelEscape(k, dbType)] = v
		}
		for _, pk := range pkNameList {
			cleanPK := util.DelEscape(pk, dbType)
			col := normalizedMap[cleanPK]
			if col != nil {
				params = append(params, col.Value)
			}
		}
	}
	return params
}
