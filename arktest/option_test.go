package arktest

import "testing"

func TestApplySkipsNilOptions(t *testing.T) {
	apply([]Option{nil, func(*options) {}, nil})
}
