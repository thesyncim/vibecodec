package columnbatch

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"testing"
)

func TestWideChunkAllNullZeroesPayload(t *testing.T) {
	const totalRows = MaxBatchRows + 128
	specs := []ColSpec{
		{Name: "i", Type: TypeInt64},
		{Name: "f", Type: TypeFloat64},
		{Name: "b", Type: TypeBool},
		{Name: "s", Type: TypeBytes},
		{Name: "d", Type: TypeDecimal, Scale: 2},
		{Name: "y", Type: TypeDynamic},
	}

	cols := make([]craftedCol, len(specs))
	for i, sp := range specs {
		cols[i] = craftedCol{
			name:    sp.Name,
			colType: sp.Type,
			enc:     EncAllNull,
			flags:   colFlagAllNull,
			scale:   sp.Scale,
		}
	}
	stripe := buildCraftedStripe(totalRows, cols...)

	dst := GetBatch()
	defer PutBatch(dst)
	dst.ResetSchema(specs...)
	for i := range 32 {
		dst.Cols[0].AppendInt64(int64(i + 1))
		dst.Cols[1].AppendFloat64(float64(i) + 1.5)
		dst.Cols[2].AppendBool(i%2 == 0)
		dst.Cols[3].AppendString("stale-value")
		dst.Cols[4].AppendInt64(int64(i + 100))
		dst.Cols[5].AppendDynamicInt64(int64(i + 7))
	}
	dst.Rows = 32

	var sc CompressedOpScratch
	for _, chunk := range []struct{ start, count int }{
		{0, 64},
		{64, MaxBatchRows},
		{MaxBatchRows, 128},
	} {
		if err := DecodeWideStripeChunkWithScratchInto(dst, stripe, chunk.start, chunk.count, nil, &sc); err != nil {
			t.Fatalf("chunk(%d,%d): %v", chunk.start, chunk.count, err)
		}
		nw := NullWords(chunk.count)
		if dst.Rows != chunk.count {
			t.Fatalf("chunk(%d,%d): dst.Rows=%d want %d", chunk.start, chunk.count, dst.Rows, chunk.count)
		}
		for ci, sp := range specs {
			col := &dst.Cols[ci]
			if len(col.Nulls) != nw {
				t.Fatalf("chunk(%d,%d) col %s: len(Nulls)=%d want %d", chunk.start, chunk.count, sp.Name, len(col.Nulls), nw)
			}
			for r := range chunk.count {
				if !col.IsNull(r) {
					t.Fatalf("chunk(%d,%d) col %s row %d: want NULL", chunk.start, chunk.count, sp.Name, r)
				}
			}
			switch sp.Type {
			case TypeInt64, TypeDecimal:
				if len(col.I64) != chunk.count {
					t.Fatalf("col %s: len(I64)=%d want %d", sp.Name, len(col.I64), chunk.count)
				}
				for r, v := range col.I64 {
					if v != 0 {
						t.Fatalf("col %s row %d: got %d want 0", sp.Name, r, v)
					}
				}
			case TypeFloat64:
				if len(col.F64) != chunk.count {
					t.Fatalf("col %s: len(F64)=%d want %d", sp.Name, len(col.F64), chunk.count)
				}
				for r, v := range col.F64 {
					if math.Float64bits(v) != 0 {
						t.Fatalf("col %s row %d: got %x want 0", sp.Name, r, math.Float64bits(v))
					}
				}
			case TypeBool:
				if len(col.Bools) != nw {
					t.Fatalf("col %s: len(Bools)=%d want %d", sp.Name, len(col.Bools), nw)
				}
				for w, v := range col.Bools {
					if v != 0 {
						t.Fatalf("col %s word %d: got %x want 0", sp.Name, w, v)
					}
				}
			case TypeBytes:
				if len(col.Refs) != chunk.count {
					t.Fatalf("col %s: len(Refs)=%d want %d", sp.Name, len(col.Refs), chunk.count)
				}
				for r, v := range col.Refs {
					if v != 0 {
						t.Fatalf("col %s row %d: got %x want 0", sp.Name, r, v)
					}
				}
			case TypeDynamic:
				if len(col.Kinds) != chunk.count || len(col.Words) != chunk.count {
					t.Fatalf("col %s: len(Kinds)=%d len(Words)=%d want %d", sp.Name, len(col.Kinds), len(col.Words), chunk.count)
				}
			}
		}
	}
}

func TestSingleRowDecodeResizesNulls(t *testing.T) {
	const rows = 128
	var enc StripeEncoder

	// Build each encoded single-column stripe with all-valid rows.
	dodCol := Column{Type: TypeInt64}
	ts := int64(1_700_000_000_000_000)
	for i := range rows {
		ts += 1000 + int64(i%5)
		dodCol.AppendInt64(ts)
	}
	dodPayload, ok := enc.tryEncodeDoD(&dodCol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeDoD failed")
	}
	dodPayload = bytes.Clone(dodPayload)

	alpCol := Column{Type: TypeFloat64}
	for i := range rows {
		if i == 10 {
			alpCol.AppendFloat64(math.Inf(1)) // exception row
		} else {
			alpCol.AppendFloat64(float64(i*17%500) / 100.0)
		}
	}
	alpPayload, ok := enc.tryEncodeALP(&alpCol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeALP failed")
	}
	alpPayload = bytes.Clone(alpPayload)

	fsstCol := Column{Type: TypeBytes}
	for i := range rows {
		fsstCol.AppendString(fmt.Sprintf("prefix-service-%03d-payload-%04x", i, i*31))
	}
	fsstPayload, ok := enc.tryEncodeFSST(&fsstCol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeFSST failed")
	}
	fsstPayload = bytes.Clone(fsstPayload)

	dictBCol := Column{Type: TypeBytes}
	dictVals := []string{"alpha", "beta", "gamma", "delta"}
	for i := range rows {
		dictBCol.AppendString(dictVals[i%len(dictVals)])
	}
	dictBPayload, ok, err := enc.tryEncodeDictBytes(&dictBCol, rows, math.MaxInt)
	if err != nil || !ok {
		t.Fatalf("tryEncodeDictBytes: ok=%v err=%v", ok, err)
	}
	dictBPayload = bytes.Clone(dictBPayload)

	dictICol := Column{Type: TypeInt64}
	dictInts := []int64{100000, 200000, 300000, 400000}
	for i := range rows {
		dictIntsVal := dictInts[i%len(dictInts)]
		dictICol.AppendInt64(dictIntsVal)
	}
	dictIPayload, ok := enc.tryEncodeDictInt64(&dictICol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeDictInt64 failed")
	}
	dictIPayload = bytes.Clone(dictIPayload)

	tplCol := Column{Type: TypeBytes}
	for i := range rows {
		tplCol.AppendString(fmt.Sprintf("INFO request_id=%d latency_ms=%d status=200 ok", 1000+i, i%50))
	}
	tplPayload, ok, err := enc.tryEncodeTemplate(&tplCol, rows, math.MaxInt)
	if err != nil || !ok {
		t.Fatalf("tryEncodeTemplate: ok=%v err=%v", ok, err)
	}
	tplPayload = bytes.Clone(tplPayload)

	cases := []struct {
		name    string
		colType ColType
		enc     Encoding
		payload []byte
		rowIdxs []int
		check   func(t *testing.T, col *Column, rowIdx int)
	}{
		{
			name: "EncDoD", colType: TypeInt64, enc: EncDoD, payload: dodPayload, rowIdxs: []int{0, 65},
			check: func(t *testing.T, col *Column, rowIdx int) {
				if col.I64[0] != dodCol.I64[rowIdx] {
					t.Fatalf("got %d want %d", col.I64[0], dodCol.I64[rowIdx])
				}
			},
		},
		{
			name: "EncALP", colType: TypeFloat64, enc: EncALP, payload: alpPayload, rowIdxs: []int{3, 10},
			check: func(t *testing.T, col *Column, rowIdx int) {
				if math.Float64bits(col.F64[0]) != math.Float64bits(alpCol.F64[rowIdx]) {
					t.Fatalf("got %v want %v", col.F64[0], alpCol.F64[rowIdx])
				}
			},
		},
		{
			name: "EncFSST", colType: TypeBytes, enc: EncFSST, payload: fsstPayload, rowIdxs: []int{7},
			check: func(t *testing.T, col *Column, rowIdx int) {
				if !bytes.Equal(col.Bytes(0), fsstCol.Bytes(rowIdx)) {
					t.Fatalf("got %q want %q", col.Bytes(0), fsstCol.Bytes(rowIdx))
				}
			},
		},
		{
			name: "EncDictBytes", colType: TypeBytes, enc: EncDict, payload: dictBPayload, rowIdxs: []int{5},
			check: func(t *testing.T, col *Column, rowIdx int) {
				if !bytes.Equal(col.Bytes(0), dictBCol.Bytes(rowIdx)) {
					t.Fatalf("got %q want %q", col.Bytes(0), dictBCol.Bytes(rowIdx))
				}
			},
		},
		{
			name: "EncDictInt64", colType: TypeInt64, enc: EncDict, payload: dictIPayload, rowIdxs: []int{5},
			check: func(t *testing.T, col *Column, rowIdx int) {
				if col.I64[0] != dictICol.I64[rowIdx] {
					t.Fatalf("got %d want %d", col.I64[0], dictICol.I64[rowIdx])
				}
			},
		},
		{
			name: "EncTemplate", colType: TypeBytes, enc: EncTemplate, payload: tplPayload, rowIdxs: []int{9},
			check: func(t *testing.T, col *Column, rowIdx int) {
				if !bytes.Equal(col.Bytes(0), tplCol.Bytes(rowIdx)) {
					t.Fatalf("got %q want %q", col.Bytes(0), tplCol.Bytes(rowIdx))
				}
			},
		},
	}

	dst := GetBatch()
	defer PutBatch(dst)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stripe := buildCraftedStripe(rows, craftedCol{
				name:    tc.name,
				colType: tc.colType,
				enc:     tc.enc,
				flags:   colFlagAllValid,
				payload: tc.payload,
			})
			for _, rowIdx := range tc.rowIdxs {
				if err := DecodeRowProjectedInto(dst, stripe, rowIdx, nil); err != nil {
					t.Fatalf("DecodeRowProjectedInto(%d): %v", rowIdx, err)
				}
				col := &dst.Cols[0]
				if len(col.Nulls) != NullWords(1) {
					t.Fatalf("row %d: len(Nulls)=%d want %d", rowIdx, len(col.Nulls), NullWords(1))
				}
				if col.Nulls[0] != 0 || col.IsNull(0) {
					t.Fatalf("row %d: expected non-null, Nulls[0]=%x", rowIdx, col.Nulls[0])
				}
				tc.check(t, col, rowIdx)
			}
		})
	}
}

func TestDecodeSelectedRowsValidationAndNullZeroing(t *testing.T) {
	const rows = 64
	nullBitmap := make([]byte, NullWords(rows)*8)
	binary.LittleEndian.PutUint64(nullBitmap, uint64(1)<<1|uint64(1)<<5)

	var enc StripeEncoder

	// Int64 raw, const, RLE, dict, DeltaFOR(mode 0 & 1), DoD.
	var iRaw, iConst, iRLE, iFOR0, iFOR1 []byte
	iRaw = make([]byte, rows*8)
	for i := range rows {
		binary.LittleEndian.PutUint64(iRaw[i*8:], uint64(100+i))
	}
	iConst = binary.LittleEndian.AppendUint64(nil, 42)
	iRLE = binary.LittleEndian.AppendUint32(nil, 1)
	iRLE = binary.LittleEndian.AppendUint16(iRLE, rows)
	iRLE = binary.LittleEndian.AppendUint64(iRLE, 77)

	iFOR0 = append(iFOR0, 0, 8) // mode=0, bw=8
	iFOR0 = binary.LittleEndian.AppendUint64(iFOR0, 50)
	for i := range rows {
		iFOR0 = append(iFOR0, byte(i))
	}
	iFOR1 = append(iFOR1, 1, 8) // mode=1, bw=8
	iFOR1 = binary.LittleEndian.AppendUint64(iFOR1, 10)
	iFOR1 = binary.LittleEndian.AppendUint64(iFOR1, 2)
	for range rows - 1 {
		iFOR1 = append(iFOR1, 1)
	}

	iDictCol := Column{Type: TypeInt64}
	iDoDCol := Column{Type: TypeInt64}
	for i := range rows {
		iDictCol.AppendInt64(int64(1000 * (1 + i%3)))
		iDoDCol.AppendInt64(int64(10000 + i*10))
	}
	iDictPayload, ok := enc.tryEncodeDictInt64(&iDictCol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeDictInt64 failed")
	}
	iDictPayload = bytes.Clone(iDictPayload)
	iDoDPayload, ok := enc.tryEncodeDoD(&iDoDCol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeDoD failed")
	}
	iDoDPayload = bytes.Clone(iDoDPayload)

	// Float64 raw, const, RLE, dict, DeltaFOR.
	fRaw := make([]byte, rows*8)
	for i := range rows {
		binary.LittleEndian.PutUint64(fRaw[i*8:], math.Float64bits(float64(i)+0.5))
	}
	fConst := binary.LittleEndian.AppendUint64(nil, math.Float64bits(3.25))
	fRLE := binary.LittleEndian.AppendUint32(nil, 1)
	fRLE = binary.LittleEndian.AppendUint16(fRLE, rows)
	fRLE = binary.LittleEndian.AppendUint64(fRLE, math.Float64bits(9.5))
	var fDict []byte
	fDict = binary.LittleEndian.AppendUint16(fDict, 1)
	fDict = append(fDict, 0) // bw=0
	fDict = binary.LittleEndian.AppendUint64(fDict, math.Float64bits(6.75))
	fDF := []byte{4} // keep=4 bytes
	for i := range rows {
		hi := uint32(math.Float64bits(float64(i+1)) >> 32)
		fDF = binary.LittleEndian.AppendUint32(fDF, hi)
	}

	// Bytes raw, const, dict, RLE, FSST.
	bRawLens := make([]byte, rows*4)
	bRawArena := make([]byte, 0, rows)
	for i := range rows {
		binary.LittleEndian.PutUint32(bRawLens[i*4:], 1)
		bRawArena = append(bRawArena, 'a')
	}
	bRaw := binary.LittleEndian.AppendUint32(nil, uint32(len(bRawArena)))
	bRaw = append(bRaw, bRawLens...)
	bRaw = append(bRaw, bRawArena...)

	bConst := binary.LittleEndian.AppendUint32(nil, 2)
	bConst = append(bConst, "hi"...)

	bRLE := binary.LittleEndian.AppendUint32(nil, 1)
	bRLE = binary.LittleEndian.AppendUint32(bRLE, 2)
	bRLE = binary.LittleEndian.AppendUint32(bRLE, 2)
	bRLE = append(bRLE, "ok"...)
	bRLE = binary.LittleEndian.AppendUint32(bRLE, 1)
	bRLE = binary.LittleEndian.AppendUint16(bRLE, rows)
	bRLE = binary.LittleEndian.AppendUint16(bRLE, 0)

	bDictCol := Column{Type: TypeBytes}
	bFSSTCol := Column{Type: TypeBytes}
	for i := range rows {
		if i == 1 || i == 5 {
			bDictCol.AppendNull()
			bFSSTCol.AppendNull()
		} else {
			bDictCol.AppendString([]string{"x1", "x2"}[i%2])
			bFSSTCol.AppendString(fmt.Sprintf("item-prefix-%03d-suffix-%03d", i, i*7))
		}
	}
	bDictPayload, ok, err := enc.tryEncodeDictBytes(&bDictCol, rows, math.MaxInt)
	if err != nil || !ok {
		t.Fatalf("tryEncodeDictBytes: ok=%v err=%v", ok, err)
	}
	bDictPayload = bytes.Clone(bDictPayload)
	bFSSTPayload, ok := enc.tryEncodeFSST(&bFSSTCol, rows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeFSST failed")
	}
	bFSSTPayload = bytes.Clone(bFSSTPayload)

	withNulls := func(p []byte) []byte {
		out := make([]byte, 0, len(nullBitmap)+len(p))
		out = append(out, nullBitmap...)
		return append(out, p...)
	}

	stripe := buildCraftedStripe(rows,
		craftedCol{name: "iRaw", colType: TypeInt64, enc: EncRaw, payload: withNulls(iRaw)},
		craftedCol{name: "iConst", colType: TypeInt64, enc: EncConst, payload: withNulls(iConst)},
		craftedCol{name: "iRLE", colType: TypeInt64, enc: EncRLE, payload: withNulls(iRLE)},
		craftedCol{name: "iDict", colType: TypeInt64, enc: EncDict, payload: withNulls(iDictPayload)},
		craftedCol{name: "iFOR0", colType: TypeInt64, enc: EncDeltaFOR, payload: withNulls(iFOR0)},
		craftedCol{name: "iFOR1", colType: TypeInt64, enc: EncDeltaFOR, payload: withNulls(iFOR1)},
		craftedCol{name: "iDoD", colType: TypeInt64, enc: EncDoD, payload: withNulls(iDoDPayload)},
		craftedCol{name: "fRaw", colType: TypeFloat64, enc: EncRaw, payload: withNulls(fRaw)},
		craftedCol{name: "fConst", colType: TypeFloat64, enc: EncConst, payload: withNulls(fConst)},
		craftedCol{name: "fRLE", colType: TypeFloat64, enc: EncRLE, payload: withNulls(fRLE)},
		craftedCol{name: "fDict", colType: TypeFloat64, enc: EncDict, payload: withNulls(fDict)},
		craftedCol{name: "fDF", colType: TypeFloat64, enc: EncDeltaFOR, payload: withNulls(fDF)},
		craftedCol{name: "bRaw", colType: TypeBytes, enc: EncRaw, payload: withNulls(bRaw)},
		craftedCol{name: "bConst", colType: TypeBytes, enc: EncConst, payload: withNulls(bConst)},
		craftedCol{name: "bDict", colType: TypeBytes, enc: EncDict, payload: withNulls(bDictPayload)},
		craftedCol{name: "bRLE", colType: TypeBytes, enc: EncRLE, payload: withNulls(bRLE)},
		craftedCol{name: "bFSST", colType: TypeBytes, enc: EncFSST, payload: withNulls(bFSSTPayload)},
	)

	dst := GetBatch()
	defer PutBatch(dst)
	var sc CompressedOpScratch

	// Selection > MaxBatchRows must return ErrBoundsExceeded.
	tooBig := make([]uint32, MaxBatchRows+1)
	for i := range tooBig {
		tooBig[i] = uint32(i)
	}
	if err := DecodeSelectedRowsInto(dst, stripe, tooBig, nil, &sc); !errors.Is(err, ErrBoundsExceeded) {
		t.Fatalf("len(sel)>MaxBatchRows: got err=%v want ErrBoundsExceeded", err)
	}

	// Duplicate index must return ErrBoundsExceeded.
	if err := DecodeSelectedRowsInto(dst, stripe, []uint32{0, 2, 2, 3}, nil, &sc); !errors.Is(err, ErrBoundsExceeded) {
		t.Fatalf("duplicate sel: got err=%v want ErrBoundsExceeded", err)
	}

	// Pre-populate dst with stale non-zero payloads and OOB refs.
	dst.prepareDecode(4, 17)
	for ci := range dst.Cols {
		switch {
		case ci < 7:
			dst.Cols[ci].resizeI64(4)
			for j := range 4 {
				dst.Cols[ci].I64[j] = 0x55555555
			}
		case ci < 12:
			dst.Cols[ci].resizeF64(4)
			for j := range 4 {
				dst.Cols[ci].F64[j] = 9876.5
			}
		default:
			dst.Cols[ci].resizeRefs(4)
			for j := range 4 {
				dst.Cols[ci].Refs[j] = PackRef(999999, 77)
			}
		}
	}

	sel := []uint32{0, 1, 2, 5}
	if err := DecodeSelectedRowsInto(dst, stripe, sel, nil, &sc); err != nil {
		t.Fatalf("DecodeSelectedRowsInto: %v", err)
	}
	for ci := range dst.Cols {
		col := &dst.Cols[ci]
		for _, pos := range []int{1, 3} { // rows 1 and 5 are NULL
			if !col.IsNull(pos) {
				t.Fatalf("col %s pos %d: expected NULL", col.Name, pos)
			}
			switch col.Type {
			case TypeInt64:
				if col.I64[pos] != 0 {
					t.Fatalf("col %s pos %d: stale I64=%d want 0", col.Name, pos, col.I64[pos])
				}
			case TypeFloat64:
				if math.Float64bits(col.F64[pos]) != 0 {
					t.Fatalf("col %s pos %d: stale F64=%x want 0", col.Name, pos, math.Float64bits(col.F64[pos]))
				}
			case TypeBytes:
				if col.Refs[pos] != 0 {
					t.Fatalf("col %s pos %d: stale Ref=%x want 0", col.Name, pos, col.Refs[pos])
				}
			}
		}
	}
}

func TestFilterEncodedFloat64RangeInfinities(t *testing.T) {
	posInf := math.Inf(1)
	negInf := math.Inf(-1)

	makeConst := func(v float64) []byte {
		return buildCraftedStripe(8, craftedCol{
			name:    "f",
			colType: TypeFloat64,
			enc:     EncConst,
			flags:   colFlagAllValid,
			payload: binary.LittleEndian.AppendUint64(nil, math.Float64bits(v)),
		})
	}

	var rlePayload []byte
	rlePayload = binary.LittleEndian.AppendUint32(rlePayload, 4)
	for _, run := range []struct {
		n uint16
		v float64
	}{
		{2, negInf},
		{2, 1.5},
		{2, posInf},
		{2, math.NaN()},
	} {
		rlePayload = binary.LittleEndian.AppendUint16(rlePayload, run.n)
		rlePayload = binary.LittleEndian.AppendUint64(rlePayload, math.Float64bits(run.v))
	}
	rleStripe := buildCraftedStripe(8, craftedCol{
		name:    "f",
		colType: TypeFloat64,
		enc:     EncRLE,
		flags:   colFlagAllValid,
		payload: rlePayload,
	})

	const alpRows = 64
	var alpCol Column
	alpCol.Type = TypeFloat64
	for i := range alpRows {
		switch i {
		case 1:
			alpCol.AppendFloat64(negInf)
		case 2:
			alpCol.AppendFloat64(posInf)
		case 3:
			alpCol.AppendFloat64(math.NaN())
		default:
			alpCol.AppendFloat64(float64(i%20) / 10.0)
		}
	}
	var enc StripeEncoder
	alpPayload, ok := enc.tryEncodeALP(&alpCol, alpRows, math.MaxInt)
	if !ok {
		t.Fatal("tryEncodeALP failed")
	}
	alpStripe := buildCraftedStripe(alpRows, craftedCol{
		name:    "f",
		colType: TypeFloat64,
		enc:     EncALP,
		flags:   colFlagAllValid,
		payload: alpPayload,
	})

	tests := []struct {
		name         string
		stripe       []byte
		lo, hi       float64
		hasLo, hasHi bool
		want         []uint32
	}{
		{"ConstPosInf_GE", makeConst(posInf), posInf, 0, true, false, []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
		{"ConstPosInf_EQ", makeConst(posInf), posInf, posInf, true, true, []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
		{"ConstPosInf_LE_NegInf", makeConst(posInf), 0, negInf, false, true, nil},
		{"ConstNegInf_LE", makeConst(negInf), 0, negInf, false, true, []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
		{"ConstNegInf_EQ", makeConst(negInf), negInf, negInf, true, true, []uint32{0, 1, 2, 3, 4, 5, 6, 7}},
		{"ConstNegInf_GE_PosInf", makeConst(negInf), posInf, 0, true, false, nil},
		{"RLE_GE_PosInf", rleStripe, posInf, 0, true, false, []uint32{4, 5}},
		{"RLE_EQ_PosInf", rleStripe, posInf, posInf, true, true, []uint32{4, 5}},
		{"RLE_LE_NegInf", rleStripe, 0, negInf, false, true, []uint32{0, 1}},
		{"RLE_EQ_NegInf", rleStripe, negInf, negInf, true, true, []uint32{0, 1}},
		{"ALP_GE_PosInf", alpStripe, posInf, 0, true, false, []uint32{2}},
		{"ALP_EQ_PosInf", alpStripe, posInf, posInf, true, true, []uint32{2}},
		{"ALP_LE_NegInf", alpStripe, 0, negInf, false, true, []uint32{1}},
		{"ALP_EQ_NegInf", alpStripe, negInf, negInf, true, true, []uint32{1}},
	}

	var sc CompressedOpScratch
	var got []uint32
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var matched bool
			var err error
			got, matched, err = FilterEncodedFloat64Range(tc.stripe, 0, tc.lo, tc.hi, tc.hasLo, tc.hasHi, got, &sc)
			if err != nil || !matched {
				t.Fatalf("matched=%v err=%v", matched, err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

func TestViewBytesWideClearsDict(t *testing.T) {
	src := GetBatch()
	defer PutBatch(src)
	src.ResetSchema(ColSpec{Name: "s", Type: TypeBytes})
	for i := range 64 {
		src.Cols[0].AppendString([]string{"a", "b", "c"}[i%3])
	}
	src.Rows = 64

	stripe, err := EncodeBatch(nil, src)
	if err != nil {
		t.Fatalf("EncodeBatch: %v", err)
	}
	dst := GetBatch()
	defer PutBatch(dst)
	if err := DecodeBatchInto(dst, stripe); err != nil {
		t.Fatalf("DecodeBatchInto: %v", err)
	}
	col := &dst.Cols[0]
	if !col.HasDict() {
		t.Fatal("expected decoded column to have dictionary metadata")
	}

	arena := []byte("xy")
	refs := []uint64{PackRef(0, 1), PackRef(1, 1)}
	nulls := []uint64{0}
	col.ViewBytesWide(refs, arena, nulls, false)
	if col.HasDict() {
		t.Fatal("expected ViewBytesWide to clear HasDict()")
	}
	if col.DictRefs != nil || col.DictCodes != nil {
		t.Fatalf("expected nil dict slices, got DictRefs=%v DictCodes=%v", col.DictRefs, col.DictCodes)
	}
}
