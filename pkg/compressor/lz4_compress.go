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

package compressor

import (
	"fmt"

	"github.com/pierrec/lz4/v4"
)

type Lz4 struct {
}

const (
	// lz4DecompressExpansionLimit is the largest decoded size an LZ4 block of
	// the given compressed length can structurally produce: every token claims
	// at most 255 bytes per extension byte (the format's own expansion limit),
	// so a structurally valid block never decodes to more than 255*len(in).
	// The extra 64 KiB covers the fixed header/literal slack of the first
	// sequence. A claim beyond it can only come from a bug in lz4DecodedSize
	// itself, which is what this check guards.
	lz4DecompressExpansionLimit = 255
	// lz4DecompressSizeSlack covers the non-extension part of the token
	// stream relative to the pure 255x expansion bound.
	lz4DecompressSizeSlack = 0x10000
)

func (l *Lz4) Compress(data []byte) ([]byte, error) {

	buffer := make([]byte, lz4.CompressBlockBound(len(data)))

	var compressor lz4.Compressor

	n, err := compressor.CompressBlock(data, buffer)
	if err != nil {
		return nil, err
	}
	if n >= len(data) {
		return nil, fmt.Errorf("`%s` is not compressible", string(data))
	}

	return buffer[:n], nil
}

func (l *Lz4) Decompress(in []byte) ([]byte, error) {
	// The decoder reports "destination too small" and "corrupt input" with the
	// same error, so growing the destination until the block decodes cannot tell
	// them apart: a corrupt block would try every size up to the ceiling. Walk
	// the token stream first - that yields the exact output size without writing
	// anything - then decode once into a buffer of that size.
	size, err := lz4DecodedSize(in)
	if err != nil {
		return nil, err
	}

	out := make([]byte, size)
	n, err := lz4.UncompressBlock(in, out)
	if err != nil {
		return nil, err
	}

	return out[:n], nil
}

// lz4DecompressCeiling bounds the decoded size a block of the given
// compressed length can structurally claim (255 bytes of output per input
// byte, the format's own expansion limit, plus slack). The previous revision
// capped this at a fixed 64 MiB, which rejected the round trip of any
// compressible block larger than 64 MiB -- undo_log.rollback_info is a
// longblob with no such constraint, so AT rollback failed for large rows
// (reported by XiaoFeiASK). Because lz4DecodedSize validates the whole token
// stream (offsets, overflow, lengths) before anything is allocated, a claim
// within the limit is always backed by real input bytes.
//
// The value is saturated at MaxInt instead of wrapping: on 32-bit platforms
// 255*len(in) overflows for inputs of roughly 8-16 MiB, which used to turn the
// ceiling negative and reject valid blocks. On 64-bit platforms a structurally
// valid block cannot reach the bound at all; this is a format-derived
// allocation bound, not a configurable deployment-level memory cap.
func lz4DecompressCeiling(in []byte) int {
	maxInt := int(^uint(0) >> 1)
	if len(in) > (maxInt-lz4DecompressSizeSlack)/lz4DecompressExpansionLimit {
		return maxInt
	}
	return lz4DecompressExpansionLimit*len(in) + lz4DecompressSizeSlack
}

// lz4DecodedSize returns the number of bytes that an LZ4 block decodes to by
// walking its token stream, which is what UncompressBlock does with the data.
func lz4DecodedSize(in []byte) (int, error) {
	return lz4DecodedSizeWithCap(in, lz4DecompressCeiling(in))
}

// lz4DecodedSizeWithCap is lz4DecodedSize with an explicit upper bound, so the
// cap and overflow guards can be tested deterministically on every platform.
// maxSize must be positive and no larger than MaxInt.
func lz4DecodedSizeWithCap(in []byte, maxSize int) (int, error) {
	var size int

	for si := 0; si < len(in); {
		token := in[si]
		si++

		literals := int(token >> 4)
		if literals == 0xF {
			for {
				if si >= len(in) {
					return 0, lz4.ErrInvalidSourceShortBuffer
				}
				b := int(in[si])
				si++
				// Add with a subtraction guard so the accumulator cannot wrap
				// before the cap check sees it.
				if b > maxSize-literals {
					return 0, lz4.ErrInvalidSourceShortBuffer
				}
				literals += b
				if b != 0xFF {
					break
				}
			}
		}
		if literals > len(in)-si {
			return 0, lz4.ErrInvalidSourceShortBuffer
		}
		si += literals
		if literals > maxSize-size {
			return 0, lz4SizeExceedsError(maxSize)
		}
		size += literals

		if si == len(in) {
			// A block may end on literals, but only when the token carries no
			// match, which is what the last sequence of a valid block looks like.
			if token&0xF != 0 {
				return 0, lz4.ErrInvalidSourceShortBuffer
			}
			return size, nil
		}

		if len(in)-si < 2 {
			return 0, lz4.ErrInvalidSourceShortBuffer
		}
		// The 16-bit match offset must point into already-produced output.
		offset := int(in[si]) | int(in[si+1])<<8
		if offset == 0 || offset > size {
			// Offset zero cannot refer to earlier output; offset past the
			// currently produced bytes is impossible in a valid block.
			return 0, lz4.ErrInvalidSourceShortBuffer
		}
		si += 2

		match := int(token & 0xF)
		if match == 0xF {
			for {
				if si >= len(in) {
					return 0, lz4.ErrInvalidSourceShortBuffer
				}
				b := int(in[si])
				si++
				// Same subtraction guard as the literals accumulation above.
				if b > maxSize-match {
					return 0, lz4.ErrInvalidSourceShortBuffer
				}
				match += b
				if b != 0xFF {
					break
				}
			}
		}
		// The four bytes at the match offset are the minimum match length.
		if size > maxSize-4 || match > maxSize-4-size {
			return 0, lz4SizeExceedsError(maxSize)
		}
		size += match + 4
	}

	// Empty input, and a block whose final sequence is a match that consumes
	// the rest of the input, both end here with the size accumulated so far.
	return size, nil
}

func lz4SizeExceedsError(maxSize int) error {
	return fmt.Errorf("lz4: decoded size exceeds %d bytes", maxSize)
}

func (l *Lz4) GetCompressorType() CompressorType {
	return CompressorLz4
}
