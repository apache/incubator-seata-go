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
	"encoding/binary"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateOracleGlobalXID(t *testing.T) {
	require.NoError(t, ValidateOracleGlobalXID("192.168.100.200:8091:201462893148291072"))
	require.NoError(t, ValidateOracleGlobalXID("2000:0000:0000:0000:0001:2345:6789:abcd:65535:9223372036854775807"))
	require.NoError(t, ValidateOracleGlobalXID(strings.Repeat("x", OracleXAMaxGlobalXIDLen)))

	err := ValidateOracleGlobalXID("")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "empty")

	err = ValidateOracleGlobalXID(strings.Repeat("x", OracleXAMaxGlobalXIDLen+1))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds 118 bytes")
}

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

func TestEncodeOracleXID_FullFormIPv6CompactLayout(t *testing.T) {
	tests := []struct {
		name      string
		globalXID string
		branchID  uint64
	}{
		{
			name:      "46-byte IPv6 with 18-digit branch ID (65 bytes)",
			globalXID: "2001:0db8:0:0:0:0:0:1:8000:8179390445094002689",
			branchID:  817939044509400268,
		},
		{
			name:      "46-byte IPv6 with 19-digit branch ID (66 bytes)",
			globalXID: "2001:0db8:0:0:0:0:0:1:8000:8179390445094002689",
			branchID:  8179390445094002690,
		},
		{
			name:      "48-byte full-form IPv6 from xid loadbalance test with 19-digit branch ID",
			globalXID: "2000:0000:0000:0000:0001:2345:6789:abcd:8002:111",
			branchID:  8179390445094002691,
		},
		{
			name:      "65-byte full-form IPv6 with 5-digit port and 19-digit global/branch IDs",
			globalXID: "2000:0000:0000:0000:0001:2345:6789:abcd:65535:9223372036854775807",
			branchID:  9223372036854775806,
		},
		{
			name:      "67-byte bracketed full-form IPv6 with max uint64 branch ID",
			globalXID: "[2000:0000:0000:0000:0001:2345:6789:abcd]:65535:9223372036854775807",
			branchID:  math.MaxUint64,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			branchXID := tt.globalXID + "-" + strconv.FormatUint(tt.branchID, 10)
			require.Greater(t, len(branchXID), OracleXAMaxGtridLen)

			encoded, err := EncodeOracleXID(branchXID)
			require.NoError(t, err)
			assert.Equal(t, OracleXAFormatID, encoded.FormatID)
			assert.Equal(t, branchXID, encoded.BranchXID())
			assert.Equal(t, tt.globalXID, encoded.GlobalXID())
			assert.Equal(t, tt.branchID, encoded.BranchID())
			assert.LessOrEqual(t, len(encoded.GlobalTransactionID), OracleXAMaxGtridLen)
			assert.GreaterOrEqual(t, len(encoded.BranchQualifier), 1)
			assert.LessOrEqual(t, len(encoded.BranchQualifier), OracleXAMaxBqualLen)
			assert.Equal(t, oracleXACompactVersion, encoded.GlobalTransactionID[0])
			assert.Equal(t, oracleXACompactVersion, encoded.BranchQualifier[0])

			decoded, err := DecodeOracleXID(encoded.FormatID, encoded.GlobalTransactionID, encoded.BranchQualifier)
			require.NoError(t, err)
			assert.Equal(t, branchXID, decoded.BranchXID())
			assert.Equal(t, tt.globalXID, decoded.GlobalXID())
			assert.Equal(t, tt.branchID, decoded.BranchID())

			decodedHex, err := DecodeOracleXIDHex(encoded.FormatID, encoded.GtridHex(), encoded.BqualHex())
			require.NoError(t, err)
			assert.Equal(t, branchXID, decodedHex.BranchXID())
		})
	}
}

func TestEncodeOracleXID_DistinctBranchesProduceDistinctGtrid(t *testing.T) {
	t.Run("direct layout", func(t *testing.T) {
		b1, err := EncodeOracleXID("127.0.0.1:8091:1000-1")
		require.NoError(t, err)
		b2, err := EncodeOracleXID("127.0.0.1:8091:1000-2")
		require.NoError(t, err)

		assert.Equal(t, b1.GlobalXID(), b2.GlobalXID())
		assert.NotEqual(t, b1.GlobalTransactionID, b2.GlobalTransactionID)
		assert.NotEqual(t, b1.BranchQualifier, b2.BranchQualifier)
	})

	t.Run("compact IPv6 layout separates branches and distinct global tx tails", func(t *testing.T) {
		global1 := "2000:0000:0000:0000:0001:2345:6789:abcd:65535:9223372036854775801"
		global2 := "2000:0000:0000:0000:0001:2345:6789:abcd:65535:9223372036854775802"

		b1, err := EncodeOracleXID(global1 + "-9223372036854775806")
		require.NoError(t, err)
		b2, err := EncodeOracleXID(global1 + "-9223372036854775807")
		require.NoError(t, err)
		otherTx, err := EncodeOracleXID(global2 + "-9223372036854775806")
		require.NoError(t, err)

		assert.NotEqual(t, b1.GlobalTransactionID, b2.GlobalTransactionID)
		assert.NotEqual(t, b1.GlobalTransactionID, otherTx.GlobalTransactionID)
	})
}

func TestEncodeOracleXID_LengthBoundaries(t *testing.T) {
	t.Run("exact 64 byte branch xid uses direct layout", func(t *testing.T) {
		bqual := "-9223372036854775807"
		globalXID := strings.Repeat("g", OracleXAMaxGtridLen-len(bqual))
		branchXID := globalXID + bqual
		require.Len(t, branchXID, OracleXAMaxGtridLen)

		got, err := EncodeOracleXID(branchXID)
		require.NoError(t, err)
		assert.Equal(t, []byte(branchXID), got.GlobalTransactionID)
		assert.Equal(t, []byte(bqual), got.BranchQualifier)
		assert.Equal(t, branchXID, got.BranchXID())
	})

	t.Run("65 byte branch xid switches to compact layout", func(t *testing.T) {
		globalXID := strings.Repeat("g", OracleXAMaxGtridLen-1)
		branchXID := globalXID + "-1"
		require.Len(t, branchXID, OracleXAMaxGtridLen+1)

		got, err := EncodeOracleXID(branchXID)
		require.NoError(t, err)
		assert.Equal(t, oracleXACompactVersion, got.GlobalTransactionID[0])
		assert.Equal(t, oracleXACompactVersion, got.BranchQualifier[0])
		assert.LessOrEqual(t, len(got.GlobalTransactionID), OracleXAMaxGtridLen)
		assert.LessOrEqual(t, len(got.BranchQualifier), OracleXAMaxBqualLen)

		decoded, err := DecodeOracleXID(got.FormatID, got.GlobalTransactionID, got.BranchQualifier)
		require.NoError(t, err)
		assert.Equal(t, branchXID, decoded.BranchXID())
	})

	t.Run("exact 118 byte global xid with max uint64 branch id succeeds", func(t *testing.T) {
		globalXID := strings.Repeat("g", OracleXAMaxGlobalXIDLen)
		branchXID := globalXID + "-" + strconv.FormatUint(math.MaxUint64, 10)

		got, err := EncodeOracleXID(branchXID)
		require.NoError(t, err)
		assert.Len(t, got.GlobalTransactionID, OracleXAMaxGtridLen)
		assert.Len(t, got.BranchQualifier, OracleXAMaxBqualLen)

		decoded, err := DecodeOracleXID(got.FormatID, got.GlobalTransactionID, got.BranchQualifier)
		require.NoError(t, err)
		assert.Equal(t, branchXID, decoded.BranchXID())
	})

	t.Run("119 byte global xid fails explicitly", func(t *testing.T) {
		globalXID := strings.Repeat("g", OracleXAMaxGlobalXIDLen+1)
		branchXID := globalXID + "-1"

		_, err := EncodeOracleXID(branchXID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "oracle xa global xid length 119 exceeds 118 bytes")
	})

	t.Run("multibyte utf8 enforces byte length not rune count", func(t *testing.T) {
		// 40 3-byte UTF-8 characters = 120 bytes > 118 byte limit even though rune count is 40.
		branchXID := strings.Repeat("中", 40) + "-1"
		_, err := EncodeOracleXID(branchXID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds 118 bytes")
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

	t.Run("rejects invalid and non-canonical compact encodings", func(t *testing.T) {
		// Short XID encoded using compact layout instead of direct layout must be rejected.
		nonCanonicalGtrid := make([]byte, oracleXACompactGtridHdr+len("short"))
		nonCanonicalGtrid[0] = oracleXACompactVersion
		binary.BigEndian.PutUint64(nonCanonicalGtrid[1:oracleXACompactGtridHdr], 9)
		copy(nonCanonicalGtrid[oracleXACompactGtridHdr:], "short")
		_, err := DecodeOracleXID(OracleXAFormatID, nonCanonicalGtrid, []byte{oracleXACompactVersion})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "non-canonical compact oracle xa xid")

		// Zero branch ID in compact layout must be rejected.
		zeroBranchGtrid := make([]byte, oracleXACompactGtridHdr+len("2001:0db8:0:0:0:0:0:1:8000:8179390445094002689"))
		zeroBranchGtrid[0] = oracleXACompactVersion
		copy(zeroBranchGtrid[oracleXACompactGtridHdr:], "2001:0db8:0:0:0:0:0:1:8000:8179390445094002689")
		_, err = DecodeOracleXID(OracleXAFormatID, zeroBranchGtrid, []byte{oracleXACompactVersion})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid compact oracle xa branch id")

		// Truncated compact gtrid must be rejected.
		_, err = DecodeOracleXID(OracleXAFormatID, []byte{oracleXACompactVersion, 0, 1}, []byte{oracleXACompactVersion})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid compact oracle xa gtrid encoding")

		// Unknown bqual prefix must be rejected.
		_, err = DecodeOracleXID(OracleXAFormatID, original.GlobalTransactionID, []byte{0x02, '1'})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unsupported oracle xa bqual prefix")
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
