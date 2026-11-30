package sysinfo

import "os"

// macOS has no /proc: there are no values of the computer. For the demo only,
// ADSBWATCH_DEMO_ROOT names a folder with invented files (tools/screenshots).
func defaultRoot() string { return os.Getenv("ADSBWATCH_DEMO_ROOT") }
