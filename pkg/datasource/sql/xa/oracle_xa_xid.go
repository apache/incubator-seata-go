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

	oracleXABranchSeparator = "-"
)

// OracleXID defines the lossless mapping between a seata-go XA branch XID
// ("<globalXid>-<branchId>") and an Oracle DBMS_XA_XID(formatid, gtrid, bqual):
//
//   - FormatID: OracleXAFormatID (0x53474F / 5457743)
//   - GlobalTransactionID (gtrid): raw UTF-8 bytes of "<globalXid>-<branchId>", 1..64 bytes
//   - BranchQualifier (bqual): raw UTF-8 bytes of "-<branchId>", 1..64 bytes
//
// Oracle PL/SQL DBMS_XA.XA_START does not accept OCI/JDBC's ORATRANSLOOSE flag
// (passing 65536 fails with XAER_INVAL/-5). Branches that share the same gtrid
// under DBMS_XA are tightly coupled by Oracle: once the first branch prepares,
// starting a second branch for the same global transaction fails with ORA-02079
// (XAER_PROTO/-6), and concurrent branches collapse on prepare. Putting the full
// branch XID ("<globalXid>-<branchId>") in gtrid gives each seata-go branch an
// independent loosely coupled Oracle XA transaction while keeping the full Seata
// branch identity directly readable in Oracle views via
// UTL_RAW.CAST_TO_VARCHAR2(GLOBALID).
//
// Oracle DBMS_XA_XID also rejects an empty/NULL bqual (XAER_INVAL/-5). Retaining
// "-<branchId>" in bqual satisfies the non-empty requirement, matches seata-go's
// framework-wide XABranchXid qualifier encoding, and allows DecodeOracleXID to
// cross-check gtrid against bqual during recovery or tracing.
//
// Length constraint: len(globalXid) + 1 + len(branchIdDigits) <= 64 bytes.
// Standard IPv4 Seata XIDs (at most 41 bytes) plus a 64-bit branch ID (at most
// 20 bytes including '-') fit within 61 bytes; longer branch XIDs are rejected
// explicitly without truncation.
type OracleXID struct {
	FormatID            int
	GlobalTransactionID []byte
	BranchQualifier     []byte

	globalXID string
	branchID  uint64
}

// EncodeOracleXID maps a canonical seata-go XA branch XID ("<globalXid>-<branchId>")
// into an Oracle DBMS_XA_XID representation.
func EncodeOracleXID(branchXID string) (*OracleXID, error) {
	globalXID, branchID, bqualStr, err := parseOracleBranchXID(branchXID)
	if err != nil {
		return nil, err
	}

	gtrid := []byte(branchXID)
	bqual := []byte(bqualStr)
	if len(gtrid) > OracleXAMaxGtridLen {
		return nil, fmt.Errorf("oracle xa gtrid length %d exceeds %d bytes for branch xid %q",
			len(gtrid), OracleXAMaxGtridLen, branchXID)
	}
	if len(bqual) > OracleXAMaxBqualLen {
		return nil, fmt.Errorf("oracle xa bqual length %d exceeds %d bytes for branch xid %q",
			len(bqual), OracleXAMaxBqualLen, branchXID)
	}

	return &OracleXID{
		FormatID:            OracleXAFormatID,
		GlobalTransactionID: gtrid,
		BranchQualifier:     bqual,
		globalXID:           globalXID,
		branchID:            branchID,
	}, nil
}

// DecodeOracleXID reverses an Oracle DBMS_XA_XID tuple (as exposed by
// V$GLOBAL_TRANSACTION or DBA_PENDING_TRANSACTIONS) back into an OracleXID.
// It rejects foreign format IDs, out-of-range lengths, and inconsistent
// gtrid/bqual pairs so callers (such as recovery) never claim non-seata-go
// branches.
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

	encoded, err := EncodeOracleXID(string(gtrid))
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(encoded.BranchQualifier, bqual) {
		return nil, fmt.Errorf("oracle xa bqual %q does not match gtrid %q", string(bqual), string(gtrid))
	}
	return encoded, nil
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
	return string(x.GlobalTransactionID)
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
