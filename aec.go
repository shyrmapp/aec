// Copyright 2026 Shyrm Contributors
// Licensed under the Apache License, Version 2.0.
// See LICENSE file for details.

// Package aec implements a pure-Go decoder for CCSDS 121.0-B-3
// (Adaptive Entropy Coding), the lossless compression standard used by
// GRIB2 Data Representation Template 5.42, the HDF5 szip filter, and
// satellite telemetry systems.
//
// This is the only known pure-Go implementation of CCSDS 121. It requires
// no cgo, no external C libraries, and cross-compiles to any platform
// Go supports.
//
// # Supported features
//
//   - All coding options: split-sample (Rice/Golomb), zero-block, second extension, no-compression
//   - NN (nearest-neighbour) preprocessing / postprocessing
//   - Unsigned data, 1–32 bits per sample
//   - Non-restricted mode
//
// # Usage
//
// Decode from a byte slice:
//
//	decoded, err := aec.Decode(compressed, aec.Params{
//	    BitsPerSample: 16,
//	    BlockSize:     16,
//	    RSI:           128,
//	    Flags:         aec.FlagMSB,
//	    NumValues:     1024,
//	})
//
// Stream from an [io.Reader]:
//
//	dec := aec.NewDecoder(r, aec.Params{
//	    BitsPerSample: 16,
//	    BlockSize:     16,
//	    RSI:           128,
//	    Flags:         aec.FlagMSB,
//	    NumValues:     1024,
//	})
//	decoded, err := dec.DecodeAll()
//
// On hot paths, [DecodeInto] reuses a caller-supplied buffer across decodes.
// Truncated or corrupted streams are reported as [io.ErrUnexpectedEOF] or a
// descriptive error — never as silently wrong data.
//
// # Unsupported features
//
// Signed data ([FlagSigned]) and restricted coding ([FlagRestricted])
// are not implemented and return an error. [Flag3Byte] is accepted but has
// no effect: the decoder's output is always []uint32, so 3-byte output
// packing is the caller's concern.
//
// # References
//
//   - CCSDS 121.0-B-3: https://public.ccsds.org/Pubs/121x0b3.pdf
//   - libaec (C reference): https://github.com/MathisRosenhauer/libaec
//   - GRIB2 template 5.42: WMO Manual on Codes, Part B
package aec

import (
	"fmt"
	"io"
)

// Coding option flags, matching the libaec/CCSDS 121.0-B constants.
const (
	FlagSigned     = 1  // AEC_DATA_SIGNED (not supported)
	Flag3Byte      = 2  // AEC_DATA_3BYTE (no effect: output is []uint32)
	FlagMSB        = 4  // AEC_DATA_MSB — most-significant bit first
	FlagPreprocess = 8  // AEC_DATA_PREPROCESS — NN preprocessing enabled
	FlagRestricted = 16 // AEC_RESTRICTED (not supported)
	FlagPadRSI     = 32 // AEC_PAD_RSI — RSI byte-boundary padding
)

// Params configures the AEC decoder.
type Params struct {
	BitsPerSample int // Sample depth in bits (1–32).
	BlockSize     int // Number of samples per block (8, 16, 32, or 64).
	RSI           int // Reference Sample Interval in blocks (>0).
	Flags         int // Bitwise OR of Flag* constants.
	NumValues     int // Total number of samples to decode.
}

// Decode decompresses a CCSDS 121.0-B encoded byte stream from a byte slice.
// This is a convenience wrapper around [NewDecoder] for callers that already
// have the full compressed payload in memory.
func Decode(compressed []byte, p Params) ([]uint32, error) {
	return (&Decoder{br: &bitReader{data: compressed}, params: p}).DecodeAll()
}

// DecodeInto decompresses into a caller-supplied buffer. The buffer is
// resliced to exactly p.NumValues; its capacity must be at least p.NumValues
// or a fresh slice is allocated. Use this on hot paths (GRIB2 ingest) to
// reuse a single backing array across many decodes and avoid GC pressure.
func DecodeInto(buf []uint32, compressed []byte, p Params) ([]uint32, error) {
	return (&Decoder{br: &bitReader{data: compressed}, params: p, outBuf: buf}).DecodeAll()
}

// Decoder reads AEC-compressed data from an [io.Reader].
type Decoder struct {
	br     *bitReader
	params Params
	outBuf []uint32 // optional caller-supplied destination; see DecodeInto
}

// NewDecoder creates a streaming AEC decoder that reads compressed data
// from r. Call [Decoder.DecodeAll] to decompress all values.
func NewDecoder(r io.Reader, p Params) *Decoder {
	return &Decoder{
		br:     newStreamBitReader(r),
		params: p,
	}
}

// DecodeAll decompresses all values and returns them as a uint32 slice.
func (d *Decoder) DecodeAll() ([]uint32, error) {
	p := d.params

	if p.NumValues < 0 {
		return nil, fmt.Errorf("aec: NumValues must be >= 0")
	}
	if p.NumValues == 0 {
		return nil, nil
	}
	if p.BitsPerSample < 0 || p.BitsPerSample > 32 {
		return nil, fmt.Errorf("aec: BitsPerSample must be 0..32, got %d", p.BitsPerSample)
	}
	if p.BitsPerSample == 0 {
		return make([]uint32, p.NumValues), nil
	}
	if p.Flags&FlagSigned != 0 {
		return nil, fmt.Errorf("aec: signed data not supported")
	}
	if p.Flags&FlagRestricted != 0 {
		return nil, fmt.Errorf("aec: restricted mode not supported")
	}
	if p.RSI <= 0 {
		return nil, fmt.Errorf("aec: RSI must be > 0, got %d", p.RSI)
	}
	if p.BlockSize <= 0 || p.BlockSize&1 != 0 {
		return nil, fmt.Errorf("aec: BlockSize must be even and > 0, got %d", p.BlockSize)
	}

	preprocess := p.Flags&FlagPreprocess != 0
	padRSI := p.Flags&FlagPadRSI != 0
	var idLen int
	switch {
	case p.BitsPerSample > 16:
		idLen = 5
	case p.BitsPerSample > 8:
		idLen = 4
	default:
		idLen = 3
	}

	br := d.br
	var out []uint32
	if cap(d.outBuf) >= p.NumValues {
		out = d.outBuf[:0]
	} else {
		out = make([]uint32, 0, p.NumValues)
	}
	xmax := uint32(0xFFFFFFFF)
	if p.BitsPerSample < 32 {
		xmax = uint32((1 << p.BitsPerSample) - 1)
	}

	firstRSI := true
	// Stop at the first underflow: decoding the zeros a short read returns only
	// burns CPU and can surface a misleading data error instead of the EOF.
	for len(out) < p.NumValues && !br.underflow {
		if padRSI && !firstRSI {
			// Discard remaining bits in the current byte to align
			// to a byte boundary (CCSDS 121.0-B-3 §4.3.2).
			br.bits -= br.bits % 8
		}
		firstRSI = false
		rsiStart := len(out)
		// Reference samples exist only with preprocessing (libaec: state->ref
		// is gated on state->pp).
		refPending := preprocess

		for blocksDecoded := 0; blocksDecoded < p.RSI && len(out) < p.NumValues && !br.underflow; {
			id := br.readBits(idLen)
			codedInBlock := p.BlockSize

			switch {
			case id == 0:
				// Low-entropy: sub-bit is read BEFORE reference (libaec order:
				// m_id -> m_low_entropy reads sub-bit -> m_low_entropy_ref reads ref).
				// Note: codedInBlock is unused in this branch — zero-block and SE
				// each track their own sample count via blocksDecoded / `i`.
				subBit := br.readBits(1)
				if refPending {
					out = append(out, uint32(br.readBits(p.BitsPerSample)))
					refPending = false
				}
				if subBit == 0 {
					// Zero-block.
					const ros = 5
					fs := br.readFS()
					if br.underflow {
						break
					}
					zeroBlocks := fs + 1
					if zeroBlocks == ros {
						// Fill-to-boundary: clamp by both segment (64-block)
						// and RSI boundaries (libaec m_zero_block).
						segPos := blocksDecoded % 64
						toSeg := 64 - segPos
						toRSI := p.RSI - blocksDecoded
						zeroBlocks = toSeg
						if toRSI < zeroBlocks {
							zeroBlocks = toRSI
						}
					} else if zeroBlocks > ros {
						zeroBlocks--
					}
					if blocksDecoded+zeroBlocks > p.RSI {
						// libaec m_zero_block: overrunning the RSI is AEC_DATA_ERROR.
						return nil, fmt.Errorf("aec: zero-block run of %d blocks overruns RSI boundary", zeroBlocks)
					}
					refSamples := 0
					if preprocess && blocksDecoded == 0 {
						refSamples = 1
					}
					zeroSamples := zeroBlocks*p.BlockSize - refSamples
					remaining := p.NumValues - len(out)
					if zeroSamples > remaining {
						zeroSamples = remaining
					}
					if zeroSamples > 0 {
						// cap(out) >= NumValues always; clear() so a reused
						// DecodeInto buffer doesn't leak old data as fake zeros.
						start := len(out)
						out = out[:start+zeroSamples]
						clear(out[start:])
					}
					blocksDecoded += zeroBlocks
					continue
				}
				// Second extension: libaec m_se starts at i=state->ref
				// (1 only for the first block of an RSI with preprocessing).
				i := 0
				if preprocess && blocksDecoded == 0 {
					i = 1
				}
				for i < p.BlockSize && len(out) < p.NumValues {
					gamma := br.readFS()
					if br.underflow {
						break
					}
					if gamma >= seTableSize {
						return nil, fmt.Errorf("aec: SE gamma %d out of range", gamma)
					}
					d0, d1 := seTable[gamma][0], seTable[gamma][1]
					if i&1 == 0 {
						out = append(out, d0)
						i++
					}
					if len(out) < p.NumValues {
						out = append(out, d1)
					}
					i++
				}

			case id == (1<<idLen)-1:
				// No compression.
				if refPending {
					out = append(out, uint32(br.readBits(p.BitsPerSample)))
					codedInBlock = p.BlockSize - 1
					refPending = false
				}
				for i := 0; i < codedInBlock && len(out) < p.NumValues; i++ {
					out = append(out, uint32(br.readBits(p.BitsPerSample)))
				}

			default:
				// Split-sample (Rice/Golomb), k = id - 1.
				if refPending {
					out = append(out, uint32(br.readBits(p.BitsPerSample)))
					codedInBlock = p.BlockSize - 1
					refPending = false
				}
				// All FS values first, then all k-bit remainders (libaec m_split).
				// The stream carries a full block (the encoder pads the last
				// one): FS values past NumValues are consumed but not stored.
				k := int(id) - 1
				startIdx := len(out)
				n := codedInBlock
				if rem := p.NumValues - len(out); n > rem {
					n = rem
				}
				for i := 0; i < n; i++ {
					fs := br.readFS()
					if fs > int(xmax>>k) { // fs<<k would exceed BitsPerSample (and could wrap uint32)
						if br.underflow {
							break
						}
						return nil, fmt.Errorf("aec: split-sample FS %d with k=%d exceeds %d-bit range", fs, k, p.BitsPerSample)
					}
					out = append(out, uint32(fs)<<k)
				}
				if br.underflow {
					break
				}
				for i := n; i < codedInBlock; i++ {
					br.readFS()
				}
				if k > 0 {
					for i := 0; i < n; i++ {
						out[startIdx+i] += uint32(br.readBits(k))
					}
				}
			}
			blocksDecoded++
		}

		// Postprocessor: inverse mapper + inverse predictor.
		// A corrupt split block can yield mapped values wider than
		// BitsPerSample; libaec rejects most of these (AEC_DATA_ERROR) and
		// truncates the rest. Check before the inverse mapper masks them.
		if !br.underflow && p.BitsPerSample < 32 {
			for i, v := range out[rsiStart:] {
				if v > xmax {
					return nil, fmt.Errorf("aec: sample %d (%d) exceeds %d-bit range", rsiStart+i, v, p.BitsPerSample)
				}
			}
		}
		if preprocess {
			inversePreprocess(out[rsiStart:], xmax)
		}
	}

	return out, br.err()
}

// inversePreprocess reverses NN preprocessing: inverse mapper then inverse predictor.
func inversePreprocess(samples []uint32, xmax uint32) {
	if len(samples) < 2 {
		return
	}
	prev := samples[0]
	for i := 1; i < len(samples); i++ {
		d := samples[i]
		theta := prev
		if xmax-prev < theta {
			theta = xmax - prev
		}
		var val uint32
		if d <= 2*theta {
			// Zigzag decode: even d -> prev + d/2, odd d -> prev - (d+1)/2,
			// branch-free via two's-complement (libaec decode.c inverse map).
			val = (prev + ((d >> 1) ^ -(d & 1))) & xmax
		} else if theta == prev {
			val = d & xmax
		} else {
			val = (xmax - d) & xmax
		}
		samples[i] = val
		prev = val
	}
}

// seTableSize matches libaec's SE_TABLE_SIZE (91 entries, gamma 0–90).
// The SE coding option is only selected by the encoder for low-entropy blocks,
// so gamma values stay small regardless of bitsPerSample.
const seTableSize = 91

// seTable is the precomputed second-extension lookup table.
var seTable = func() [][2]uint32 {
	table := make([][2]uint32, seTableSize)
	gamma := 0
	for beta := 0; gamma < seTableSize; beta++ {
		for d1 := 0; d1 <= beta && gamma < seTableSize; d1++ {
			table[gamma] = [2]uint32{uint32(beta - d1), uint32(d1)}
			gamma++
		}
	}
	return table
}()
