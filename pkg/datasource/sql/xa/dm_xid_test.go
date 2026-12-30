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

package xa

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDMXIDEncodeDecode(t *testing.T) {
	for _, xid := range []string{
		"global-transaction-1",
		"x-18446744073709551615",
		"全局事务-42",
		strings.Repeat("g", 64) + "-9",
	} {
		t.Run(xid, func(t *testing.T) {
			encoded, err := encodeDMXID(xid)
			require.NoError(t, err)

			decoded, owned, err := decodeDMXID(encoded)
			require.NoError(t, err)
			assert.True(t, owned)
			assert.Equal(t, xid, decoded)
			assert.LessOrEqual(t, len(encoded.GTRID), 64)
			assert.LessOrEqual(t, len(encoded.BQUAL), 64)
		})
	}
}

func TestDMXIDEncodeRejectsInvalidXIDs(t *testing.T) {
	tests := []struct {
		name string
		xid  string
	}{
		{name: "empty"},
		{name: "missing branch id", xid: "global"},
		{name: "empty global id", xid: "-1"},
		{name: "zero branch id", xid: "global-0"},
		{name: "leading zero", xid: "global-01"},
		{name: "signed branch id", xid: "global-+1"},
		{name: "overflow branch id", xid: "global-18446744073709551616"},
		{name: "gtrid over byte limit", xid: strings.Repeat("界", 22) + "-1"},
		{name: "gtrid one byte over limit", xid: strings.Repeat("g", 65) + "-1"},
		{name: "invalid utf8", xid: string([]byte{0xff}) + "-1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := encodeDMXID(tt.xid)
			assert.Error(t, err)
		})
	}
}

func TestDMXIDDecodeFiltersForeignNamespace(t *testing.T) {
	foreign := dmXID{
		FormatID: dmXIDFormatID,
		GTRID:    []byte("global"),
		BQUAL:    []byte("another-adapter:1"),
	}

	xid, owned, err := decodeDMXID(foreign)
	require.NoError(t, err)
	assert.False(t, owned)
	assert.Empty(t, xid)
}

func TestDMXIDDecodeRejectsMalformedOwnedXIDs(t *testing.T) {
	tests := []struct {
		name  string
		gtrid string
		bqual string
	}{
		{name: "empty global id", bqual: dmXIDNamespace + "1"},
		{name: "missing branch id", gtrid: "global", bqual: dmXIDNamespace},
		{name: "zero branch id", gtrid: "global", bqual: dmXIDNamespace + "0"},
		{name: "leading zero", gtrid: "global", bqual: dmXIDNamespace + "01"},
		{name: "overflow", gtrid: "global", bqual: dmXIDNamespace + "18446744073709551616"},
		{name: "overlong global id", gtrid: strings.Repeat("a", 65), bqual: dmXIDNamespace + "1"},
		{name: "invalid global utf8", gtrid: string([]byte{0xff}), bqual: dmXIDNamespace + "1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := decodeDMXID(dmXID{
				FormatID: dmXIDFormatID,
				GTRID:    []byte(tt.gtrid),
				BQUAL:    []byte(tt.bqual),
			})
			assert.Error(t, err)
		})
	}
}

func TestDMXIDDecodeRejectsUnexpectedFormatID(t *testing.T) {
	_, owned, err := decodeDMXID(dmXID{
		FormatID: dmXIDFormatID + 1,
		GTRID:    []byte("global"),
		BQUAL:    []byte(dmXIDNamespace + "1"),
	})

	assert.True(t, owned)
	assert.Error(t, err)
}

func TestDMXIDDecodeRejectsOverlongBranchQualifier(t *testing.T) {
	_, owned, err := decodeDMXID(dmXID{
		FormatID: dmXIDFormatID,
		GTRID:    []byte("global"),
		BQUAL:    []byte(dmXIDNamespace + strings.Repeat("1", 50)),
	})

	assert.True(t, owned)
	assert.Error(t, err)
}
