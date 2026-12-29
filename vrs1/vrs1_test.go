package vrs1

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"testing"
)

func testSchema(t testing.TB) *Schema {
	t.Helper()
	s, err := CompileSchema([]ColumnSpec{
		{Name: "id", Kind: ColInt64},
		{Name: "score", Kind: ColFloat64},
		{Name: "active", Kind: ColBool},
		{Name: "region", Kind: ColText},
		{Name: "ts", Kind: ColTimestamp},
		{Name: "uid", Kind: ColUUID},
		{Name: "note", Kind: ColText},
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func makeDataset(rows int) []ColumnInput {
	regions := [][]byte{[]byte("us-east-1"), []byte("us-west-2"), []byte("eu-west-1"), []byte("ap-south-1")}
	ids := make([]int64, rows)
	scores := make([]float64, rows)
	actives := make([]bool, rows)
	regionCol := make([][]byte, rows)
	ts := make([]int64, rows)
	uids := make([][16]byte, rows)
	notes := make([][]byte, rows)
	nullsScore := make([]byte, bitmapBytes(rows))
	nullsNote := make([]byte, bitmapBytes(rows))
	nullsID := make([]byte, bitmapBytes(rows))
	for i := range rows {
		ids[i] = int64(1_000_000 + i)
		scores[i] = float64(1000+i%500) / 10.0
		actives[i] = (i & 1) == 0
		regionCol[i] = regions[i%len(regions)]
		ts[i] = 1735000000_000_000_000 + int64(i)*1_000_000
		uids[i] = [16]byte{byte(i), byte(i >> 8), 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
		notes[i] = []byte(fmt.Sprintf("order-%06d-status-ok", i))
		if i%17 == 0 {
			nullsScore[i>>3] |= 1 << (uint(i) & 7)
		}
		if i%19 == 0 {
			nullsNote[i>>3] |= 1 << (uint(i) & 7)
		}
		if i < 2 {
			nullsID[i>>3] |= 1 << (uint(i) & 7)
		}
	}
	return []ColumnInput{
		{Kind: ColInt64, Ints: ids, Nulls: nullsID},
		{Kind: ColFloat64, Floats: scores, Nulls: nullsScore},
		{Kind: ColBool, Bools: actives},
		{Kind: ColText, Texts: regionCol},
		{Kind: ColTimestamp, Ints: ts},
		{Kind: ColUUID, UUIDs: uids},
		{Kind: ColText, Texts: notes, Nulls: nullsNote},
	}
}

func TestStripeRoundTripAndEdgeCases(t *testing.T) {
	schema := testSchema(t)
	for _, n := range []int{0, 1, 2, 7, 8, 65, 513} {
		t.Run(fmt.Sprintf("rows=%d", n), func(t *testing.T) {
			cols := makeDataset(n)
			var scratch Scratch
			enc, err := EncodeInto(nil, schema, n, cols, &scratch)
			if err != nil {
				t.Fatalf("encode: %v", err)
			}
			stripe, err := Open(enc, schema)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			if stripe.RowCount() != n {
				t.Fatalf("rows=%d want=%d", stripe.RowCount(), n)
			}
			ids, idNulls, err := stripe.ProjectInt64ColumnInto(nil, nil, 0)
			if err != nil {
				t.Fatalf("project id: %v", err)
			}
			scores, scNulls, err := stripe.ProjectFloat64ColumnInto(nil, nil, 1, &scratch)
			if err != nil {
				t.Fatalf("project score: %v", err)
			}
			actives, _, err := stripe.ProjectBoolColumnInto(nil, nil, 2)
			if err != nil {
				t.Fatalf("project active: %v", err)
			}
			_, regions, _, err := stripe.ProjectTextColumnInto(nil, nil, nil, 3, &scratch)
			if err != nil {
				t.Fatalf("project region: %v", err)
			}
			ts, _, err := stripe.ProjectInt64ColumnInto(nil, nil, 4)
			if err != nil {
				t.Fatalf("project ts: %v", err)
			}
			uids, _, err := stripe.ProjectUUIDColumnInto(nil, nil, 5)
			if err != nil {
				t.Fatalf("project uid: %v", err)
			}
			_, notes, noteNulls, err := stripe.ProjectTextColumnInto(nil, nil, nil, 6, &scratch)
			if err != nil {
				t.Fatalf("project note: %v", err)
			}
			for r := range n {
				idNull := len(cols[0].Nulls) != 0 && (cols[0].Nulls[r>>3]&(1<<(uint(r)&7))) != 0
				gotIDNull := len(idNulls) != 0 && (idNulls[r>>3]&(1<<(uint(r)&7))) != 0
				if idNull != gotIDNull || (!idNull && ids[r] != cols[0].Ints[r]) {
					t.Fatalf("row %d id mismatch", r)
				}
				ptID, ptNull, err := stripe.ReadRowInt64(0, r)
				if err != nil || ptNull != idNull || (!idNull && ptID != cols[0].Ints[r]) {
					t.Fatalf("row %d ReadRowInt64 mismatch", r)
				}
				scNull := len(cols[1].Nulls) != 0 && (cols[1].Nulls[r>>3]&(1<<(uint(r)&7))) != 0
				gotScNull := len(scNulls) != 0 && (scNulls[r>>3]&(1<<(uint(r)&7))) != 0
				if scNull != gotScNull || (!scNull && math.Float64bits(scores[r]) != math.Float64bits(cols[1].Floats[r])) {
					t.Fatalf("row %d score mismatch", r)
				}
				if actives[r] != cols[2].Bools[r] {
					t.Fatalf("row %d active mismatch", r)
				}
				if !bytes.Equal(regions[r], cols[3].Texts[r]) {
					t.Fatalf("row %d region mismatch", r)
				}
				ptReg, _, err := stripe.ReadRowText(nil, 3, r, &scratch)
				if err != nil || !bytes.Equal(ptReg, cols[3].Texts[r]) {
					t.Fatalf("row %d ReadRowText(region) mismatch", r)
				}
				if ts[r] != cols[4].Ints[r] {
					t.Fatalf("row %d ts mismatch", r)
				}
				if uids[r] != cols[5].UUIDs[r] {
					t.Fatalf("row %d uid mismatch", r)
				}
				noteNull := len(cols[6].Nulls) != 0 && (cols[6].Nulls[r>>3]&(1<<(uint(r)&7))) != 0
				gotNoteNull := len(noteNulls) != 0 && (noteNulls[r>>3]&(1<<(uint(r)&7))) != 0
				if noteNull != gotNoteNull || (!noteNull && !bytes.Equal(notes[r], cols[6].Texts[r])) {
					t.Fatalf("row %d note mismatch", r)
				}
			}
			scratch.ClearBorrowed()
			if scratch.RetainedBytes() < 0 {
				t.Fatal("negative RetainedBytes")
			}
		})
	}
}

func TestStripeCorruptionAndZeroAlloc(t *testing.T) {
	schema := testSchema(t)
	cols := makeDataset(256)
	var scratch Scratch
	enc, err := EncodeInto(nil, schema, 256, cols, &scratch)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), enc...)
	bad[len(bad)-1] ^= 1
	if _, err := Open(bad, schema); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("expected ErrCorrupt, got %v", err)
	}

	buf := make([]byte, 0, len(enc)*2)
	allocs := testing.AllocsPerRun(100, func() {
		var err error
		buf, err = EncodeInto(buf[:0], schema, 256, cols, &scratch)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = Open(buf, schema); err != nil {
			t.Fatal(err)
		}
	})
	if allocs != 0 {
		t.Fatalf("warm encode+open allocs = %.2f, want 0", allocs)
	}
}

func ExampleEncodeInto() {
	schema, _ := CompileSchema([]ColumnSpec{
		{Name: "id", Kind: ColInt64},
		{Name: "region", Kind: ColText},
	})
	cols := []ColumnInput{
		{Kind: ColInt64, Ints: []int64{10, 11, 12, 13}},
		{Kind: ColText, Texts: [][]byte{[]byte("us"), []byte("eu"), []byte("us"), []byte("ap")}},
	}
	var scratch Scratch
	wire, err := EncodeInto(nil, schema, 4, cols, &scratch)
	if err != nil {
		panic(err)
	}
	stripe, err := Open(wire, schema)
	if err != nil {
		panic(err)
	}
	v, isNull, _ := stripe.ReadRowInt64(0, 2)
	fmt.Printf("rows=%d row2=%d null=%v\n", stripe.RowCount(), v, isNull)
	// Output:
	// rows=4 row2=12 null=false
}

func FuzzOpenStripe(f *testing.F) {
	schema, _ := CompileSchema([]ColumnSpec{
		{Name: "id", Kind: ColInt64},
		{Name: "tag", Kind: ColText},
	})
	cols := []ColumnInput{
		{Kind: ColInt64, Ints: []int64{1, 2, 3, 4}},
		{Kind: ColText, Texts: [][]byte{[]byte("a"), []byte("b"), []byte("a"), []byte("b")}},
	}
	var sc Scratch
	valid, _ := EncodeInto(nil, schema, 4, cols, &sc)
	f.Add(valid)
	f.Add([]byte("VRS1"))
	f.Fuzz(func(t *testing.T, data []byte) {
		stripe, err := Open(data, schema)
		if err != nil {
			return
		}
		var lsc Scratch
		_, _, _ = stripe.ProjectInt64ColumnInto(nil, nil, 0)
		_, _, _, _ = stripe.ProjectTextColumnInto(nil, nil, nil, 1, &lsc)
	})
}

func BenchmarkEncodeAndOpen_512Rows(b *testing.B) {
	schema := testSchema(b)
	cols := makeDataset(512)
	var scratch Scratch
	enc, err := EncodeInto(nil, schema, 512, cols, &scratch)
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 0, len(enc)*2)
	b.SetBytes(int64(len(enc)))
	b.ReportAllocs()
	for range b.N {
		buf, err = EncodeInto(buf[:0], schema, 512, cols, &scratch)
		if err != nil {
			b.Fatal(err)
		}
		if _, err = Open(buf, schema); err != nil {
			b.Fatal(err)
		}
	}
}
