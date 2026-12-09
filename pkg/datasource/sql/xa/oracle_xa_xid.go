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
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
)

const (
	// OracleXAFormatID identifies seata-go Oracle XA branches in DBMS_XA_XID
	// (ASCII "SGO", decimal 5457743). DBAs and recovery queries can filter
	// V$GLOBAL_TRANSACTION / DBA_PENDING_TRANSACTIONS by FORMATID = 5457743.
	OracleXAFormatID = 0x53474F

	// OracleXAMaxGtridLen is the Oracle DBMS_XA_XID / X/Open XA maximum length
	// in bytes for the global transaction identifier (RAW(64)).
	OracleXAMaxGtridLen = 64

	// OracleXAMaxBqualLen is the Oracle DBMS_XA_XID / X/Open XA maximum length
	// in bytes for the branch qualifier (RAW(64)).
	OracleXAMaxBqualLen = 64

	// Compact layout framing bytes:
	//   gtrid = [0x01] || BE64(branchId) || globalXid[split:]   (up to 64 bytes: 9 header + 55 payload)
	//   bqual = [0x01] || globalXid[:split]                     (up to 64 bytes: 1 header + 63 payload)
	oracleXACompactVersion   byte = 0x01
	oracleXACompactGtridHdr       = 1 + 8
	oracleXACompactGtridData      = OracleXAMaxGtridLen - oracleXACompactGtridHdr // 55 bytes
	oracleXACompactBqualHdr       = 1
	oracleXACompactBqualData      = OracleXAMaxBqualLen - oracleXACompactBqualHdr // 63 bytes

	// OracleXAMaxGlobalXIDLen is the maximum global XID byte length supported by
	// lossless OracleXID encoding across gtrid and bqual (55 + 63 = 118 bytes),
	// covering full-form IPv6 coordinator XIDs with any 64-bit branch ID.
	OracleXAMaxGlobalXIDLen = oracleXACompactGtridData + oracleXACompactBqualData

	oracleXABranchSeparator = "-"
)

// OracleXID defines the canonical, lossless mapping between a seata-go XA branch
// XID ("<globalXid>-<branchId>") and an Oracle DBMS_XA_XID(formatid, gtrid, bqual)
// with FormatID = OracleXAFormatID (0x53474F / 5457743).
//
// Oracle PL/SQL DBMS_XA.XA_START does not accept OCI/JDBC's ORATRANSLOOSE flag
// (passing 65536 fails with XAER_INVAL/-5). Branches that share the same gtrid
// under DBMS_XA are tightly coupled by Oracle: once the first branch prepares,
// starting a second branch for the same global transaction fails with ORA-02079
// (XAER_PROTO/-6), and concurrent branches collapse on prepare. Oracle
// DBMS_XA_XID also rejects an empty/NULL bqual (XAER_INVAL/-5).
//
// To preserve independent per-branch gtrid isolation while supporting long
// full-form IPv6 coordinator XIDs without truncation, two mutually exclusive
// lossless layouts are used (distinguished by bqual[0]):
//
//  1. Direct layout (when len("<globalXid>-<branchId>") <= 64, e.g. all IPv4 XIDs):
//     - gtrid: raw UTF-8 bytes of "<globalXid>-<branchId>" (1..64 bytes)
//     - bqual: raw UTF-8 bytes of "-<branchId>" (starts with '-', 2..21 bytes)
//     This keeps standard branch XIDs directly readable via
//     UTL_RAW.CAST_TO_VARCHAR2(GLOBALID) in Oracle views.
//
//  2. Compact split layout (when len("<globalXid>-<branchId>") > 64 and
//     len(globalXid) <= OracleXAMaxGlobalXIDLen = 118, e.g. full-form IPv6 XIDs):
//     - split = max(0, len(globalXid) - 55)
//     - gtrid: [0x01] || big-endian uint64(branchId) || globalXid[split:] (10..64 bytes)
//     - bqual: [0x01] || globalXid[:split] (1..64 bytes, always non-empty)
//     Keeping the 8-byte branch ID and the trailing bytes of globalXid (port +
//     snowflake transaction ID) in gtrid guarantees distinct gtrids per branch and
//     per global transaction, while splitting any leading IPv6 prefix into bqual.
//     Because bqual[0] is 0x01 (never '-'), DecodeOracleXID distinguishes both
//     layouts unambiguously and validates canonical round-trip encoding.
type OracleXID struct {
	FormatID            int
	GlobalTransactionID []byte
	BranchQualifier     []byte

	branchXID string
	globalXID string
	branchID  uint64
}

// ValidateOracleGlobalXID checks whether a Seata global transaction XID can be
// losslessly encoded into an Oracle DBMS_XA_XID for any positive 64-bit branch ID.
// Callers should invoke this before registering a branch with the TC so invalid
// or oversized XIDs fail fast without leaving an unreported branch registration.
func ValidateOracleGlobalXID(globalXID string) error {
	if globalXID == "" {
		return fmt.Errorf("invalid oracle xa global xid: empty")
	}
	if len(globalXID) > OracleXAMaxGlobalXIDLen {
		return fmt.Errorf("oracle xa global xid length %d exceeds %d bytes for xid %q",
			len(globalXID), OracleXAMaxGlobalXIDLen, globalXID)
	}
	return nil
}

// EncodeOracleXID maps a canonical seata-go XA branch XID ("<globalXid>-<branchId>")
// into an Oracle DBMS_XA_XID representation.
func EncodeOracleXID(branchXID string) (*OracleXID, error) {
	globalXID, branchID, bqualStr, err := parseOracleBranchXID(branchXID)
	if err != nil {
		return nil, err
	}
	if err := ValidateOracleGlobalXID(globalXID); err != nil {
		return nil, fmt.Errorf("%w (branch xid %q)", err, branchXID)
	}

	if len(branchXID) <= OracleXAMaxGtridLen {
		return &OracleXID{
			FormatID:            OracleXAFormatID,
			GlobalTransactionID: []byte(branchXID),
			BranchQualifier:     []byte(bqualStr),
			branchXID:           branchXID,
			globalXID:           globalXID,
			branchID:            branchID,
		}, nil
	}

	split := len(globalXID) - oracleXACompactGtridData
	if split < 0 {
		split = 0
	}

	gtrid := make([]byte, oracleXACompactGtridHdr+len(globalXID)-split)
	gtrid[0] = oracleXACompactVersion
	binary.BigEndian.PutUint64(gtrid[1:oracleXACompactGtridHdr], branchID)
	copy(gtrid[oracleXACompactGtridHdr:], globalXID[split:])

	bqual := make([]byte, oracleXACompactBqualHdr+split)
	bqual[0] = oracleXACompactVersion
	copy(bqual[oracleXACompactBqualHdr:], globalXID[:split])

	return &OracleXID{
		FormatID:            OracleXAFormatID,
		GlobalTransactionID: gtrid,
		BranchQualifier:     bqual,
		branchXID:           branchXID,
		globalXID:           globalXID,
		branchID:            branchID,
	}, nil
}

// DecodeOracleXID reverses an Oracle DBMS_XA_XID tuple (as exposed by
// V$GLOBAL_TRANSACTION or DBA_PENDING_TRANSACTIONS) back into an OracleXID.
// It rejects foreign format IDs, out-of-range lengths, non-canonical encodings,
// and inconsistent gtrid/bqual pairs so callers (such as recovery) never claim
// non-seata-go branches.
func DecodeOracleXID(formatID int, gtrid, bqual []byte) (*OracleXID, error) {
	if formatID != OracleXAFormatID {
		return nil, fmt.Errorf("unexpected oracle xa format id: %d (want %d)", formatID, OracleXAFormatID)
	}
	if len(gtrid) == 0 || len(gtrid) > OracleXAMaxGtridLen {
		return nil, fmt.Errorf("invalid oracle xa gtrid length: %d", len(gtrid))
	}
	if len(bqual) == 0 || len(bqual) > OracleXAMaxBqualLen {
		return nil, fmt.Errorf("invalid oracle xa bqual length: %d", len(bqual))
	}

	switch bqual[0] {
	case oracleXABranchSeparator[0]:
		encoded, err := EncodeOracleXID(string(gtrid))
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(encoded.GlobalTransactionID, gtrid) || !bytes.Equal(encoded.BranchQualifier, bqual) {
			return nil, fmt.Errorf("oracle xa bqual %q does not match gtrid %q", string(bqual), string(gtrid))
		}
		return encoded, nil
	case oracleXACompactVersion:
		if len(gtrid) <= oracleXACompactGtridHdr || gtrid[0] != oracleXACompactVersion {
			return nil, fmt.Errorf("invalid compact oracle xa gtrid encoding")
		}
		branchID := binary.BigEndian.Uint64(gtrid[1:oracleXACompactGtridHdr])
		if branchID == 0 {
			return nil, fmt.Errorf("invalid compact oracle xa branch id: 0")
		}
		globalXID := string(bqual[oracleXACompactBqualHdr:]) + string(gtrid[oracleXACompactGtridHdr:])
		branchXID := globalXID + oracleXABranchSeparator + strconv.FormatUint(branchID, 10)
		encoded, err := EncodeOracleXID(branchXID)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(encoded.GlobalTransactionID, gtrid) || !bytes.Equal(encoded.BranchQualifier, bqual) {
			return nil, fmt.Errorf("non-canonical compact oracle xa xid for branch %q", branchXID)
		}
		return encoded, nil
	default:
		return nil, fmt.Errorf("unsupported oracle xa bqual prefix: 0x%02X", bqual[0])
	}
}

// DecodeOracleXIDHex decodes uppercase or lowercase hex RAW strings (as returned
// by RAWTOHEX(GLOBALID) and RAWTOHEX(BRANCHID) in Oracle views) into an OracleXID.
func DecodeOracleXIDHex(formatID int, gtridHex, bqualHex string) (*OracleXID, error) {
	gtrid, err := hex.DecodeString(strings.TrimSpace(gtridHex))
	if err != nil {
		return nil, fmt.Errorf("invalid oracle xa gtrid hex: %w", err)
	}
	bqual, err := hex.DecodeString(strings.TrimSpace(bqualHex))
	if err != nil {
		return nil, fmt.Errorf("invalid oracle xa bqual hex: %w", err)
	}
	return DecodeOracleXID(formatID, gtrid, bqual)
}

// GlobalXID returns the Seata global transaction XID component.
func (x *OracleXID) GlobalXID() string {
	return x.globalXID
}

// BranchID returns the Seata numeric branch ID component.
func (x *OracleXID) BranchID() uint64 {
	return x.branchID
}

// BranchXID returns the canonical seata-go branch XID ("<globalXid>-<branchId>").
func (x *OracleXID) BranchXID() string {
	return x.branchXID
}

// GtridHex returns the uppercase hex representation matching Oracle's RAWTOHEX(GLOBALID).
func (x *OracleXID) GtridHex() string {
	return strings.ToUpper(hex.EncodeToString(x.GlobalTransactionID))
}

// BqualHex returns the uppercase hex representation matching Oracle's RAWTOHEX(BRANCHID).
func (x *OracleXID) BqualHex() string {
	return strings.ToUpper(hex.EncodeToString(x.BranchQualifier))
}

// String returns a trace-friendly summary linking the seata-go branch XID to the
// Oracle DBMS_XA_XID columns visible in V$GLOBAL_TRANSACTION and DBA_PENDING_TRANSACTIONS.
func (x *OracleXID) String() string {
	return fmt.Sprintf("xid=%s,formatID=%d,gtridHex=%s,bqualHex=%s",
		x.BranchXID(), x.FormatID, x.GtridHex(), x.BqualHex())
}

func parseOracleBranchXID(branchXID string) (globalXID string, branchID uint64, bqual string, err error) {
	branchSplitIdx := strings.LastIndex(branchXID, oracleXABranchSeparator)
	if branchSplitIdx <= 0 || branchSplitIdx == len(branchXID)-1 {
		return "", 0, "", fmt.Errorf("invalid xa branch xid: %s", branchXID)
	}

	globalXID = branchXID[:branchSplitIdx]
	branchIDRaw := branchXID[branchSplitIdx+1:]
	branchID, err = strconv.ParseUint(branchIDRaw, 10, 64)
	if err != nil || branchID == 0 || strconv.FormatUint(branchID, 10) != branchIDRaw {
		return "", 0, "", fmt.Errorf("invalid xa branch xid: %s", branchXID)
	}

	return globalXID, branchID, branchXID[branchSplitIdx:], nil
}
