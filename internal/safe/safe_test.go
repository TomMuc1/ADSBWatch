package safe

import "testing"

func TestDoRecovers(t *testing.T) {
	if !Do("t", func() { panic("boom") }) {
		t.Error("panic not reported")
	}
	if Do("t", func() {}) {
		t.Error("no panic expected")
	}
}
