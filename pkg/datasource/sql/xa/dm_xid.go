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
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	dmXIDNamespace = "seata-go:dm:v1:"
	dmXIDFormatID  = int32(0x53444d) // "SDM"; DM documents FORMATID as reserved.
	dmXIDPartLimit = 64
)

type dmXID struct {
	FormatID int32
	GTRID    []byte
	BQUAL    []byte
}

// encodeDMXID maps Seata's "globalXID-branchID" form to a reversible DM XID.
func encodeDMXID(xid string) (dmXID, error) {
	separator := strings.LastIndexByte(xid, '-')
	if separator <= 0 || separator == len(xid)-1 {
		return dmXID{}, fmt.Errorf("invalid DM XA XID %q: expected globalXID-branchID", xid)
	}

	globalXID := xid[:separator]
	branchText := xid[separator+1:]
	if !utf8.ValidString(globalXID) {
		return dmXID{}, fmt.Errorf("invalid DM XA XID %q: global XID is not valid UTF-8", xid)
	}
	if len(globalXID) == 0 || len(globalXID) > dmXIDPartLimit {
		return dmXID{}, fmt.Errorf("invalid DM XA XID %q: global XID must be 1 to %d bytes", xid, dmXIDPartLimit)
	}

	branchID, err := strconv.ParseUint(branchText, 10, 64)
	if err != nil || branchID == 0 || strconv.FormatUint(branchID, 10) != branchText {
		return dmXID{}, fmt.Errorf("invalid DM XA XID %q: branch ID must be a canonical positive uint64", xid)
	}

	bqual := dmXIDNamespace + branchText
	if len(bqual) > dmXIDPartLimit {
		return dmXID{}, fmt.Errorf("invalid DM XA XID %q: branch qualifier exceeds %d bytes", xid, dmXIDPartLimit)
	}

	return dmXID{
		FormatID: dmXIDFormatID,
		GTRID:    []byte(globalXID),
		BQUAL:    []byte(bqual),
	}, nil
}

// decodeDMXID returns owned=false for XIDs belonging to another adapter. An
// XID claiming this adapter's namespace must be fully valid or returns an error.
func decodeDMXID(xid dmXID) (decoded string, owned bool, err error) {
	if !strings.HasPrefix(string(xid.BQUAL), dmXIDNamespace) {
		return "", false, nil
	}
	if xid.FormatID != dmXIDFormatID {
		return "", true, fmt.Errorf("invalid DM XA XID: unexpected format ID %d", xid.FormatID)
	}
	if len(xid.GTRID) == 0 || len(xid.GTRID) > dmXIDPartLimit {
		return "", true, fmt.Errorf("invalid DM XA XID: global XID must be 1 to %d bytes", dmXIDPartLimit)
	}
	if !utf8.Valid(xid.GTRID) {
		return "", true, fmt.Errorf("invalid DM XA XID: global XID is not valid UTF-8")
	}
	if len(xid.BQUAL) > dmXIDPartLimit {
		return "", true, fmt.Errorf("invalid DM XA XID: branch qualifier exceeds %d bytes", dmXIDPartLimit)
	}

	branchText := strings.TrimPrefix(string(xid.BQUAL), dmXIDNamespace)
	branchID, parseErr := strconv.ParseUint(branchText, 10, 64)
	if parseErr != nil || branchID == 0 || strconv.FormatUint(branchID, 10) != branchText {
		return "", true, fmt.Errorf("invalid DM XA XID: branch ID must be a canonical positive uint64")
	}

	return string(xid.GTRID) + "-" + branchText, true, nil
}
