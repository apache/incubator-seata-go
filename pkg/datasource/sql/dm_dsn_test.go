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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDMDSN(t *testing.T) {
	tests := []struct {
		name         string
		dsn          string
		wantDBName   string
		wantResource string
	}{
		{
			name:         "direct endpoint strips credentials query and schema",
			dsn:          "dm://user:p%40ss@db.example:5236/APP?autoCommit=false&password=hidden",
			wantDBName:   "APP",
			wantResource: "dm://db.example:5236",
		},
		{
			name:         "endpoint without schema",
			dsn:          "dm://user:password@db.example:5236",
			wantResource: "dm://db.example:5236",
		},
		{
			name:         "ipv6 endpoint",
			dsn:          "dm://user:password@[2001:db8::1]:5236/APP",
			wantDBName:   "APP",
			wantResource: "dm://[2001:db8::1]:5236",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dbName, err := parseDMDBName(tt.dsn)
			require.NoError(t, err)
			assert.Equal(t, tt.wantDBName, dbName)

			resourceID, err := parseDMResourceID(tt.dsn)
			require.NoError(t, err)
			assert.Equal(t, tt.wantResource, resourceID)
			assert.NotContains(t, resourceID, "user")
			assert.NotContains(t, resourceID, "password")
			assert.NotContains(t, resourceID, "APP")
		})
	}
}

func TestParseDMDSNRejectsAmbiguousEndpointForms(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
	}{
		{name: "wrong scheme", dsn: "mysql://user:password@db.example:5236/APP"},
		{name: "service group", dsn: "dm://user:password@GROUP/APP"},
		{name: "service group mapping", dsn: "dm://user:password@GROUP/APP?GROUP=(db1:5236,db2:5236)"},
		{name: "custom dial", dsn: "dm://user:password@db.example:5236/APP?dialName=myDial"},
		{name: "address remap", dsn: "dm://user:password@db.example:5236/APP?addressRemap=(db2:5236,db3:5236)"},
		{name: "endpoint switch", dsn: "dm://user:password@db.example:5236/APP?doSwitch=1"},
		{name: "read write route", dsn: "dm://user:password@db.example:5236/APP?rwSeparate=1"},
		{name: "multiple path segments", dsn: "dm://user:password@db.example:5236/APP/OTHER"},
		{name: "missing port", dsn: "dm://user:password@db.example/APP"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, dbErr := parseDMDBName(tt.dsn)
			_, resourceErr := parseDMResourceID(tt.dsn)
			assert.Error(t, dbErr)
			assert.Error(t, resourceErr)
		})
	}
}

func TestParseDMDSNErrorsDoNotExposeCredentials(t *testing.T) {
	dsn := "dm://alice:secret@GROUP/APP"
	_, err := resourceIDForDescriptor(driverDescriptor{parseResourceID: parseDMResourceID}, dsn)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "alice")
	assert.NotContains(t, err.Error(), "secret")
}

func TestDMDescriptorResourceIDUsesDMIdentityParser(t *testing.T) {
	descriptor := driverDescriptor{parseResourceID: parseDMResourceID}
	resourceID, err := resourceIDForDescriptor(descriptor, "dm://user:password@db.example:5236/APP?autoCommit=false")
	require.NoError(t, err)
	assert.Equal(t, "dm://db.example:5236", resourceID)
}
