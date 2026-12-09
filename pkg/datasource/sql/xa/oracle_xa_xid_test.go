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
	"encoding/hex"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeOracleXID_CanonicalMapping(t *testing.T) {
	branchXID := "192.168.100.200:8091:201462893148291072-201462893148291073"

	got, err := EncodeOracleXID(branchXID)
	require.NoError(t, err)

	assert.Equal(t, OracleXAFormatID, got.FormatID)
	assert.Equal(t, "192.168.100.200:8091:201462893148291072", got.GlobalXID())
	assert.Equal(t, uint64(201462893148291073), got.BranchID())
	assert.Equal(t, branchXID, got.BranchXID())
	assert.Equal(t, []byte(branchXID), got.GlobalTransactionID)
	assert.Equal(t, []byte("-201462893148291073"), got.BranchQualifier)

	wantGtridHex := strings.ToUpper(hex.EncodeToString([]byte(branchXID)))
	wantBqualHex := strings.ToUpper(hex.EncodeToString([]byte("-201462893148291073")))
	assert.Equal(t, wantGtridHex, got.GtridHex())
	assert.Equal(t, wantBqualHex, got.BqualHex())
	assert.Equal(t,
		"xid="+branchXID+",formatID=5457743,gtridHex="+wantGtridHex+",bqualHex="+wantBqualHex,
		got.String(),
	)
}

func TestEncodeOracleXID_DistinctBranchesProduceDistinctGtrid(t *testing.T) {
	b1, err := EncodeOracleXID("127.0.0.1:8091:1000-1")
	require.NoError(t, err)
	b2, err := EncodeOracleXID("127.0.0.1:8091:1000-2")
	require.NoError(t, err)

	assert.Equal(t, b1.GlobalXID(), b2.GlobalXID())
	assert.NotEqual(t, b1.GlobalTransactionID, b2.GlobalTransactionID)
	assert.NotEqual(t, b1.BranchQualifier, b2.BranchQualifier)
}

func TestEncodeOracleXID_LengthBoundaries(t *testing.T) {
	t.Run("exact 64 byte gtrid succeeds", func(t *testing.T) {
		bqual := "-9223372036854775807"
		globalXID := strings.Repeat("g", OracleXAMaxGtridLen-len(bqual))
		branchXID := globalXID + bqual
		require.Len(t, branchXID, OracleXAMaxGtridLen)

		got, err := EncodeOracleXID(branchXID)
		require.NoError(t, err)
		assert.Len(t, got.GlobalTransactionID, OracleXAMaxGtridLen)
		assert.Equal(t, branchXID, got.BranchXID())
	})

	t.Run("65 byte gtrid fails explicitly", func(t *testing.T) {
		globalXID := strings.Repeat("g", OracleXAMaxGtridLen-1)
		branchXID := globalXID + "-1"
		require.Len(t, branchXID, OracleXAMaxGtridLen+1)

		_, err := EncodeOracleXID(branchXID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "oracle xa gtrid length 65 exceeds 64 bytes")
	})

	t.Run("multibyte utf8 enforces byte length not rune count", func(t *testing.T) {
		// 22 3-byte UTF-8 characters = 66 bytes even though rune count is 24.
		branchXID := strings.Repeat("中", 22) + "-1"
		_, err := EncodeOracleXID(branchXID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds 64 bytes")
	})
}

func TestEncodeOracleXID_RejectsMalformedInputs(t *testing.T) {
	cases := []string{
		"",
		"no-branch-separator",
		"-1",
		"global-",
		"global--",
		"global-abc",
		"global-0",
		"global-001",
		"global- 1",
		"global-+1",
		"global-18446744073709551616",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			_, err := EncodeOracleXID(tc)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid xa branch xid")
		})
	}
}

func TestDecodeOracleXID_RoundTripAndValidation(t *testing.T) {
	original, err := EncodeOracleXID("oracle-global-xid-42")
	require.NoError(t, err)

	t.Run("raw bytes round trip", func(t *testing.T) {
		decoded, err := DecodeOracleXID(original.FormatID, original.GlobalTransactionID, original.BranchQualifier)
		require.NoError(t, err)
		assert.Equal(t, original.BranchXID(), decoded.BranchXID())
		assert.Equal(t, original.GlobalXID(), decoded.GlobalXID())
		assert.Equal(t, original.BranchID(), decoded.BranchID())
	})

	t.Run("hex round trip accepts upper and lower case", func(t *testing.T) {
		decodedUpper, err := DecodeOracleXIDHex(original.FormatID, original.GtridHex(), original.BqualHex())
		require.NoError(t, err)
		assert.Equal(t, original.BranchXID(), decodedUpper.BranchXID())

		decodedLower, err := DecodeOracleXIDHex(
			original.FormatID,
			" "+strings.ToLower(original.GtridHex())+" ",
			strings.ToLower(original.BqualHex()),
		)
		require.NoError(t, err)
		assert.Equal(t, original.BranchXID(), decodedLower.BranchXID())
	})

	t.Run("rejects foreign format id", func(t *testing.T) {
		_, err := DecodeOracleXID(9752, original.GlobalTransactionID, original.BranchQualifier)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unexpected oracle xa format id")
	})

	t.Run("rejects empty or oversized parts", func(t *testing.T) {
		_, err := DecodeOracleXID(OracleXAFormatID, nil, original.BranchQualifier)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid oracle xa gtrid length")

		_, err = DecodeOracleXID(OracleXAFormatID, original.GlobalTransactionID, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid oracle xa bqual length")

		oversized := []byte(strings.Repeat("a", OracleXAMaxGtridLen+1))
		_, err = DecodeOracleXID(OracleXAFormatID, oversized, original.BranchQualifier)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid oracle xa gtrid length")
	})

	t.Run("rejects mismatched bqual", func(t *testing.T) {
		_, err := DecodeOracleXID(OracleXAFormatID, original.GlobalTransactionID, []byte("-99"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "does not match gtrid")
	})

	t.Run("rejects invalid hex", func(t *testing.T) {
		_, err := DecodeOracleXIDHex(OracleXAFormatID, "ZZZZ", original.BqualHex())
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid oracle xa gtrid hex")

		_, err = DecodeOracleXIDHex(OracleXAFormatID, original.GtridHex(), "ZZ")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid oracle xa bqual hex")
	})
}
