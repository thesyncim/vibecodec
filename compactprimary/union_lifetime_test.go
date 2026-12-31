package compactprimary

import "testing"

func TestUnionClearBorrowed(t *testing.T) {
	var u UnionScratch
	docs := [][]byte{[]byte(`{"a":1,"b":2}`), []byte(`{"a":2,"c":3}`), []byte(`{"a":4,"b":2}`)}
	raw, _, err := u.EncodeUnionObjects(nil, docs, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = u.EncodeUnionObjects(raw[:0], [][]byte{[]byte("bad")}, nil); err == nil {
		t.Fatal("invalid union accepted")
	}
	u.ClearBorrowed()
	if cap(u.denseValues) == 0 {
		t.Fatal("no retained slots")
	}
	for _, rows := range [...][][]byte{u.denseValues, u.kvCountsRaw, u.kvKeysRaw, u.kvValsRaw} {
		for _, v := range rows[:cap(rows)] {
			if v != nil {
				t.Fatal("union retained row")
			}
		}
	}
	for _, k := range u.keys[:cap(u.keys)] {
		if k.quoted != nil || k.unquoted != nil {
			t.Fatal("stale key")
		}
	}
}
