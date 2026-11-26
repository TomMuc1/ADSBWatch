package web

// defaultVolumesDir is where macOS mounts drives.
const defaultVolumesDir = "/Volumes"

// extraVolumes: no extra suggestions on macOS.
func extraVolumes(string) []volume { return nil }
