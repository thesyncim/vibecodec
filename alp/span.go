package alp

// ColumnSpan identifies a half-open [Start, End) byte range within a decoded
// contiguous string buffer.
type ColumnSpan struct {
	Start, End uint32
}
