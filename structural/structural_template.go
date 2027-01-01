package structural

import (
	"encoding/binary"

	"github.com/thesyncim/vibecodec/templatepage"
)

// TryEncodeTemplate encodes values as a structural VS v1 VTP1 pattern-template
// column appended to dst using caller-owned scratch sc for zero-allocation warm
// calls. It returns (dst[:start], false) when the input is unsuitable or when
// the complete encoded frame (8-byte structural header + VTP1 page) is not
// strictly smaller than limit bytes.
//
// When cap(dst) >= len(dst)+limit, the VTP1 page is written directly into dst
// with zero extra copies or allocations.
func TryEncodeTemplate(dst []byte, values [][]byte, limit int, sc *StructuralScratch) ([]byte, bool) {
	if len(values) == 0 || len(values) > templatepage.MaxPageRows || len(values) > structuralMaxRows {
		return dst, false
	}
	if limit <= structuralHdrLen+templatepage.HeaderSize {
		return dst, false
	}
	if sc == nil {
		sc = new(StructuralScratch)
	}
	start := len(dst)
	bodyLimit := limit - structuralHdrLen
	var tail []byte
	if cap(dst) >= start+structuralHdrLen {
		tail = dst[start+structuralHdrLen : start+structuralHdrLen]
	}
	page, ok, err := templatepage.EncodeIfSmallerWithScratch(tail, values, nil, bodyLimit, &sc.template)
	if err != nil || !ok || len(page) >= bodyLimit {
		return dst[:start], false
	}
	dst = appendStructuralHeader(dst, StructuralTemplate, len(values))
	if len(page) > 0 && cap(tail) >= len(page) {
		return dst[:start+structuralHdrLen+len(page)], true
	}
	return append(dst, page...), true
}

// parseTemplate strictly validates a VTP1 payload body and populates c.tpl.
// Null rows are rejected because StructuralColumn represents non-null strings.
func (c *StructuralColumn) parseTemplate(body []byte) error {
	if err := templatepage.OpenInto(&c.tpl, body); err != nil {
		return ErrStructuralCorrupt
	}
	if c.tpl.RowCount() != c.rows || c.tpl.NullCount() != 0 {
		return ErrStructuralCorrupt
	}
	return nil
}

// TemplatePage returns the opened VTP1 page when Kind() == StructuralTemplate,
// enabling direct part-level EvalPredicate/EvalPredicateRows pushdown without
// reconstructing full strings.
func (c *StructuralColumn) TemplatePage() (*templatepage.Page, bool) {
	if c == nil || c.kind != StructuralTemplate {
		return nil, false
	}
	return &c.tpl, true
}

func (c *StructuralColumn) templateRowLen(row int) (int, bool) {
	n, isNull, err := c.tpl.RowLen(row)
	if err != nil || isNull {
		return 0, false
	}
	return n, true
}

func (c *StructuralColumn) decodeTemplateRow(dst []byte, row int) ([]byte, error) {
	start := len(dst)
	out, isNull, err := c.tpl.AppendRow(row, dst)
	if err != nil {
		return dst[:start], ErrStructuralCorrupt
	}
	if isNull {
		return dst[:start], ErrStructuralCorrupt
	}
	return out, nil
}

// UpdateTemplateColumnInto applies updates to a StructuralTemplate frame src
// into dst (allocating a fresh slice if cap(dst) is insufficient), using
// caller-owned scratch sc for zero-allocation warm updates.
//
// The returned UpdateResult.Page holds the complete structural frame (8-byte
// VS v1 header + updated VTP1 payload) and propagates NeedsReencode,
// ChangedParts, ReusedParts, and InPlace from templatepage.UpdateRowsInto.
// Null row updates are rejected. dst must not overlap src, and src is never
// mutated.
func UpdateTemplateColumnInto(dst, src []byte, updates []templatepage.RowUpdate, sc *templatepage.UpdateScratch) (templatepage.UpdateResult, error) {
	if !hasStructuralHeader(src) {
		return templatepage.UpdateResult{}, ErrStructuralCorrupt
	}
	if StructuralKind(src[3]) != StructuralTemplate {
		return templatepage.UpdateResult{}, ErrStructuralWrongKind
	}
	rows := binary.LittleEndian.Uint32(src[4:8])
	if rows > structuralMaxRows {
		return templatepage.UpdateResult{}, ErrStructuralCorrupt
	}
	payload := src[structuralHdrLen:]
	if len(payload) < templatepage.HeaderSize {
		return templatepage.UpdateResult{}, ErrStructuralCorrupt
	}
	pageRows := binary.LittleEndian.Uint32(payload[8:12])
	if pageRows != rows {
		return templatepage.UpdateResult{}, ErrStructuralCorrupt
	}
	for _, u := range updates {
		if u.IsNull {
			return templatepage.UpdateResult{}, templatepage.ErrInvalidUpdate
		}
	}
	var tail []byte
	if cap(dst) >= structuralHdrLen {
		tail = dst[structuralHdrLen:structuralHdrLen]
	}
	res, err := templatepage.UpdateRowsInto(tail, payload, updates, sc)
	if err != nil {
		return templatepage.UpdateResult{}, err
	}
	if len(res.Page) > 0 && cap(tail) >= len(res.Page) {
		out := dst[:structuralHdrLen+len(res.Page)]
		copy(out[:structuralHdrLen], src[:structuralHdrLen])
		res.Page = out
		return res, nil
	}
	out := make([]byte, structuralHdrLen+len(res.Page))
	copy(out[:structuralHdrLen], src[:structuralHdrLen])
	copy(out[structuralHdrLen:], res.Page)
	res.Page = out
	return res, nil
}
