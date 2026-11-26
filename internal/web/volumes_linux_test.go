package web

import "testing"

func TestExtraVolumesLinux(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ADSBWATCH_DATA_DIR", dir)
	v := extraVolumes("/var/lib/adsbwatch/adsbwatch.db")
	if len(v) != 1 || v[0].Path != dir || v[0].Name != "Datenordner im Home" {
		t.Fatalf("%+v", v)
	}
	t.Setenv("ADSBWATCH_DATA_DIR", dir+"/nope")
	if v := extraVolumes("/var/lib/adsbwatch/adsbwatch.db"); len(v) != 0 {
		t.Errorf("missing folder listed: %+v", v)
	}
	t.Setenv("ADSBWATCH_DATA_DIR", "")
	if v := extraVolumes("/var/lib/adsbwatch/adsbwatch.db"); len(v) != 0 {
		t.Errorf("unexpected: %+v", v)
	}
}
