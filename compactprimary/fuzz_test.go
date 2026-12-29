package compactprimary

import "testing"

func FuzzOpenStamps(f *testing.F) {
	sec, _, err := AppendStampSection(nil, []RowStamp{
		{Wall: 1000, Logical: 1},
		{Wall: 1005, Logical: 2},
		{Wall: 1000, Logical: 1},
		{Wall: 1010, Logical: 3},
	}, nil)
	if err == nil {
		f.Add(sec, 4)
	}
	f.Add([]byte{}, 0)
	f.Fuzz(func(t *testing.T, data []byte, rows int) {
		if rows < 0 || rows > StripeMaxRows {
			return
		}
		sv, ok := OpenStamps(data, rows)
		if ok {
			for r := 0; r < rows && r < 16; r++ {
				_ = sv.At(r)
			}
			_ = sv.ValidateEntries()
		}
	})
}

func FuzzValidateUnionShape(f *testing.F) {
	var us UnionScratch
	raw, flags, err := us.EncodeUnionObjects(nil, [][]byte{
		[]byte(`{"a":1,"b":"x"}`),
		[]byte(`{"a":2,"c":true}`),
	}, nil)
	if err == nil {
		f.Add(raw, 2, flags)
	}
	f.Add([]byte("bad"), 1, uint8(FlagHasUnion))
	f.Fuzz(func(t *testing.T, raw []byte, rows int, flags uint8) {
		if rows < 0 || rows > 64 {
			return
		}
		if ValidateUnionShape(raw, rows, flags, nil) == nil {
			u, ok := OpenUnionShape(raw, nil, flags&FlagHasTableDict != 0)
			if ok {
				var dst []byte
				for r := 0; r < u.Rows && r < 8; r++ {
					dst, _ = u.AppendValue(dst[:0], r, nil)
				}
			}
		}
	})
}

func FuzzCanonicalInt64Value(f *testing.F) {
	f.Add([]byte("0"))
	f.Add([]byte("-9223372036854775808"))
	f.Add([]byte("9223372036854775807"))
	f.Add([]byte("-0"))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = CanonicalInt64Value(b)
	})
}
