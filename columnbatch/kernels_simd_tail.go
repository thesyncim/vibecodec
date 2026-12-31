//go:build go1.27 && !go1.28 && goexperiment.simd && (amd64 || arm64)

package columnbatch

func evalCompareOp[T scalarNum](op CompareOp, a, b T) bool {
	switch op {
	case OpEQ:
		return a == b
	case OpNE:
		return a != b
	case OpLT:
		return a < b
	case OpLE:
		return a <= b
	case OpGT:
		return a > b
	case OpGE:
		return a >= b
	default:
		return false
	}
}
