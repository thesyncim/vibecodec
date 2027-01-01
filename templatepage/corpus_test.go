package templatepage_test

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/thesyncim/vibecodec/columnbatch"
	"github.com/thesyncim/vibecodec/compactstream"
	"github.com/thesyncim/vibecodec/structuralfsst"
	"github.com/thesyncim/vibecodec/templatepage"
)

type familySpec struct {
	name      string
	patterned bool
	gen       func(rng *rand.Rand, rows, variant int) ([][]byte, []uint64)
}

func make12Families() []familySpec {
	return []familySpec{
		{
			name:      "urls",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				refs := []string{"mail", "ads", "organic", "direct", "social", "partner"}
				base := 10000 + v*500
				for i := range rows {
					id := base + rng.Intn(max(16, rows*2))
					out[i] = fmt.Appendf(nil, "https://shop.example.com/product/%08d?ref=%s", id, refs[rng.Intn(len(refs))])
				}
				return out, nil
			},
		},
		{
			name:      "hosts",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				roles := []string{"web", "api", "db", "cache", "worker"}
				regions := []string{"us-east-1", "us-west-2", "eu-central-1", "ap-northeast-1"}
				envs := []string{"prod", "stage", "canary"}
				for i := range rows {
					num := (v*7 + rng.Intn(200)) % 999
					out[i] = fmt.Appendf(nil, "%s-%03d.%s.%s.internal", roles[rng.Intn(len(roles))], num, regions[rng.Intn(len(regions))], envs[rng.Intn(len(envs))])
				}
				return out, nil
			},
		},
		{
			name:      "uuids",
			patterned: true,
			gen: func(rng *rand.Rand, rows, _ int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				var u [16]byte
				for i := range rows {
					rng.Read(u[:])
					out[i] = fmt.Appendf(nil, "%08x-%04x-%04x-%04x-%012x", u[0:4], u[4:6], u[6:8], u[8:10], u[10:16])
				}
				return out, nil
			},
		},
		{
			name:      "emails",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				domains := []string{"example.com", "acme.org", "corp.io", "mail.net"}
				for i := range rows {
					out[i] = fmt.Appendf(nil, "user.%06d@%s", v*1000+rng.Intn(max(64, rows*4)), domains[rng.Intn(len(domains))])
				}
				return out, nil
			},
		},
		{
			name:      "file_paths",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				months := []string{"01", "02", "03", "04"}
				services := []string{"auth", "billing", "ingest", "search"}
				for i := range rows {
					out[i] = fmt.Appendf(nil, "/var/log/%s/2026/%s/%02d/worker-%04d.log",
						services[rng.Intn(len(services))], months[rng.Intn(len(months))],
						1+rng.Intn(28), v*10+rng.Intn(500))
				}
				return out, nil
			},
		},
		{
			name:      "api_routes",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				for i := range rows {
					oid := 100000 + v*100 + rng.Intn(max(64, rows*4))
					item := 1 + rng.Intn(99)
					out[i] = fmt.Appendf(nil, "/api/v1/orders/%08d/items/%02d", oid, item)
				}
				return out, nil
			},
		},
		{
			name:      "structured_logs",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				levels := []string{"INFO", "WARN", "ERROR", "DEBUG"}
				svcs := []string{"checkout", "auth", "catalog", "gateway"}
				statuses := []int{200, 201, 400, 404, 500}
				for i := range rows {
					out[i] = fmt.Appendf(nil,
						"level=%s ts=2026-03-%02dT%02d:%02d:%02dZ service=%s req=%06d status=%d latency=%dms",
						levels[rng.Intn(len(levels))],
						1+rng.Intn(28), rng.Intn(24), rng.Intn(60), rng.Intn(60),
						svcs[rng.Intn(len(svcs))], v*1000+rng.Intn(500000),
						statuses[rng.Intn(len(statuses))], 1+rng.Intn(250))
				}
				return out, nil
			},
		},
		{
			name:      "timestamps",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				for i := range rows {
					day := 1 + ((v + rng.Intn(28)) % 28)
					out[i] = fmt.Appendf(nil, "2026-03-%02dT%02d:%02d:%02d.%03dZ",
						day, rng.Intn(24), rng.Intn(60), rng.Intn(60), rng.Intn(1000))
				}
				return out, nil
			},
		},
		{
			name:      "skus",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				regions := []string{"US", "EU", "AP", "CA"}
				colors := []string{"BLK", "WHT", "RED", "BLU", "GRN"}
				for i := range rows {
					out[i] = fmt.Appendf(nil, "SKU-%s-%06d-%s",
						regions[rng.Intn(len(regions))],
						v*1000+rng.Intn(500000),
						colors[rng.Intn(len(colors))])
				}
				return out, nil
			},
		},
		{
			name:      "arns",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				buckets := []string{"prod-analytics-01", "prod-events-02", "prod-logs-03"}
				for i := range rows {
					out[i] = fmt.Appendf(nil, "arn:aws:s3:::%s/data/2026/%02d/part-%05d.parquet",
						buckets[rng.Intn(len(buckets))], 1+rng.Intn(12), v*100+rng.Intn(50000))
				}
				return out, nil
			},
		},
		{
			name:      "word_templates",
			patterned: true,
			gen: func(rng *rand.Rand, rows, v int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				tiers := []string{"express", "standard", "priority", "overnight"}
				for i := range rows {
					out[i] = fmt.Appendf(nil, "Order #%07d confirmed for customer %06d via %s shipping",
						1000000+v*1000+rng.Intn(max(64, rows*4)),
						100000+rng.Intn(900000),
						tiers[rng.Intn(len(tiers))])
				}
				return out, nil
			},
		},
		{
			name:      "free_text",
			patterned: false,
			gen: func(rng *rand.Rand, rows, _ int) ([][]byte, []uint64) {
				out := make([][]byte, rows)
				words := []string{"alpha", "note", "review", "customer", "follow", "urgent", "schedule", "summary", "check", "update", "draft", "ticket", "meeting", "feedback", "action", "status", "detail", "report"}
				delims := []string{" ", ", ", "; ", ": ", " - ", ". "}
				for i := range rows {
					var b bytes.Buffer
					nw := 5 + rng.Intn(14)
					for w := range nw {
						if w > 0 {
							b.WriteString(delims[rng.Intn(len(delims))])
						}
						b.WriteString(words[rng.Intn(len(words))])
					}
					out[i] = b.Bytes()
				}
				return out, nil
			},
		},
	}
}

func rawSize(rows [][]byte, nulls []uint64) int {
	total := 4 * (len(rows) + 1)
	if len(nulls) > 0 {
		total += (len(rows) + 7) >> 3
	}
	for i, r := range rows {
		if len(nulls) > 0 && (nulls[i>>6]>>(uint(i)&63))&1 != 0 {
			continue
		}
		total += len(r)
	}
	return total
}

func TestCorpus2160Columns(t *testing.T) {
	families := make12Families()
	pageSizes := []int{64, 256, 512, 1024, 2048, 4096}
	const variants = 30

	type familyStats struct {
		cols      int
		rawSum    int64
		fsstSum   int64
		csSum     int64
		cbSum     int64
		bestSum   int64
		tplSum    int64
		tplPicked int
		gatedSum  int64 // min(best, tpl) when size-gated
	}
	stats := make([]familyStats, len(families))

	var fsstBuf []byte
	var fsstSc structuralfsst.Scratch
	var csSc compactstream.Scratch
	var cbEnc columnbatch.StripeEncoder
	var cbBuf []byte
	cbBatch := columnbatch.GetBatch()
	defer columnbatch.PutBatch(cbBatch)
	var tplBuf []byte

	totalCols := 0
	for fi, fam := range families {
		for _, rowsN := range pageSizes {
			for v := range variants {
				totalCols++
				rng := rand.New(rand.NewSource(int64(fi*100000 + rowsN*100 + v + 1)))
				rows, nulls := fam.gen(rng, rowsN, v)
				// Inject NULLs, empty strings, or edge cases on a subset of variants.
				if fam.patterned && v%10 == 5 {
					nulls = make([]uint64, templatepage.BitsetWords(rowsN))
					for i := 0; i < rowsN; i += 29 {
						nulls[i>>6] |= 1 << (uint(i) & 63)
						rows[i] = nil
					}
					if rowsN >= 64 {
						rows[17] = []byte{}
					}
				}
				if fam.name == "word_templates" && v%7 == 3 && rowsN >= 64 {
					rows[5] = []byte("Order #0000001 confirmed for customer 000001 via café shipping")
				}

				raw := rawSize(rows, nulls)
				// Compare against structuralfsst (on non-null slice for fair byte measure).
				nonNullRows := make([][]byte, 0, rowsN)
				for i, r := range rows {
					if len(nulls) > 0 && (nulls[i>>6]>>(uint(i)&63))&1 != 0 {
						continue
					}
					nonNullRows = append(nonNullRows, r)
				}
				fsstBuf, _ = structuralfsst.EncodeInto(fsstBuf[:0], nonNullRows, &fsstSc)
				fsstLen := len(fsstBuf)

				// Compare against compactstream.
				csEnc := csSc.EncodeInto(nonNullRows)
				csLen := csEnc.EncodedBytes()

				// Compare against columnbatch StripeEncoder.
				cbBatch.ResetSchema(columnbatch.ColSpec{Name: "c", Type: columnbatch.TypeBytes})
				for i, r := range rows {
					if len(nulls) > 0 && (nulls[i>>6]>>(uint(i)&63))&1 != 0 {
						cbBatch.Cols[0].AppendNull()
					} else {
						cbBatch.Cols[0].AppendBytes(r)
					}
				}
				cbBatch.Rows = rowsN
				cbWire, err := cbEnc.EncodeBatch(cbBuf[:0], cbBatch)
				cbLen := raw
				if err == nil {
					cbBuf = cbWire
					cbLen = len(cbWire)
				}

				bestExisting := min(raw, min(fsstLen, min(csLen, cbLen)))

				// Encode with templatepage strictly size-gated against bestExisting!
				out, ok, err := templatepage.EncodeIfSmaller(tplBuf[:0], rows, nulls, bestExisting)
				if err != nil {
					t.Fatalf("%s rows=%d v=%d: EncodeIfSmaller err=%v", fam.name, rowsN, v, err)
				}
				if ok {
					tplBuf = out
					// Strict size-gate assertion: NEVER larger than best existing vibecodec encoding!
					if len(out) >= bestExisting {
						t.Fatalf("%s rows=%d v=%d: size gate violated! tpl=%d >= best=%d",
							fam.name, rowsN, v, len(out), bestExisting)
					}
					// Byte-exact round-trip assertion!
					p, err := templatepage.Open(out)
					if err != nil {
						t.Fatalf("%s rows=%d v=%d: Open failed: %v", fam.name, rowsN, v, err)
					}
					got, err := p.DecodeAll(nil)
					if err != nil {
						t.Fatalf("%s rows=%d v=%d: DecodeAll failed: %v", fam.name, rowsN, v, err)
					}
					for i := range rows {
						wantNull := len(nulls) > 0 && (nulls[i>>6]>>(uint(i)&63))&1 != 0
						if p.IsNull(i) != wantNull {
							t.Fatalf("%s rows=%d v=%d row %d: IsNull mismatch", fam.name, rowsN, v, i)
						}
						if !wantNull && !bytes.Equal(got[i], rows[i]) {
							t.Fatalf("%s rows=%d v=%d row %d: mismatch got=%q want=%q",
								fam.name, rowsN, v, i, got[i], rows[i])
						}
					}
				}

				// Also measure ungated size (against raw) strictly for reporting.
				ungatedLen := bestExisting
				if u, uok, uerr := templatepage.EncodeIfSmaller(nil, rows, nulls, raw); uerr == nil && uok {
					ungatedLen = len(u)
				}

				st := &stats[fi]
				st.cols++
				st.rawSum += int64(raw)
				st.fsstSum += int64(fsstLen)
				st.csSum += int64(csLen)
				st.cbSum += int64(cbLen)
				st.bestSum += int64(bestExisting)
				st.tplSum += int64(ungatedLen)
				if ok {
					st.tplPicked++
					st.gatedSum += int64(len(out))
				} else {
					st.gatedSum += int64(bestExisting)
				}
			}
		}
	}

	if totalCols != 2160 {
		t.Fatalf("expected 2160 columns, ran %d", totalCols)
	}

	t.Logf("%-16s %6s %9s %9s %9s %9s %9s %9s %7s %8s",
		"family", "cols", "raw_B", "fsst_B", "cs_B", "cb_B", "best_B", "tpl_B", "picked", "vs_raw")
	for fi, fam := range families {
		st := &stats[fi]
		vsRaw := 100.0 * float64(st.rawSum-st.gatedSum) / float64(st.rawSum)
		t.Logf("%-16s %6d %9d %9d %9d %9d %9d %9d %4d/%-3d %7.1f%%",
			fam.name, st.cols, st.rawSum/int64(st.cols), st.fsstSum/int64(st.cols),
			st.csSum/int64(st.cols), st.cbSum/int64(st.cols), st.bestSum/int64(st.cols),
			st.tplSum/int64(st.cols), st.tplPicked, st.cols, vsRaw)
		if st.gatedSum > st.bestSum {
			t.Fatalf("family %s: gated total %d > best existing total %d", fam.name, st.gatedSum, st.bestSum)
		}
		if fam.name == "free_text" && st.tplPicked != 0 {
			t.Fatalf("free_text must bail out and never be picked, got picked=%d", st.tplPicked)
		}
	}
}
